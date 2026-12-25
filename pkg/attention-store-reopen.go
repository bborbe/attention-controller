// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the reopen-after-failed-delivery transition. It lives beside
// attention-store-close.go rather than inside attention-store-impl.go because
// that file sits at the repository's 2000-line ceiling.

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// ReopenAfterFailedDelivery returns a card to the answerable set when its
// delivery ended undelivered while the question was still open.
//
// ⚠️ It reverses the shipped "mark and settle" behaviour: an undelivered answer
// no longer leaves the board as `answered` or `closed`. The card returns to
// `open`, keeps the failed answer in FailedAnswer, and can be answered again.
// See [[Attention Item Schema]] § Delivery attempts → The reopen contract.
//
// Two shapes are reopened:
//   - `answered` -> `open`, through the schema's added row.
//   - held (`open` + `answered_at`) -> `open` with the answer cleared. A held
//     card is already `open`, so its return is a same-state clear rather than a
//     transition; the AnsweredAt guard is what makes it a real answer and not
//     an empty card.
//
// It is a no-op on an item with no answer and on any item that is neither
// `answered` nor held. It never touches a `closed` item — a close is terminal.
//
// attemptID and reason are recorded, never invented: an unknown attempt id stays
// empty rather than being guessed.
func (a *attentionStore) ReopenAfterFailedDelivery(
	ctx context.Context,
	itemID ItemID,
	attemptID string,
	reason string,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	defer a.historyPage.invalidate()
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		// ⚠️ NEVER reopen a card whose answer already DELIVERED. See
		// deliveredAlready for why this read exists.
		delivered, err := a.deliveredAlready(ctx, tx, itemID)
		if err != nil {
			return err
		}
		reopened, err := reopenItem(
			ctx, item, attemptID, reason, expectedAnsweredAt, delivered,
		)
		if err != nil {
			return err
		}
		if reopened == nil {
			// Nothing to reopen: no answer, or a state that cannot return to
			// open. The caller gets the item unchanged.
			result = item
			return nil
		}
		if err := a.putItem(ctx, tx, *reopened); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		// The answer was cleared, so its pending-delivery entry goes with it.
		if err := a.pendingDeliveries.Remove(ctx, tx, itemID.String()); err != nil {
			return errors.Wrap(ctx, err, "remove pending delivery failed")
		}
		// ⚠️ The card's own answered-index entry must go, or the board refuses to
		// render the reopened card as a redundant re-raise of its OWN stale
		// answered record (suppressAnsweredTwins drops an open, unanswered item
		// whose ask identity is already in the answered index). The ask is not
		// answered any more — its delivery failed — so the record is stale.
		if err := a.clearOwnAnsweredRecord(ctx, tx, *reopened); err != nil {
			return errors.Wrap(ctx, err, "clear answered record failed")
		}
		result = reopened
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "reopen after failed delivery failed")
	}
	// Clear the attempt count and any park so the second answer starts fresh.
	if err := a.clearParkAfterReopen(ctx, itemID, result); err != nil {
		return result, err
	}
	return result, nil
}

// clearParkAfterReopen clears the attempt count and any park once a reopen has
// committed.
//
// ⚠️ AFTER the item write commits, never inside it: ClearDeliveryPark runs its
// own Update, and bbolt admits one writer — nesting the two would block on the
// lock this transaction holds.
func (a *attentionStore) clearParkAfterReopen(
	ctx context.Context,
	itemID ItemID,
	result *Item,
) error {
	if result == nil || result.AnswerDelivery != FailedReturnedAnswerDelivery {
		return nil
	}
	if err := a.ClearDeliveryPark(ctx, itemID); err != nil {
		return errors.Wrap(ctx, err, "clear delivery park failed")
	}
	return nil
}

// deliveredAlready reports whether the card's answer has already been recorded
// as delivered by the arm that consumed it.
//
// ⚠️ The delivery arm reads a retryable report, then reopens in a LATER
// transaction; in between, the arm that consumed the answer (`cmd/approve-run`)
// can record `delivered`. Without this read the reopen clears `answered_at` on a
// card that has already been carried, re-offering it on the board and typing the
// operator's next click into the session as a fresh answer for a command that
// already ran (measured 2026-12-04 on card 2eda8418). bbolt serialises writers,
// so a delivered-first ordering is refused here; the receipt is written by the
// arm that ran the command, before it runs, which is the ordering this closes.
func (a *attentionStore) deliveredAlready(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
) (bool, error) {
	attempt, err := a.attempts.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, errors.Wrap(ctx, err, "get delivery attempt failed")
	}
	return attempt != nil && attempt.EffectiveOutcome() == DeliveredOutcome, nil
}

