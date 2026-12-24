// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"reflect"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// ConditionalReceiptHeader and ConditionalReceiptHonored confirm that a receipt
// was written with the answer compare-and-set ENFORCED. The helper requires the
// header on a 2xx; a board that predates the compare-and-set returns a plain 200
// without it, so the helper fails closed rather than trust an unconfirmed write.
const (
	ConditionalReceiptHeader  = "X-Attention-Conditional-Receipt"
	ConditionalReceiptHonored = "honored"
)

// RecordAttempt stores what an attempting arm observed about one item's answer.
//
// ⚠️ It is called by the arm that ATTEMPTS delivery, never by the arm that
// records the answer. The answering script resolves a target and delivers
// nothing, so writing the attempt where the answer is recorded would make every
// answer read as attempted — the exact defect this record exists to close.
//
// The item must exist. An attempt against an unknown item is ErrItemNotFound
// rather than an orphan record, because the read surface joins the record to
// the item's CreatedAt, and a record with nothing to join to could never be
// read back — a write that can never be observed is a bug wearing a success.
//
// A re-attempt overwrites the previous record's carrier, outcome and
// attempted_at — but two facts are first-write-wins. A settled `delivered`
// carries its settlement forward untouched, so a redundant carrier arriving
// after the gate was already settled cannot erase a real delivery. A `held`
// carries its hold forward the same way, so another arm's `failed`/`retried`
// write cannot erase the evidence that the gate was declined for a manager — a
// delivered write clears it, because a gate that reached the session has nothing
// left to protect. The record still answers "what happened to this item's
// answer"; the last arm to try keeps the top-level fields, and the settlement
// and the hold keep the two facts a later write must not lose.
func (a *attentionStore) RecordAttempt(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	targetSession string,
) (*DeliveryAttempt, error) {
	return a.RecordAttemptWithReason(ctx, itemID, carrier, outcome, "", targetSession)
}

// RecordAttemptWithReason is RecordAttempt carrying the arm's own explanation.
//
// ⚠️ The reason is a separate method rather than a new parameter on every call
// site: most attempts have nothing to add, and a signature change would touch
// every fake and every spec for a field only the failure paths populate.
func (a *attentionStore) RecordAttemptWithReason(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) (*DeliveryAttempt, error) {
	return a.recordAttempt(ctx, itemID, carrier, outcome, reason, targetSession, "", nil)
}

// RecordAttemptForAnswer is RecordAttempt bound to the answer the caller read.
//
// ⚠️ A non-nil expectedAnsweredAt makes the write a compare-and-set on the
// answer: a receipt for an answer the card no longer holds (it was reopened, or
// re-answered) is refused with ErrAnswerSuperseded rather than settling a card
// the delivery arm has returned to the answerable set.
func (a *attentionStore) RecordAttemptForAnswer(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
	expectedAnsweredAt *libtime.DateTime,
) (*DeliveryAttempt, error) {
	return a.recordAttempt(
		ctx, itemID, carrier, outcome, reason, targetSession, "", expectedAnsweredAt,
	)
}

// RecordAttemptForAnswerWithExecutor is RecordAttemptForAnswer carrying the
// session that CONSUMED the answer, for an arm that acts on it from a session
// other than the asker's.
//
// ⚠️ It is a separate method for the reason RecordAttemptWithReason is: only the
// `approve-run` client has an executor distinct from its target, and a parameter
// on every existing writer would touch every fake and spec for a field they all
// leave empty. An empty executedBy is the pane-typing arms' normal case, not an
// unknown — see DeliveryAttempt.ExecutedBy.
func (a *attentionStore) RecordAttemptForAnswerWithExecutor(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
	executedBy string,
	expectedAnsweredAt *libtime.DateTime,
) (*DeliveryAttempt, error) {
	return a.recordAttempt(
		ctx, itemID, carrier, outcome, reason, targetSession, executedBy, expectedAnsweredAt,
	)
}

// recordAttempt is the shared body of the public writers.
func (a *attentionStore) recordAttempt(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
	executedBy string,
	expectedAnsweredAt *libtime.DateTime,
) (*DeliveryAttempt, error) {
	if err := validateFailedAttempt(ctx, outcome, reason, itemID, carrier); err != nil {
		return nil, err
	}
	attemptID, err := a.newAttemptID(ctx)
	if err != nil {
		return nil, err
	}
	// ⚠️ Added to the ctx BEFORE the guard, so the error the guard returns carries
	// it: the handler puts it in the 409 body and the caller's log can name the
	// attempt that lost. Added after the failed-reason check, so a malformed write
	// never burns an id.
	ctx = errors.AddToContext(ctx, attemptIDContextKey, attemptID)
	attempt := DeliveryAttempt{
		ItemID:        itemID,
		AttemptID:     attemptID,
		Carrier:       carrier,
		Outcome:       outcome,
		Reason:        reason,
		TargetSession: targetSession,
		ExecutedBy:    executedBy,
	}
	// ⚠️ The identical-repeat skip runs BEFORE the write transaction: an Update
	// that commits nothing still writes a meta page and fdatasyncs, so checking
	// inside the closure would save the JSON write but not the cost that matters.
	// A delivery arm retrying in a loop (claude-wrapper posts park-gone up to
	// five times per item, and a settled item's retries keep arriving) paid a
	// full commit for each identical repeat.
	if existing, skip, err := a.unchangedAttempt(ctx, &attempt, expectedAnsweredAt); err != nil {
		return nil, errors.Wrap(ctx, err, "check attempt unchanged failed")
	} else if skip {
		return existing, nil
	}
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.recordAttemptTx(ctx, tx, itemID, &attempt, expectedAnsweredAt)
	})
	if err != nil {
		// ⚠️ The refused write has rolled back by now, so the trail is written in
		// its OWN transaction. Recording it inside the refused write's Update would
		// commit it together with nothing, or vanish with the rollback.
		a.refuseIfSuperseded(ctx, err, itemID, attemptID, carrier, expectedAnsweredAt)
		return nil, errors.Wrap(ctx, err, "record attempt failed")
	}
	return &attempt, nil
}

