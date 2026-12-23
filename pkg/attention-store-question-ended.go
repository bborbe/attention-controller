// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the close transition for a HELD card whose question provably
// ended before its answer could be delivered. It lives beside
// attention-store-close.go rather than inside attention-store-impl.go because
// that file sits at the repository's 2000-line ceiling.

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
	"github.com/golang/glog"
)

// QuestionEndedCarrier names the delivery-trail record written when a question
// provably ended before a held card's answer could be delivered.
//
// ⚠️ Distinct from both the watcher's undeliverable carrier and its plain
// carrier on purpose. The undeliverable carrier means the bound ran out while
// the question might still be open (the reopen contract); the plain carrier's
// `failed` is a REFUSE verdict on the answer. This one means the question is
// gone and the answer can never be typed — the terminal shape a closed
// `failed_closed` card carries.
const QuestionEndedCarrier = "watcher:question-ended"

// AnswerQuestionEndedCarrier names the attempt record written when an answer
// arrives for a question that is already over: the board click was refused, so
// the record says the answer was never attempted on the wire.
const AnswerQuestionEndedCarrier = "answer:question-ended"

// CloseUndeliveredQuestionEnded closes a HELD card (open with answered_at set)
// whose question provably ended before its answer could be delivered.
//
// ⚠️ It is NOT a reopen and NOT a plain close. The old contract skipped a held
// card on question-ended evidence because "the hold owns that transition" — but
// a question that has provably ended has no menu left to type the answer into,
// so the hold could only retry to the delivery bound and reopen a card nobody
// could ever answer. Measured 2026-12-16 on item 7fb12c2e…: answered on the
// board at 08:19:05Z after the question's approve-by deadline had passed, the
// menu was already gone, and the card reopened as `failed_returned` with the
// operator's selections lost.
//
// It records answer_delivery=failed_closed, preserves the answer fields on the
// closed card, writes a `failed` attempt under QuestionEndedCarrier, and is
// idempotent: an already-closed, already-delivered, already-accepted,
// un-answered, or ambiguous (`sent_unrecorded`) card is returned unchanged.
// expectedAnsweredAt is a compare-and-set so a fresher answer is never closed
// by a stale snapshot.
func (a *attentionStore) CloseUndeliveredQuestionEnded(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	if reason == "" {
		return nil, errors.Wrapf(ctx, validation.Error, "close reason is required")
	}
	if err := reason.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate close reason failed")
	}
	defer a.historyPage.invalidate()
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, closeable, err := a.questionEndedCandidate(ctx, tx, itemID, expectedAnsweredAt)
		if err != nil {
			return err
		}
		result = item
		if !closeable {
			return nil
		}
		return a.applyQuestionEndedClose(ctx, tx, item, reason, QuestionEndedCarrier)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "close undelivered question-ended card failed")
	}
	return result, nil
}

// questionEndedCandidate reads the item and reports whether the
// question-ended close applies to it. A non-closeable item is returned
// unchanged with closeable=false (the idempotent no-op shapes).
func (a *attentionStore) questionEndedCandidate(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, bool, error) {
	item, err := a.store.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil, false, errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
		}
		return nil, false, errors.Wrap(ctx, err, "get item failed")
	}
	// Not a held card: an unanswered open card is the reconciler's
	// CloseWithReason path, and a closed card is terminal.
	if item.State != OpenState || item.AnsweredAt == nil {
		return item, false, nil
	}
	// Compare-and-set: a fresher answer landed since the snapshot; never close
	// it on the stale answer's evidence.
	if expectedAnsweredAt != nil && !item.AnsweredAt.Time().Equal(expectedAnsweredAt.Time()) {
		return item, false, nil
	}
	// Ambiguous: the answer may already be inside the session. Never mark an
	// ambiguous answer as failed.
	if item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return item, false, nil
	}
	attempt, attemptErr := a.attempts.Get(ctx, tx, itemID.String())
	if attemptErr != nil && !isNotFound(attemptErr) {
		return nil, false, errors.Wrap(ctx, attemptErr, "get delivery attempt failed")
	}
	// The answer already reached its consumer (delivered), or is inside the
	// wrapper awaiting release (accepted): there is nothing to mark undelivered.
	if attemptErr == nil && attempt != nil &&
		(attempt.EffectiveOutcome() == DeliveredOutcome || attempt.Accepted != nil) {
		return item, false, nil
	}
	return item, true, nil
}

// applyQuestionEndedClose performs the close write for a candidate item.
//
// ⚠️ Order matters: State and ClosedAt are set and persisted BEFORE
// countLostAnswer, because that helper returns early while ClosedAt is nil (it
// keys the pending candidate on the close time) — calling it first silently
// recorded no lost-answer candidate. countLostAnswer then runs BEFORE the
// attempt record is written, because its condition is the ABSENCE of a record.
func (a *attentionStore) applyQuestionEndedClose(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	reason CloseReason,
	carrier string,
) error {
	now := a.currentDateTimeGetter.Now()
	item.AnswerDelivery = FailedClosedAnswerDelivery
	item.CloseReason = reason
	item.State = ClosedState
	item.ClosedAt = &now
	if err := a.putItem(ctx, tx, *item); err != nil {
		return errors.Wrap(ctx, err, "update item failed")
	}
	// ⚠️ This close path bypasses closeItem, so it must cancel the
	// pending-delivery entry itself: a closed card's answer can never be
	// delivered, and a waiting entry would keep it on the board's awaiting
	// section and keep the delivery arm trying.
	if err := a.cancelPendingDelivery(ctx, tx, item.ItemID); err != nil {
		return err
	}
	if err := a.countLostAnswer(ctx, tx, item); err != nil {
		return err
	}
	return a.recordQuestionEndedAttempt(ctx, tx, item, reason, now, carrier)
}

// recordQuestionEndedAttempt writes the terminal delivery record for a held
// card closed because its question ended.
//
// ⚠️ It overwrites any prior `retried`/`failed` record on purpose: the attempts
// bucket holds ONE record per item, and the reason the card ended is the
// question ending, not the arm's last look at a pane that no longer had a menu.
// A delivered record never reaches here — CloseUndeliveredQuestionEnded returns
// early for one.
func (a *attentionStore) recordQuestionEndedAttempt(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	reason CloseReason,
	now libtime.DateTime,
	carrier string,
) error {
	attemptReason := "question ended before the answer was delivered (" + reason.String() + ")"
	attempt := DeliveryAttempt{
		ItemID:      item.ItemID,
		Carrier:     carrier,
		Outcome:     FailedOutcome,
		AttemptedAt: now,
		Reason:      attemptReason,
	}
	if err := attempt.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate question-ended attempt failed")
	}
	if err := a.attempts.Add(ctx, tx, item.ItemID.String(), attempt); err != nil {
		return errors.Wrap(ctx, err, "add question-ended attempt failed")
	}
	// The reason travels on the attempt-count record too — the fallback the
	// delivery report reads when the attempt record carries none.
	count := DeliveryAttemptCount{ItemID: item.ItemID, LastAttemptedAt: now}
	if existing, getErr := a.attemptCounts.Get(ctx, tx, item.ItemID.String()); getErr == nil {
		count = *existing
	}
	count.LastAttemptedAt = now
	count.LastReason = attemptReason
	if err := a.attemptCounts.Add(ctx, tx, item.ItemID.String(), count); err != nil {
		return errors.Wrap(ctx, err, "add question-ended attempt reason failed")
	}
	glog.V(2).Infof(
		"job=attention-watcher action=close_question_ended item=%s carrier=%s reason=%q",
		item.ItemID,
		carrier,
		attemptReason,
	)
	return nil
}