// reopenItem decides whether item may return to the answerable set and, if so,
// mutates it in place and returns it. It returns nil when there is nothing to
// reopen, leaving the item untouched.
//
// ⚠️ It is split out of ReopenAfterFailedDelivery so the transition decision
// reads on its own and the store method stays under the cognitive-complexity
// ceiling. It does no I/O beyond the schema's own ValidateTransition.
func reopenItem(
	ctx context.Context,
	item *Item,
	attemptID string,
	reason string,
	expectedAnsweredAt *libtime.DateTime,
	delivered bool,
) (*Item, error) {
	// The answer already reached its consumer: there is nothing to return to the
	// answerable set. See deliveredAlready.
	if delivered {
		return nil, nil
	}
	if item.AnsweredAt == nil {
		return nil, nil
	}
	// ⚠️ Compare-and-set: a delivery cycle that observed an OLDER answer must not
	// clear a fresher one. The caller passes the answered_at it saw; if the
	// stored value differs, a second answer arrived in between and this call is
	// a no-op.
	if expectedAnsweredAt != nil && !item.AnsweredAt.Time().Equal(expectedAnsweredAt.Time()) {
		return nil, nil
	}
	if item.State != AnsweredState && item.State != OpenState {
		return nil, nil
	}
	// An `answered` item must move through the schema's row. A held card is
	// already `open`, so its return is a same-state clear, not a transition.
	if item.State == AnsweredState {
		if err := ValidateTransition(ctx, AnsweredState, OpenState); err != nil {
			return nil, err
		}
	}
	// Keep the failed answer BEFORE the live fields are cleared, so the record
	// never reads as an answerless reopen.
	item.FailedAnswer = &FailedAnswer{
		Value:      failedAnswerValue(*item),
		AnsweredBy: item.AnsweredBy,
		AnsweredAt: item.AnsweredAt,
		AnswerID:   item.AnswerID,
		AttemptID:  attemptID,
		Reason:     reason,
	}
	// Clear the live answer so the card is answerable and does not render a
	// stale answer. The failed answer is preserved in FailedAnswer.
	item.AnsweredAt = nil
	// The kept-answer stage told the operator about THIS answer; the next one
	// gets its own.
	item.KeptAnswerNoticeAt = nil
	item.AnswerID = ""
	item.AnsweredBy = ""
	item.AnsweredClient = nil
	item.Decision = ""
	item.Answer = nil
	item.Answers = nil
	item.State = OpenState
	item.AnswerDelivery = FailedReturnedAnswerDelivery
	if err := item.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate reopened item failed")
	}
	return item, nil
}

// clearOwnAnsweredRecord removes this item's own answered-index entry, so the
// board does not suppress a reopened card as a redundant re-raise of its own
// stale answered record.
//
// ⚠️ Only an entry whose ItemID matches THIS item is removed. A different item
// under the same ask identity is a genuine answered twin, and deleting its
// record would un-suppress a re-raise the board is right to refuse. The entry is
// per ASK rather than per item (askIdentity is DedupKey + Payload), so the
// ItemID check is what keeps the shared record honest.
func (a *attentionStore) clearOwnAnsweredRecord(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
) error {
	key := askIdentity(item)
	existing, err := a.answeredIndex.Get(ctx, tx, key)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return errors.Wrap(ctx, err, "get answered record failed")
	}
	if existing.ItemID != item.ItemID {
		return nil
	}
	if err := a.answeredIndex.Remove(ctx, tx, key); err != nil {
		return errors.Wrap(ctx, err, "remove answered record failed")
	}
	if err := a.removeIndexKey(
		ctx, tx, a.answeredByProducerIndex,
		answeredByProducerIndexKey(item.ProducerID, item), "answered-by-producer",
	); err != nil {
		return errors.Wrap(ctx, err, "remove answered-by-producer record failed")
	}
	return nil
}

// failedAnswerValue returns the human-readable content of the answer being
// preserved, so the reopened card keeps what the operator actually said.
//
// ⚠️ It composes the arms' own predicates rather than inventing a third
// definition: answerText is the prose arm's, and Decision is what a `permission`
// card carries instead of an answer. A predicate written independently here
// would drift from what the arms deliver.
func failedAnswerValue(item Item) string {
	if text, ok := answerText(item); ok {
		return text
	}
	// Multi-question items carry their content in Answers, which answerText does
	// not read. Join the rendered answers (answerLine handles single values and
	// multi-pick values alike) so a multi-question failure is not preserved as a
	// blank.
	parts := make([]string, 0, len(item.Answers))
	for i := range item.Answers {
		if line, ok := answerLine(&item.Answers[i].Answer); ok && line != "" {
			parts = append(parts, line)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, " | ")
	}
	if item.Decision != "" {
		return string(item.Decision)
	}
	return ""
}