// recordAttemptTx is the body of one attempt write inside the write
// transaction: the item guard, the settlement/hold/acceptance carry-over and
// the record add. Extracted from recordAttempt so the public writer stays under
// the cognitive-complexity ceiling.
func (a *attentionStore) recordAttemptTx(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	attempt *DeliveryAttempt,
	expectedAnsweredAt *libtime.DateTime,
) error {
	item, err := a.store.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
		}
		return errors.Wrap(ctx, err, "get item failed")
	}
	// ⚠️ A card that has already LEFT the queue must not have its attempt
	// marker rewritten by the WATCHER's stale bound write. The watcher reads a
	// held-card snapshot, then writes its marker in a LATER transaction; the
	// operator can close the card in between, and without this guard the
	// watcher overwrites the operator's `operator:board:dismissed` with its own
	// carrier on an already-closed card.
	// ⚠️ Scoped to the WATCHER's marker only. A `held`/`retried` record written
	// after a close is the delivery arm saying it LOOKED, which the lost-answer
	// counter depends on (it re-reads the trail after the grace); blocking those
	// would turn a looked-at answer into a lost one.
	// ⚠️ Skip the watcher's marker on a closed card; refuse a receipt bound
	// to an answer the card no longer carries. See attemptGuard.
	skip, err := attemptGuard(ctx, item, attempt.Carrier, expectedAnsweredAt)
	if err != nil {
		return err
	}
	if skip {
		glog.V(2).Infof(
			"ignoring undeliverable marker on closed item %s from %s",
			itemID, attempt.Carrier,
		)
		return nil
	}
	// Stamped from the store's own clock inside the write, exactly as
	// escalated_at is: a fact the store already holds is not one to accept
	// from a caller, and a caller-supplied time would let an arm date its
	// own attempt.
	attempt.AttemptedAt = a.currentDateTimeGetter.Now()
	if err := attempt.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate delivery attempt failed")
	}
	// ⚠️ A settled delivery is first-write-wins. Once an arm has observed
	// that the answer reached the session, a redundant carrier arriving
	// later must not overwrite that with its own failure — the false
	// negative measured 2026-11-06 on card f2e9520d105f97d8911cc0f562f60454,
	// where a delivered record read failed 15 seconds later. The later write
	// is still stored in the top-level fields, so both writes stay visible
	// with their own writer and timestamp; only the settlement is frozen.
	existing, err := a.existingAttempt(ctx, tx, itemID)
	if err != nil {
		return err
	}
	carrySettlement(existing, attempt, attempt.Outcome)
	carryHold(existing, attempt, attempt.Outcome)
	carryAcceptance(existing, attempt)
	logSettledKept(itemID, attempt.Carrier, attempt, attempt.Outcome)
	// ⚠️ The answered→delivered record is written in this transaction, after
	// carrySettlement has decided what the settled outcome and time are, so a
	// redundant carrier that does not complete the leg adds nothing.
	if err := a.recordStageDeltaDelivered(ctx, tx, *item, *attempt, existing); err != nil {
		return err
	}
	if err := a.attempts.Add(ctx, tx, itemID.String(), *attempt); err != nil {
		return errors.Wrap(ctx, err, "add delivery attempt failed")
	}
	return nil
}

// unchangedAttempt reports whether the incoming attempt is an identical repeat
// of the record already stored, from one short read transaction — the check
// that keeps the repeat from opening a write transaction at all.
//
// ⚠️ The answer compare-and-set/refusal guard runs FIRST, in the same read
// transaction. A receipt bound to a superseded answer must still be refused
// (ErrAnswerSuperseded, and its refusal trail written) even when its payload
// matches the stored record, and a closed card's watcher marker must still take
// the guard's skip path. Only a write the guard would accept may take the fast
// path; anything else falls through to the write transaction so the guard
// produces its own error or skip.
func (a *attentionStore) unchangedAttempt(
	ctx context.Context,
	incoming *DeliveryAttempt,
	expectedAnsweredAt *libtime.DateTime,
) (*DeliveryAttempt, bool, error) {
	var (
		existing *DeliveryAttempt
		skip     bool
	)
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, itemErr := a.store.Get(ctx, tx, incoming.ItemID.String())
		if itemErr != nil {
			// The write path reports not-found and read errors unchanged.
			return nil
		}
		guardSkip, guardErr := attemptGuard(ctx, item, incoming.Carrier, expectedAnsweredAt)
		if guardErr != nil || guardSkip {
			// The write path produces the refusal or the guard's skip.
			return nil
		}
		prev, prevErr := a.existingAttempt(ctx, tx, incoming.ItemID)
		if prevErr != nil {
			return prevErr
		}
		if prev == nil {
			return nil
		}
		// ⚠️ The stored record must belong to the CURRENT answer: a record
		// written before the item was last answered is ignored by the retry
		// backoff and per-answer freshness checks (`retryDue` treats
		// AttemptedAt < AnsweredAt as due). After a reopen + re-answer an
		// identical repeat must write to refresh AttemptedAt, never skip.
		if item.AnsweredAt != nil && prev.AttemptedAt.Time().Before(item.AnsweredAt.Time()) {
			return nil
		}
		next := *incoming
		carrySettlement(prev, &next, incoming.Outcome)
		carryHold(prev, &next, incoming.Outcome)
		carryAcceptance(prev, &next)
		skip = attemptRecordUnchanged(prev, &next)
		if skip {
			existing = prev
			logSettledKept(incoming.ItemID, incoming.Carrier, &next, incoming.Outcome)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if !skip {
		return nil, false, nil
	}
	return existing, true, nil
}

// attemptRecordUnchanged reports whether writing next would store a record
// semantically identical to existing: every field that carries a fact (carrier,
// outcome, reason, target, executor, settlement, hold, acceptance) is equal.
// AttemptID and AttemptedAt are excluded — they are the write's own identity
// and timestamp, and a repeat with nothing new to say is exactly what this
// skip exists to drop. The caller checks separately that the stored
// AttemptedAt is not older than the item's current answer (see
// unchangedAttempt), so a post-reopen repeat still writes.
func attemptRecordUnchanged(existing *DeliveryAttempt, next *DeliveryAttempt) bool {
	if existing == nil {
		return false
	}
	return existing.Carrier == next.Carrier &&
		existing.Outcome == next.Outcome &&
		existing.Reason == next.Reason &&
		existing.TargetSession == next.TargetSession &&
		existing.ExecutedBy == next.ExecutedBy &&
		reflect.DeepEqual(existing.Settled, next.Settled) &&
		reflect.DeepEqual(existing.Held, next.Held) &&
		reflect.DeepEqual(existing.Accepted, next.Accepted)
}

// validateFailedAttempt refuses a `failed` outcome with no reason.
//
// ⚠️ Extracted from recordAttempt rather than inlined: the two writers share this
// body and it is the only place the rule is stated, but keeping it in the write
// pushed the function past the cognitive-complexity ceiling for a check neither
// writer owns.
func validateFailedAttempt(
	ctx context.Context,
	outcome DeliveryOutcome,
	reason string,
	itemID ItemID,
	carrier string,
) error {
	if outcome != FailedOutcome || strings.TrimSpace(reason) != "" {
		return nil
	}
	return errors.Wrapf(
		ctx,
		ErrFailedAttemptWithoutReason,
		"item %s carrier %s",
		itemID,
		carrier,
	)
}

// refuseIfSuperseded writes the refusal trail when a write lost to the
// compare-and-set, and does nothing for every other error.
func (a *attentionStore) refuseIfSuperseded(
	ctx context.Context,
	err error,
	itemID ItemID,
	attemptID string,
	carrier string,
	expectedAnsweredAt *libtime.DateTime,
) {
	if !errors.Is(err, ErrAnswerSuperseded) {
		return
	}
	a.recordRefusal(ctx, itemID, attemptID, carrier, expectedAnsweredAt)
}

// attemptIDContextKey is the structured-context key carrying a refused attempt's
// id on the error the guard returns. The handler reads it to name the attempt in
// the 409 body; nothing else depends on the spelling.
const attemptIDContextKey = "attempt_id"

// maxRefusalsPerItem bounds one item's refusal trail. A refusal is a rare event
// (a reopen plus a late receipt), so this is headroom rather than a working
// limit; it exists so a pathological loop cannot grow one record without bound.
const maxRefusalsPerItem = 50

// newAttemptID generates one attempt's identity.
//
// ⚠️ It reuses the item-id generator rather than growing a second one: both are
// opaque 128-bit hex identifiers, and a second generator would be a second thing
// to keep collision-free for no gain. The attempt id is not an item id and never
// addresses one — it only names a write.
func (a *attentionStore) newAttemptID(ctx context.Context) (string, error) {
	id, err := a.itemIDGenerator.Generate(ctx)
	if err != nil {
		return "", errors.Wrap(ctx, err, "generate attempt id failed")
	}
	return id.String(), nil
}

// ensureAttemptID backfills an id on a record written before the field existed.
//
// ⚠️ Backfill only: the acceptance reuses the existing record, so a card first
// attempted before this change carries none. Generating here keeps the additive
// promise — an old record still accepts — while every record written from now on
// carries an id.
func (a *attentionStore) ensureAttemptID(
	ctx context.Context,
	attempt *DeliveryAttempt,
) error {
	if attempt.AttemptID != "" {
		return nil
	}
	attemptID, err := a.newAttemptID(ctx)
	if err != nil {
		return err
	}
	attempt.AttemptID = attemptID
	return nil
}

// recordRefusal persists the trail for a write refused as superseded.
//
// ⚠️ It is a diagnostic, so its own failure is logged and swallowed: the caller
// must still receive ErrAnswerSuperseded, because the refusal OUTCOME is the
// contract and the trail only explains it. Returning a write error here would
// turn "your answer was superseded" into "the store is broken", and the arm
// would retry a receipt it must not retry.
//
// ⚠️ The surviving answer is read from the item inside the write, not taken from
// the caller: the question is what the card holds NOW, and the caller by
// definition named something else.
func (a *attentionStore) recordRefusal(
	ctx context.Context,
	itemID ItemID,
	attemptID string,
	carrier string,
	supersededAnsweredAt *libtime.DateTime,
) {
	refusal := RefusedAttempt{
		ItemID:               itemID,
		AttemptID:            attemptID,
		Carrier:              carrier,
		SupersededAnsweredAt: supersededAnsweredAt,
		RefusedAt:            a.currentDateTimeGetter.Now(),
	}
	// ⚠️ Constructed here rather than held on the store: StoreTx is a bucket NAME
	// and nothing else, so this is a value, not an injected dependency — and
	// attention-store-impl.go sits at its own length ceiling.
	refusals := libkv.NewStoreTx[string, RefusedAttempts](deliveryRefusalBucketName)
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, getErr := a.store.Get(ctx, tx, itemID.String())
		if getErr != nil {
			return errors.Wrap(ctx, getErr, "get item failed")
		}
		refusal.SurvivingAnsweredAt = item.AnsweredAt
		trail, trailErr := refusalTrailForItem(ctx, tx, refusals, itemID)
		if trailErr != nil {
			return trailErr
		}
		trail.Refusals = append(trail.Refusals, refusal)
		if len(trail.Refusals) > maxRefusalsPerItem {
			// Keep the most recent: the question is "what happened", and an
			// unbounded slice on one record is a growth risk with no extra answer.
			trail.Refusals = trail.Refusals[len(trail.Refusals)-maxRefusalsPerItem:]
		}
		if addErr := refusals.Add(ctx, tx, itemID.String(), trail); addErr != nil {
			return errors.Wrap(ctx, addErr, "add refused attempt failed")
		}
		return nil
	})
	if err != nil {
		glog.Warningf(
			"record refused attempt failed item=%s attempt_id=%s error=%v",
			itemID, attemptID, err,
		)
		return
	}
	// The durable line the operator reads. Both ids, on one line, at a level that
	// is on by default: a refused delivery means an answer did not reach its
	// session, which is exactly the event a log reader must not have to opt into.
	glog.Warningf(
		"refused superseded attempt item=%s attempt_id=%s superseded_answered_at=%s surviving_answered_at=%s carrier=%s",
		itemID,
		attemptID,
		formatAnsweredAt(refusal.SupersededAnsweredAt),
		formatAnsweredAt(refusal.SurvivingAnsweredAt),
		carrier,
	)
}

// formatAnsweredAt renders an answer id for a log line, naming absence rather
// than printing an empty field.
func formatAnsweredAt(value *libtime.DateTime) string {
	if value == nil {
		return "none"
	}
	return value.Time().Format(time.RFC3339)
}

// attemptGuard reports whether this write must be skipped (the watcher's
// undeliverable marker landing on an already-closed card) or refused (a receipt
// bound to an answer the card no longer carries).
//
// ⚠️ The superseded branch is what stops a receipt for a STALE answer settling a
// card the delivery arm has reopened: the arm reads the answer, then writes; a
// reopen in between clears `answered_at`, and an unbound receipt would mark the
// reopened card delivered and suppress the operator's fresh answer.
func attemptGuard(
	ctx context.Context,
	item *Item,
	carrier string,
	expectedAnsweredAt *libtime.DateTime,
) (bool, error) {
	if item.State == ClosedState && carrier == attentionWatcherUndeliverableCarrier {
		return true, nil
	}
	if expectedAnsweredAt != nil {
		if item.AnsweredAt == nil ||
			!item.AnsweredAt.Time().Equal(expectedAnsweredAt.Time()) {
			return false, errors.Wrap(ctx, ErrAnswerSuperseded, "attempt names a superseded answer")
		}
	}
	return false, nil
}

// logSettledKept logs a redundant non-delivery against an already-settled card,
// so the next occurrence is diagnosable from the log, not only by reading the
// record.
func logSettledKept(
	itemID ItemID,
	carrier string,
	attempt *DeliveryAttempt,
	outcome DeliveryOutcome,
) {
	if attempt.Settled != nil && outcome != DeliveredOutcome {
		glog.V(2).Infof(
			"kept settled delivery for item %s; ignoring %s outcome from %s",
			itemID, outcome, carrier,
		)
	}
}

// RecordAcceptance stores that the session's own process ACCEPTED the answer,
// before the release was confirmed.
//
// ⚠️ It is first-write-wins: a second acceptance is a no-op, because the only
// question the record answers is "has this answer already been handed over?".
// Writing it before the release confirmation is what lets the next cycle resume
// confirmation instead of re-posting an answer the wrapper already holds — a
// re-post comes back `request already answered` (409), which reads as a refusal
// and would settle a delivered verdict as failed.
//
// It writes the acceptance and, when the item has no attempt record yet, creates
// one with a `retried` outcome so the card reads as in progress rather than
// never-attempted. The derived status is overridden to `accepted` while the
// acceptance stands; see DeliveryStatus.
func (a *attentionStore) RecordAcceptance(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	requestID string,
	reason string,
	targetSession string,
) (*DeliveryAttempt, error) {
	if requestID == "" {
		return nil, errors.Wrapf(
			ctx, ErrItemNotFound, "acceptance for item %s carries no request id", itemID,
		)
	}
	var accepted *DeliveryAttempt
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		if _, err := a.store.Get(ctx, tx, itemID.String()); err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		existing, err := a.existingAttempt(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if existing != nil && existing.Accepted != nil {
			// Already accepted: keep the first write, which names the gate the
			// answer was actually bound to.
			accepted = existing
			return nil
		}
		attempt := acceptedAttempt(existing, itemID, carrier, requestID, reason, targetSession)
		if err := a.ensureAttemptID(ctx, &attempt); err != nil {
			return err
		}
		attempt.AttemptedAt = a.currentDateTimeGetter.Now()
		attempt.Accepted.AttemptedAt = attempt.AttemptedAt
		if err := attempt.Validate(ctx); err != nil {
			return errors.Wrap(ctx, err, "validate delivery attempt failed")
		}
		if err := a.attempts.Add(ctx, tx, itemID.String(), attempt); err != nil {
			return errors.Wrap(ctx, err, "add delivery attempt failed")
		}
		accepted = &attempt
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "record acceptance failed")
	}
	return accepted, nil
}

// existingAttempt reads the item's attempt record, or nil when none exists.
//
// Extracted because two write paths need it and each carried its own
// not-found branch, which pushed both over the lint's complexity ceiling for a
// condition neither one owns.
func (a *attentionStore) existingAttempt(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
) (*DeliveryAttempt, error) {
	previous, err := a.attempts.Get(ctx, tx, itemID.String())
	if err == nil {
		return previous, nil
	}
	if isNotFound(err) {
		return nil, nil
	}
	return nil, errors.Wrap(ctx, err, "get delivery attempt failed")
}

// acceptedAttempt builds the record an acceptance writes: the existing record
// when there is one (so a settlement and a hold survive), else a fresh one in
// the `retried` state.
func acceptedAttempt(
	existing *DeliveryAttempt,
	itemID ItemID,
	carrier string,
	requestID string,
	reason string,
	targetSession string,
) DeliveryAttempt {
	attempt := DeliveryAttempt{
		ItemID:        itemID,
		Carrier:       carrier,
		Outcome:       RetriedOutcome,
		Reason:        reason,
		TargetSession: targetSession,
	}
	if existing != nil {
		attempt = *existing
		attempt.Reason = reason
		if attempt.Outcome == "" {
			attempt.Outcome = RetriedOutcome
		}
	}
	attempt.Accepted = &DeliveryAcceptance{
		RequestID:     requestID,
		Carrier:       carrier,
		AttemptedAt:   attempt.AttemptedAt,
		TargetSession: targetSession,
	}
	return attempt
}

// carryAcceptance keeps the first acceptance across later writes.
//
// Unlike Settled, an acceptance is not cleared by anything: it records that the
// answer left this process and entered the session's own, and that fact does not
// stop being true when the release is later confirmed.
func carryAcceptance(existing *DeliveryAttempt, attempt *DeliveryAttempt) {
	if existing != nil && existing.Accepted != nil {
		attempt.Accepted = existing.Accepted
	}
}

// RecordAttemptCount increments how many times one item's answer has been
// attempted, and returns the new total.
//
// ⚠️ Every verdict counts, which is why this is a separate write from
// RecordAttempt: `no-pane` and `retry` attempts are the population that loops
// forever, and they write no attempt record at all — the record is derived from
// what an arm OBSERVED, and they observed nothing they could report as an
// outcome without inventing one. Counting here keeps `never_attempted`
// derivable from the attempt record's absence while still bounding the loop.
//
// The item must exist, for the same reason RecordAttempt requires it: a count
// with nothing to join to could never be read back.
func (a *attentionStore) RecordAttemptCount(
	ctx context.Context,
	itemID ItemID,
	verdict DeliveryVerdict,
	reason string,
) (int, error) {
	// ⚠️ The dirty flag is set INSIDE the write closure, never before the
	// Update: the commit hook holds the Update mutex and consumes the flag after
	// the transaction commits, so a flag set before acquiring the mutex could be
	// consumed by a concurrent transaction's hook and this committed count would
	// never invalidate the cache.
	var count int
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		a.attemptCountsDirty.Store(true)
		if _, err := a.store.Get(ctx, tx, itemID.String()); err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		existing, getErr := a.attemptCounts.Get(ctx, tx, itemID.String())
		switch {
		case getErr == nil:
			count = existing.Count + 1
		case isNotFound(getErr):
			count = 1
		default:
			return errors.Wrap(ctx, getErr, "get delivery attempt count failed")
		}
		if err := a.attemptCounts.Add(ctx, tx, itemID.String(), DeliveryAttemptCount{
			ItemID:          itemID,
			Count:           count,
			LastAttemptedAt: a.currentDateTimeGetter.Now(),
			LastVerdict:     verdict,
			LastReason:      reason,
		}); err != nil {
			return errors.Wrap(ctx, err, "add delivery attempt count failed")
		}
		return nil
	})
	if err != nil {
		return 0, errors.Wrap(ctx, err, "record attempt count failed")
	}
	return count, nil
}

// NoteAttemptReason replaces the count record's last reason without touching the
// count or the timestamp.
//
// ⚠️ It exists because the reason an operator needs is often produced AFTER the
// attempt was counted: the watcher counts the pane verdict, then the headless
// arm discovers the wrapper's own refusal reason. Incrementing again would
// distort the park threshold the count exists to enforce, so this annotates the
// existing record instead. An item with no count record is a no-op — there is
// nothing to annotate, and creating one would fabricate an attempt.
func (a *attentionStore) NoteAttemptReason(
	ctx context.Context,
	itemID ItemID,
	reason string,
) error {
	if reason == "" {
		return nil
	}
	// The stored reason changed; the dirty flag is set inside the write closure
	// so the commit hook that consumes it belongs to this transaction (see
	// RecordAttemptCount).
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		a.attemptCountsDirty.Store(true)
		existing, getErr := a.attemptCounts.Get(ctx, tx, itemID.String())
		if getErr != nil {
			if isNotFound(getErr) {
				return nil
			}
			return errors.Wrap(ctx, getErr, "get delivery attempt count failed")
		}
		existing.LastReason = reason
		if err := a.attemptCounts.Add(ctx, tx, itemID.String(), *existing); err != nil {
			return errors.Wrap(ctx, err, "add delivery attempt count failed")
		}
		return nil
	})
	if err != nil {
		return errors.Wrap(ctx, err, "note attempt reason failed")
	}
	return nil
}

// DeliveryAttemptCounts returns every recorded attempt count, keyed by item id.
//
// It mirrors DeliveryAttempts: one read transaction for the whole population,
// because the deliver arm consults it for every item on every cycle and a
// transaction per item would cost more than the attempts it is bounding.
//
// ⚠️ The population is cached across calls and rebuilt only after a write. The
// returned map is shared with other readers and with the cache: treat it as
// READ-ONLY. Mutating it would corrupt every other reader's snapshot, and the
// next write's rebuild would silently discard the mutation.
func (a *attentionStore) DeliveryAttemptCounts(
	ctx context.Context,
) (map[ItemID]DeliveryAttemptCount, error) {
	counts, gen := a.attemptCountsCache.snapshot()
	if counts != nil {
		return counts, nil
	}
	counts = make(map[ItemID]DeliveryAttemptCount)
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.attemptCounts.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, count DeliveryAttemptCount) error {
				counts[ItemID(key)] = count
				return nil
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "delivery attempt counts failed")
	}
	a.attemptCountsCache.store(gen, counts)
	return counts, nil
}

// DeliveryParks returns every parked item, keyed by item id.
//
// ⚠️ The population is cached across calls and rebuilt only after a park write
// commits (ParkDelivery / ClearDeliveryPark). The map is READ-ONLY: callers
// must not mutate it.
func (a *attentionStore) DeliveryParks(
	ctx context.Context,
) (map[ItemID]DeliveryPark, error) {
	if cached, _ := a.parksCache.snapshot(); cached != nil {
		return cached, nil
	}
	return a.deliveryParksUncached(ctx)
}

// deliveryParksUncached rebuilds the park population from the store and
// publishes it under the generation read before the scan.
func (a *attentionStore) deliveryParksUncached(
	ctx context.Context,
) (map[ItemID]DeliveryPark, error) {
	_, gen := a.parksCache.snapshot()
	parks := make(map[ItemID]DeliveryPark)
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.parks.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, park DeliveryPark) error {
				parks[ItemID(key)] = park
				return nil
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "delivery parks failed")
	}
	a.parksCache.store(gen, parks)
	return parks, nil
}

// ParkDelivery records that an item's answer stopped being attempted, naming the
// verdict and reason that ended it.
func (a *attentionStore) ParkDelivery(ctx context.Context, park DeliveryPark) error {
	if err := park.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate delivery park failed")
	}
	// The park changed, so the cached population is stale once this commits.
	defer a.parksCache.invalidate()
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.parks.Add(ctx, tx, park.ItemID.String(), park)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "park delivery failed")
	}
	return nil
}

// ClearDeliveryPark ends a park: it removes the park record AND the attempt
// count that earned it.
//
// ⚠️ The count is cleared with the park so the two facts stay consistent: the
// count is attempts-since-last-reopen, and a park that has been re-opened must
// not immediately re-park on the next cycle because the old count is still at
// the threshold. The park record itself carried the count at park time, so the
// history is not lost — it was read before this write.
func (a *attentionStore) ClearDeliveryPark(ctx context.Context, itemID ItemID) error {
	// The park was removed, so the cached park population is stale too.
	defer a.parksCache.invalidate()
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		// The count was removed; the dirty flag is set inside the write closure
		// so the commit hook that consumes it belongs to this transaction (see
		// RecordAttemptCount).
		a.attemptCountsDirty.Store(true)
		if err := a.parks.Remove(ctx, tx, itemID.String()); err != nil {
			return errors.Wrap(ctx, err, "delete delivery park failed")
		}
		if err := a.attemptCounts.Remove(ctx, tx, itemID.String()); err != nil {
			return errors.Wrap(ctx, err, "delete delivery attempt count failed")
		}
		return nil
	})
	if err != nil {
		return errors.Wrap(ctx, err, "clear delivery park failed")
	}
	return nil
}

// IsSessionLive reports whether the session a parked item is addressed to
// currently has a live process.
//
// ⚠️ It is a read of the registry, never an attempt: probing by attempting would
// increment the count and defeat the park, so a session that never returns would
// still be retried forever.
func (a *attentionStore) IsSessionLive(ctx context.Context, sessionID string) bool {
	if a.sessionLivenessChecker == nil || sessionID == "" {
		return false
	}
	return a.sessionLivenessChecker.IsLive(ctx, sessionID)
}

// carrySettlement sets attempt.Settled to the delivery this write must keep.
//
// A settled delivery is first-write-wins. An existing settlement is carried
// forward untouched, and so is an existing `delivered` outcome from a record
// written before the settlement field shipped — those records carry no
// settlement, so their outcome is the only evidence of the delivery they hold.
// A write that itself delivers settles when nothing is settled yet, which is
// what keeps failed-then-delivered reading as a real recovery.
func carrySettlement(existing *DeliveryAttempt, attempt *DeliveryAttempt, outcome DeliveryOutcome) {
	if existing != nil {
		attempt.Settled = existing.Settled
		if attempt.Settled == nil && existing.Outcome == DeliveredOutcome {
			attempt.Settled = &DeliverySettlement{
				Carrier:       existing.Carrier,
				AttemptedAt:   existing.AttemptedAt,
				TargetSession: existing.TargetSession,
				ExecutedBy:    existing.ExecutedBy,
			}
		}
	}
	if attempt.Settled == nil && outcome == DeliveredOutcome {
		attempt.Settled = &DeliverySettlement{
			Carrier:       attempt.Carrier,
			AttemptedAt:   attempt.AttemptedAt,
			TargetSession: attempt.TargetSession,
			ExecutedBy:    attempt.ExecutedBy,
		}
	}
}

// carryHold sets attempt.Held to the hold this write must keep.
//
// A hold is first-write-wins against every non-hold write. The attempt record is
// one mutable slot per item, and the hold is the only evidence that a gate was
// declined for a manager — letting a later carrier's `failed`/`retried` write
// erase it is the escape measured 2026-12-03 on item 4864d5f1.
//
// A later HOLD still replaces an earlier one: a policy that starts declining for
// a different rule must be able to say so, exactly as holdRecorded allows. A
// `delivered` write clears it, because a gate that reached the session has
// nothing left for the grace to protect.
func carryHold(existing *DeliveryAttempt, attempt *DeliveryAttempt, outcome DeliveryOutcome) {
	if outcome == DeliveredOutcome {
		attempt.Held = nil
		return
	}
	if existing != nil && existing.Held != nil {
		attempt.Held = existing.Held
	}
	// ⚠️ Legacy upgrade. A record written before the Held field shipped carries
	// the hold only in its top-level outcome/carrier. Without this branch the
	// guard reads Held == nil and lets the escape through for every card held at
	// deploy time — the exact bypass this change closes — and the next non-hold
	// write could never recover it.
	if attempt.Held == nil && existing != nil && existing.Outcome == HeldOutcome {
		attempt.Held = &DeliveryHold{
			Carrier:       existing.Carrier,
			AttemptedAt:   existing.AttemptedAt,
			TargetSession: existing.TargetSession,
			ExecutedBy:    existing.ExecutedBy,
		}
	}
	if outcome == HeldOutcome {
		// ⚠️ A later hold under another rule (`bash-denied-path`, `tier-error`)
		// must not erase a `tier-manager` hold: the manager-tier close guard
		// reads the carrier from this marker, and overwriting it made the guard
		// fail open — measured 2026-12-21: 12 of 15 premature closes. A legacy
		// record carries the hold only in its top-level outcome/carrier.
		previousCarrier := ""
		if existing != nil && existing.Held != nil {
			previousCarrier = existing.Held.Carrier
		}
		if existing != nil && existing.Held == nil && existing.Outcome == HeldOutcome {
			previousCarrier = existing.Carrier
		}
		if previousCarrier == routineBashRuleTierManager &&
			attempt.Carrier != routineBashRuleTierManager {
			return
		}
		attempt.Held = &DeliveryHold{
			Carrier:       attempt.Carrier,
			AttemptedAt:   attempt.AttemptedAt,
			TargetSession: attempt.TargetSession,
			ExecutedBy:    attempt.ExecutedBy,
		}
	}
}

// Delivery returns the derived delivery status for one item — the one query
// that answers "did my answer reach the session?" without inference from which
// files exist, which code paths are reachable, or which plugin version is
// loaded.
//
// ⚠️ The two absent-record cases are told apart by the item's own CreatedAt
// against DeliveryTrailEpoch, so an absent record is never the sole encoding of
// both. That distinction is the criterion, not a refinement of it: *no carrier
// ever looked* and *this predates the trail* must produce different results,
// and neither may read as the other.
//
// ⚠️ A `closed` item is NOT read as delivered. Per [[Attention Item Schema]],
// *a close is a clear, not an answer* — the discriminator is `answered_at`,
// never `state` — so nothing here keys on State. An item cleared from the board
// with no answer reads `never_attempted` or `pre_trail_unknown`, which is the
// truth: nothing was routed, so nothing was delivered.
func (a *attentionStore) Delivery(
	ctx context.Context,
	itemID ItemID,
) (*DeliveryReport, error) {
	var report *DeliveryReport
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		attempt, err := a.attempts.Get(ctx, tx, itemID.String())
		switch {
		case err == nil:
			report = deriveDeliveryReport(item, attempt)
		case isNotFound(err):
			report = deriveDeliveryReport(item, nil)
		default:
			return errors.Wrap(ctx, err, "get delivery attempt failed")
		}
		// The count record carries the reason the arm discovered after the
		// attempt was written (the headless arm's own refusal text). The attempt
		// record wins when it has one; the count is the fallback, never a
		// replacement.
		if count, countErr := a.attemptCounts.Get(ctx, tx, itemID.String()); countErr == nil {
			applyCountReason(report, count)
		}
		refused, refErr := a.refusalsForItem(ctx, tx, itemID)
		if refErr != nil {
			return refErr
		}
		report.Refused = refused
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "delivery failed")
	}
	return report, nil
}

// refusalsForItem reads one item's refusal trail, oldest first.
func (a *attentionStore) refusalsForItem(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
) ([]RefusedAttempt, error) {
	refusals := libkv.NewStoreTx[string, RefusedAttempts](deliveryRefusalBucketName)
	trail, err := refusalTrailForItem(ctx, tx, refusals, itemID)
	if err != nil {
		return nil, err
	}
	return trail.Refusals, nil
}

// refusalTrailForItem reads an item's trail, or an empty one when none exists.
func refusalTrailForItem(
	ctx context.Context,
	tx libkv.Tx,
	refusals libkv.StoreTx[string, RefusedAttempts],
	itemID ItemID,
) (RefusedAttempts, error) {
	trail, err := refusals.Get(ctx, tx, itemID.String())
	if err == nil {
		return *trail, nil
	}
	if isNotFound(err) {
		return RefusedAttempts{ItemID: itemID}, nil
	}
	return RefusedAttempts{}, errors.Wrap(ctx, err, "get refused attempts failed")
}

// DeliveryReports returns the derived delivery status for every item given, in
// ONE read transaction.
//
// ⚠️ It exists because the board derives a report for every row it draws, and a
// per-row Delivery call opened one read transaction per row. Measured on the
// live board 2026-11-16: 772 rows per render at 3.5 renders per second, so
// ~2700 read transactions a second, and the bbolt page walk behind each of them
// was the largest single CPU consumer in the process. This is the same read,
// once.
//
// The items are passed in rather than read here because every caller already
// holds them from ReadBoard; re-reading them would be a second read of a set
// the caller is holding. An item with no attempt record still gets a report —
// the absent case is derived from the item's own timestamps, exactly as
// Delivery derives it, because both call deriveDeliveryReport.
//
// An empty items slice yields an empty non-nil map, so a caller can range over
// it without a nil check.
func (a *attentionStore) DeliveryReports(
	ctx context.Context,
	items Items,
) (map[ItemID]*DeliveryReport, error) {
	reports := make(map[ItemID]*DeliveryReport, len(items))
	if len(items) == 0 {
		return reports, nil
	}
	// The attempt-count population is the same one DeliveryAttemptCounts caches;
	// serving it from the cache avoids one bbolt Get per item (0.12 s of a 180 s
	// profile on v0.180.5). A nil cache falls back to the per-item lookup.
	counts, _ := a.attemptCountsCache.snapshot()
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		for _, item := range items {
			// A board-sized read is 772 rows (measured 2026-11-16), so the loop
			// honours a caller that has gone away rather than holding the read
			// transaction open for a render nobody is waiting for any more.
			if err := ctx.Err(); err != nil {
				// ⚠️ Returned bare, not wrapped: this closure is wrapped once by
				// the caller below, and wrapping here as well would stack two
				// messages onto one failure.
				return err
			}
			report, include, err := a.deliveryReportForItem(ctx, tx, item, counts)
			if err != nil {
				return err
			}
			if include {
				reports[item.ItemID] = report
			}
		}
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "delivery reports failed")
	}
	return reports, nil
}

// deliveryReportForItem derives one item's delivery report inside the read
// transaction. include is false for a federated row the local store does not
// hold, so no entry is written and the caller's lookup yields nil.
//
// ⚠️ An item the LOCAL store does not hold is a federated row: a peer answered
// it, no attempt was ever recorded here, and Delivery answers ErrItemNotFound
// for it. Deriving a report anyway would fabricate `never_attempted` and put a
// false undeliverable marker on every answered remote card.
// ⚠️ Exists, not Get: the item was already decoded by the caller's ReadBoard/Read,
// and decoding it again only to throw it away was 0.43 s of a 180 s profile
// (2.65 %) on v0.180.5. Exists answers the same local-store membership question
// without decoding the value.
func (a *attentionStore) deliveryReportForItem(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	counts map[ItemID]DeliveryAttemptCount,
) (*DeliveryReport, bool, error) {
	exists, err := a.store.Exists(ctx, tx, item.ItemID.String())
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return nil, false, nil
	}
	attempt, err := a.attempts.Get(ctx, tx, item.ItemID.String())
	var report *DeliveryReport
	switch {
	case err == nil:
		report = deriveDeliveryReport(&item, attempt)
	case isNotFound(err):
		report = deriveDeliveryReport(&item, nil)
	default:
		return nil, false, err
	}
	if counts != nil {
		if count, ok := counts[item.ItemID]; ok {
			applyCountReason(report, &count)
		}
		return report, true, nil
	}
	if count, countErr := a.attemptCounts.Get(ctx, tx, item.ItemID.String()); countErr == nil {
		applyCountReason(report, count)
	}
	return report, true, nil
}

// applyCountReason fills a report's reason from the attempt-count record when
// the attempt record itself carries none.
//
// ⚠️ Fallback only. The attempt record's own reason describes the write that
// produced the effective outcome; the count's LastReason describes the last arm
// that LOOKED, which is often the more specific text (the headless arm's
// refusal) but is not attached to the same write.
func applyCountReason(report *DeliveryReport, count *DeliveryAttemptCount) {
	if report == nil || count == nil || report.Reason != "" {
		return
	}
	report.Reason = count.LastReason
}

// deriveDeliveryReport answers one item's delivery status from the item and its
// attempt record — attempt nil when no carrier has recorded one.
//
// ⚠️ One derivation, two readers: Delivery reads one item and calls this, and
// DeliveryReports reads a whole board and calls this per item. Duplicating the
// body would let the single and the batch read disagree about the same record,
// which is the drift the board's "a row sent over the stream is identical to
// the same row on a fresh load" claim cannot survive.
//
// ⚠️ It reads the EFFECTIVE outcome, never the last write: a redundant carrier
// can overwrite the top-level fields after a real delivery, and reading them
// directly would report the delivered card as failed. See
// DeliveryAttempt.EffectiveOutcome.
//
// ⚠️ A `closed` item is NOT read as delivered. Per [[Attention Item Schema]],
// *a close is a clear, not an answer* — the discriminator is `answered_at`,
// never `state` — so nothing here keys on State. An item cleared from the board
// with no answer reads `never_attempted` or `pre_trail_unknown`, which is the
// truth: nothing was routed, so nothing was delivered.
func deriveDeliveryReport(item *Item, attempt *DeliveryAttempt) *DeliveryReport {
	if attempt == nil {
		return deriveAbsentReport(item)
	}
	report := &DeliveryReport{ItemID: item.ItemID}
	attemptedAt := attempt.EffectiveAttemptedAt()
	report.Outcome = attempt.EffectiveOutcome()
	report.Carrier = attempt.EffectiveCarrier()
	report.AttemptedAt = &attemptedAt
	report.Reason = attempt.Reason
	report.Accepted = attempt.Accepted
	// The record's own target, never one recomputed from the item's current
	// liveness reference: a derived value cannot disagree with the item, so it
	// could never expose the wrong-pane delivery this field exists to show.
	report.TargetSession = attempt.EffectiveTargetSession()
	report.ExecutedBy = attempt.EffectiveExecutedBy()
	switch attempt.EffectiveOutcome() {
	case DeliveredOutcome:
		report.Status = DeliveredStatus
	case HeldOutcome:
		report.Status = HeldStatus
	case RetriedOutcome:
		// ⚠️ Explicit, not left to the `default` branch. A retry is the one
		// outcome whose reader answer differs most from `failed`: it means an arm
		// looked and is still trying, so the card must neither read
		// `never_attempted` (no arm looked) nor `failed` (the operator must step
		// in). The default below still catches an unknown outcome, which is the
		// conservative answer for a value this build does not know.
		report.Status = RetryingStatus
	case ExpiredOutcome:
		// ⚠️ Explicit for the same reason: an expired park is an ordinary end,
		// not a fault, and the default's `failed` is the reading this outcome
		// exists to remove.
		report.Status = ExpiredStatus
	case ApprovedOutcome:
		report.Status = ApprovedStatus
	case AcceptedOutcome:
		report.Status = AcceptedStatus
	case ExecutingOutcome:
		report.Status = ExecutingStatus
	case CompletedOutcome:
		report.Status = CompletedStatus
	case DeclinedOutcome:
		report.Status = DeclinedStatus
	default:
		report.Status = FailedStatus
	}
	// ⚠️ An acceptance overrides every non-delivered status. The answer is
	// inside the wrapper and only the release confirmation is outstanding, so
	// neither `retrying` (it did land somewhere) nor `failed` (nothing failed)
	// is the truth. A delivered write still wins: the settlement is the answer
	// the operator asked for.
	if attempt.Accepted != nil && report.Status != DeliveredStatus {
		report.Status = AcceptedStatus
	}
	// ⚠️ A cron producer's card is drained by its PRODUCER, never typed into a
	// pane: `decide-cards.sh drain` reads the answer back through the history
	// route. Its target is the producer label, which cannot be a session id, so
	// the arm's refusal is the design working. Classified from the producer kind
	// and the recorded target, never from the outcome, so it holds whatever the
	// arm wrote — including an arm that never ran. Last, so it also overrides the
	// acceptance branch above: a cron card has no session to accept into.
	//
	// ⚠️ The recorded target is resolved the same way the absence branch resolves
	// the liveness ref, so the two branches cannot disagree. An arm that wrote
	// nothing, or wrote a prefixed `owner:<id>` ref, would otherwise read as
	// "not a session id" and mark a deliverable card not_deliverable — the same
	// asymmetry one branch over (caught in review round 2, 2026-12-12).
	target := report.TargetSession
	if !isUUID(target) {
		if resolved := sessionIDFromRef(target); resolved != "" {
			target = resolved
		} else {
			// Nothing usable was recorded: fall back to the same ref the absence
			// branch reads, so an arm that wrote no target cannot mark a
			// deliverable card not_deliverable.
			target = sessionIDFromRef(string(item.LivenessRef))
		}
	}
	if itemHasNoDeliverableSession(*item) || notDeliverableByDesign(item, target) {
		report.Status = NotDeliverableStatus
	}
	return report
}

// notDeliverableByDesign reports whether the card's answer is drained by its own
// producer instead of typed into a pane.
//
// ⚠️ A cron producer's target is its own label, so no session id can exist for
// it and an arm's refusal is the design working. Classified from the producer
// kind and the recorded target, never from an outcome, so it holds whether the
// arm refused, never ran, or ran and wrote nothing. Reading these cards `failed`
// painted the undeliverable badge red on correct behaviour and trained the
// operator to ignore it (2026-12-11: 11 of the board's 14 `failed` cards were
// exactly this).
func notDeliverableByDesign(item *Item, targetSession string) bool {
	return item.ProducerKind == CronProducerKind && !isUUID(targetSession)
}

// deriveAbsentReport is the "no arm wrote a record" half of
// deriveDeliveryReport, split out so the absence branch stays flat.
func deriveAbsentReport(item *Item) *DeliveryReport {
	report := &DeliveryReport{ItemID: item.ItemID}
	// No record. Which absence this is turns on whether a record could have
	// existed at all — and that is a question about when the item's answer
	// was ROUTED, not when the item was created.
	//
	// ⚠️ The attempting arm is not the answering arm, so an attempt can only
	// happen strictly AFTER an answer. An item created before the epoch and
	// answered after it was inside the trail's window: reading it
	// `pre_trail_unknown` would hide a real, actionable `never_attempted`,
	// which is the failure this record exists to remove. An unanswered item
	// has no answer time, so it falls back to CreatedAt.
	since := item.CreatedAt.Time()
	if item.AnsweredAt != nil {
		since = item.AnsweredAt.Time()
	}
	switch {
	case itemHasNoDeliverableSession(*item):
		// ⚠️ "No arm ever picked its answer up" is not the truth for a card the
		// producer itself drains through the history route, and the undeliverable
		// marker counts `never_attempted`.
		//
		// ⚠️ The target comes from LivenessRef, never from Item.Target. Target is
		// the ESCALATION tier (`operator`, or a manager tier) — who must answer —
		// and it is never a session id, so testing it here made the guard
		// vacuous and swallowed every no-attempt cron card, including one whose
		// `owner:<uuid>` ref a session could still be delivered to (caught in
		// review, 2026-12-11). sessionIDFromRef is the same resolution the arm
		// performs, so the two cannot disagree about which session a card names.
		report.Status = NotDeliverableStatus
	case since.Before(DeliveryTrailEpoch):
		report.Status = PreTrailUnknownStatus
	default:
		report.Status = NeverAttemptedStatus
	}
	return report
}

// DeliveryAttempts returns every recorded delivery attempt, keyed by item id.
//
// ⚠️ One read transaction for the whole population, and that is the reason it
// exists rather than a loop over Delivery: Delivery opens a transaction per
// item, which a metrics scrape over every card cannot afford. Both read the
// same records, so the two can disagree about the number of transactions and
// never about an attempt.
//
// The key is the item id as the attempts bucket stores it, converted back to
// ItemID rather than carrying a second key space. An empty bucket yields an
// empty non-nil map, so a caller can range over it without a nil check.
func (a *attentionStore) DeliveryAttempts(
	ctx context.Context,
) (map[ItemID]DeliveryAttempt, error) {
	attempts := make(map[ItemID]DeliveryAttempt)
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.attempts.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, attempt DeliveryAttempt) error {
				attempts[ItemID(key)] = attempt
				return nil
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "delivery attempts failed")
	}
	return attempts, nil
}

// DeliveryAttemptsEach walks every recorded delivery attempt in one read
// transaction and hands each to visit, without building the map
// DeliveryAttempts returns.
//
// ⚠️ It exists for a caller that folds the attempts into an aggregate and needs
// only some of them: the map holds every attempt at once, and a caller that
// keeps a few fields of the delivered ones pays for the rest. It reads exactly
// the records DeliveryAttempts reads, so the two cannot disagree about an
// attempt — only about how many of them are retained.
//
// A visitor error stops the walk and is returned unchanged.
func (a *attentionStore) DeliveryAttemptsEach(
	ctx context.Context,
	visit func(ItemID, DeliveryAttempt) error,
) error {
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.attempts.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, attempt DeliveryAttempt) error {
				return visit(ItemID(key), attempt)
			},
		)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "delivery attempts each failed")
	}
	return nil
}
