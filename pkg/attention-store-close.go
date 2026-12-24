// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the shared close transition and the lost-answer count it
// drives. It lives beside attention-store-impl.go rather than inside it because
// that file sits at the repository's 2000-line ceiling.

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
	"github.com/golang/glog"
)

// attentionCloseCarrier names the close paths in the delivery trail, for an
// answered card that closed before any arm carried its answer.
//
// ⚠️ `held` is the honest outcome here and `failed` is not: nothing went wrong
// and no delivery was attempted. The gate resolved through a path that carries
// no answers — the answered sweep retiring the card an hour after it was
// answered, a hook event closing it, an explicit close route — so the answer had
// nowhere left to go. Recording it `failed` would report a delivery fault that
// never happened.
//
// ⚠️ The carrier says *gate resolved*, not *which* closer acted. The item's own
// `close_reason` is the field for naming a path, and [[Attention Item Schema]]
// § Fields forbids it on an answered item's close ("the reason is the answer
// itself"). The delivery trail's question is narrower — did an arm look at this
// answer — and this value answers exactly that.
const attentionCloseCarrier = "watcher:gate-resolved"

// attentionNothingToDeliverCarrier names the close paths in the delivery trail,
// for an answered card whose answer carried NOTHING any arm could carry.
//
// ⚠️ Distinct from attentionCloseCarrier on purpose, and the distinction is the
// whole fix. Both records are `held` (nothing went wrong, no delivery was
// attempted), so outcome cannot tell them apart — [[Attention Item Schema]]
// § Delivery attempts says the counter separates them by CARRIER, never by
// outcome. `watcher:gate-resolved` means an answer existed and no arm carried
// it: a lost answer. This one means there was nothing to carry:
//
//   - `answer.kind: hidden` — the board's corner X, "handled elsewhere, deliver
//     nothing". The operator answered the gate in the pane; the card exists only
//     to be taken off the board.
//   - no answer content at all — `decision`, `answer` and `answers` all empty,
//     which is what a supervisor-channel answer (`answer_permission`) leaves on
//     the record: the content reached the session through the supervisor's own
//     channel, so no delivery arm has anything to type.
//
// ⚠️ Without this record the card reads `never_attempted` (no record, answered
// after the trail epoch), which § Delivery attempts flags as undelivered — the
// same false alarm in a different surface. So the close writes a record either
// way; only the carrier changes.
const attentionNothingToDeliverCarrier = "watcher:nothing-to-deliver"

// operatorDismissedCarrier names an OPERATOR-initiated close of a held card —
// the board's corner X. It is deliberately NOT the watcher's undeliverable
// carrier: that one asserts the watcher GAVE UP on delivery, while a corner X is
// the operator deliberately dismissing the card (the 2026-11-21 ruling keeps the
// control). Keeping the two apart lets a census on the watcher's carrier read
// zero without forbidding the operator's own close.
const operatorDismissedCarrier = "operator:board:dismissed"

// answerCarriesDelivery reports whether any delivery arm has something to carry
// for item's answer.
//
// ⚠️ It composes the ARMS' OWN predicates rather than inventing a third
// definition: the prose arm's is answerText, and the menu arm's is
// menuHandledElsewhere over item.Answers. A predicate written independently here
// would drift from what the arms actually do, and the two would disagree about a
// card — the drift the carrier rules exist to prevent.
//
// ⚠️ `skip` counts as delivery: it is a DECLINE, and the prose arm delivers it
// as declineText. Only `hidden` and an empty answer carry nothing.
func answerCarriesDelivery(item Item) bool {
	if _, ok := answerText(item); ok {
		return true
	}
	return len(item.Answers) > 0 && !menuHandledElsewhere(item)
}

// itemOffersSelectableOptions reports whether the stored item offers the
// operator at least one choice — its single top-level option set, or any
// per-tab question's options.
//
// ⚠️ It mirrors hasSelectableOptions, which makes the same decision on a
// PushRequest at mint time. The two must agree: a card the push path keeps a
// `pick` because its questions carry choices is exactly a card this predicate
// must call a question, or a multi-tab card would be normalised into the pick
// class and then treated as option-less on close.
func itemOffersSelectableOptions(item Item) bool {
	if len(item.Options) > 0 {
		return true
	}
	for _, question := range item.Questions {
		if len(question.Options) > 0 {
			return true
		}
	}
	return false
}

// closeItem performs the shared close transition: it stamps ClosedAt, persists
// the item, records the lost-answer candidate when the item was answered but
// never attempted, and writes the terminal delivery record that says so.
//
// ⚠️ ONE helper for every close site. There are three today — Close, the
// answered sweep's closeAnsweredItem, and the redundant-re-raise sweep's
// closeOpenItem — and a fourth close site added later calls this rather than
// repeating the write, so it cannot silently miss the candidate or the record.
//
// Callers validate the transition first (ValidateTransition runs before their
// own pre-write mutations), so this helper does not re-validate; it assumes the
// item is about to move to ClosedState legally.
//
// ⚠️ It does NOT move the counter, in either half. The durable total is settled
// by finalizeLostAnswers after LostAnswerGrace, and the in-process counter is
// added by that pass's caller once its transaction commits — so the two stay
// equal and a close that aborts rolls back its candidate. See countLostAnswer
// for why the verdict cannot be taken here.
func (a *attentionStore) closeItem(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	closeArm string,
) error {
	now := a.currentDateTimeGetter.Now()
	item.State = ClosedState
	item.ClosedAt = &now
	if err := a.putItem(ctx, tx, *item); err != nil {
		return err
	}
	if err := a.cancelPendingDelivery(ctx, tx, item.ItemID); err != nil {
		return err
	}
	// ⚠️ AFTER the candidate is recorded, never before: the candidate's meaning is
	// "answered, closed, no record existed when it closed", and writing the record
	// first would silently zero the metric rather than fix it. Both facts are true
	// and both are worth keeping — the answer was lost, and this is why.
	if err := a.countLostAnswer(ctx, tx, item); err != nil {
		return err
	}
	return a.recordCloseAttempt(ctx, tx, item, now, closeArm)
}

// Close applies open -> closed or answered -> closed. Closing an item that is
// already closed is rejected with ErrIllegalTransition — see CloseIfOpen for the
// idempotent variant a producer-side withdrawal uses.
func (a *attentionStore) Close(
	ctx context.Context,
	itemID ItemID,
	answeredBy string,
	answeredClient *AnsweredClient,
) (*Item, error) {
	return a.close(ctx, itemID, answeredBy, answeredClient, false, "")
}

// CloseIfOpen closes an item that is still open, answered or awaiting evidence,
// and reports whether it performed the close. An item already closed is a no-op
// that reports false with no error.
//
// ⚠️ The already-closed case is a SUCCESS, not a suppressed failure. The caller
// that reaches it is a producer-side withdrawal whose intent is "this card must
// not be open", and another closer reaching the card first satisfies that intent
// rather than racing it. Measured 2026-12-07 on `park:d8c941d1`: the board arm
// closed the card at 19:22:08 and the wake job's retract, holding a snapshot
// taken before it, ran at 19:22:45 — logging `transition closed -> closed` for a
// card the retract had, in effect, already closed.
func (a *attentionStore) CloseIfOpen(ctx context.Context, itemID ItemID) (bool, error) {
	item, err := a.close(ctx, itemID, "", nil, true, "")
	if err != nil {
		return false, err
	}
	return item != nil, nil
}

// CloseWithReason closes an item its session record no longer reports as the
// open question, recording why in `close_reason`.
//
// ⚠️ It is idempotent and names NO arm. The caller is the question reconciler,
// which reads the board once per pass; another closer may retire the card in the
// gap, and a reconcile is a withdrawal, not an answer path. Naming an arm would
// also be refused for a permission card — stampCloseArm allows only the
// operator's arm to close one — while an arm-less close is the producer-side
// withdrawal the schema already provides for.
func (a *attentionStore) CloseWithReason(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
) (*Item, error) {
	if reason == "" {
		return nil, errors.Wrapf(ctx, validation.Error, "close reason is required")
	}
	if err := reason.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate close reason failed")
	}
	return a.close(ctx, itemID, "", nil, true, reason)
}

// workerExitedWhileLive refuses a `worker_exited` close whose permission card
// declares a `session:` liveness ref that still reads live.
//
// ⚠️ The store cannot verify an arbitrary caller's claim that a worker exited,
// so it checks the one fact it can read: a live session is refused. The probe
// runs in its own read transaction, BEFORE the close write, because it reads a
// host-local registry and must not hold bbolt's single writer lock. A card whose
// ref is not a `session:` ref, or whose item is not an open permission card,
// passes through to the in-transaction guards; a not-found item is left to the
// close path's own error.
func (a *attentionStore) workerExitedWhileLive(ctx context.Context, itemID ItemID) error {
	var item *Item
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		stored, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return err
		}
		item = stored
		return nil
	})
	if err != nil {
		return errors.Wrap(ctx, err, "read item for worker_exited liveness check failed")
	}
	if item == nil ||
		item.AnswerMechanism != PermissionAnswerMechanism ||
		item.State != OpenState ||
		item.AnsweredAt != nil {
		return nil
	}
	model, value, err := item.LivenessRef.Parse(ctx)
	if err != nil || model != SessionLivenessModel {
		return nil
	}
	if a.sessionLivenessChecker != nil && a.sessionLivenessChecker.IsLive(ctx, value) {
		return errors.Wrapf(
			ctx,
			ErrWorkerExitedWhileLive,
			"item %s names session %s which still reads live; worker_exited refused",
			itemID,
			value,
		)
	}
	return nil
}

// close is the shared body of Close, CloseIfOpen and CloseWithReason.
// idempotent is the ONLY difference between the first two: when it is set, an
// item already in ClosedState ends the transaction successfully with a nil
// result instead of a transition error. reason, when set, is written to
// `close_reason` before the transition commits.
func (a *attentionStore) close(
	ctx context.Context,
	itemID ItemID,
	answeredBy string,
	answeredClient *AnsweredClient,
	idempotent bool,
	reason CloseReason,
) (*Item, error) {
	// Every write drops the cached history page: the answer it would
	// otherwise serve predates this change.
	defer a.historyPage.invalidate()
	// ⚠️ The worker_exited liveness probe reads the host-local session registry,
	// so it runs BEFORE the write transaction, never under bbolt's single writer
	// lock (the same rule dueDefaultedKeys states for its probe).
	if reason == WorkerExitedCloseReason {
		if err := a.workerExitedWhileLive(ctx, itemID); err != nil {
			return nil, err
		}
	}
	// ⚠️ The attempt-counts cache is deliberately NOT invalidated here. A close
	// writes an attempt count only for an operator dismissal of a claimless
	// permission gate, and that write touches `LastReason` alone (plus
	// `LastAttemptedAt` on a record with Count 0, which reads the same as an
	// absent one). The watcher consumes only `Count` and `LastAttemptedAt`, and
	// `DeliveryReports` reads the DB directly, so no consumer of the cached
	// population can observe the dismissal. Invalidating here instead made the
	// cache useless in practice: every park retract (manager wake, 10 s cadence)
	// dropped it, and the watcher rebuilt the whole bucket roughly every 6–10 s
	// — measured 1.08 % of the alloc_space delta on v0.134.0, above the < 1 % bar.
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, done, err := a.closeTarget(ctx, tx, itemID, answeredBy, idempotent, reason)
		if err != nil || done {
			return err
		}
		if err := a.stampArmForClose(ctx, tx, item, itemID, answeredBy, answeredClient); err != nil {
			return err
		}
		if reason != "" {
			item.CloseReason = reason
		}
		if err := a.closeItem(ctx, tx, item, answeredBy); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		result = item
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "close failed")
	}
	return result, nil
}

// closeTarget reads the item and applies every refusal that must run BEFORE the
// transition. done reports that an idempotent close has nothing left to do.
func (a *attentionStore) closeTarget(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	answeredBy string,
	idempotent bool,
	reason CloseReason,
) (*Item, bool, error) {
	item, err := a.store.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil, false, errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
		}
		return nil, false, errors.Wrap(ctx, err, "get item failed")
	}
	// ⚠️ The already-closed no-op sits BEFORE the transition check, because that
	// check is exactly what refuses it. It widens nothing: only CloseIfOpen
	// passes idempotent, and Close keeps its contract.
	if idempotent && item.State == ClosedState {
		return nil, true, nil
	}
	if err := ValidateTransition(ctx, item.State, ClosedState); err != nil {
		return nil, false, err
	}
	// A HELD card is retired only by an ARM-CAUSED close, and only once a
	// delivery arm has looked at the answer — see heldCloseAllowed for why both
	// halves are load-bearing.
	attempt, attemptErr := a.attempts.Get(ctx, tx, itemID.String())
	if attemptErr != nil && !isNotFound(attemptErr) {
		// An unreadable trail is handed to heldCloseAllowed as-is; it treats that
		// as never-attempted, which is the safe direction for an abandonment
		// guard.
		glog.Warningf("held-close attempt read for item %s failed: %v", itemID, attemptErr)
	}
	if err := heldCloseAllowed(ctx, *item, itemID, answeredBy, attempt, attemptErr); err != nil {
		return nil, false, err
	}
	// A manager-tier gate is not the producer's to withdraw: an arm-less,
	// reason-less close must not retire it before a manager is dispatched. See
	// managerTierCloseAllowed.
	if err := managerTierCloseAllowed(
		ctx, *item, itemID, answeredBy, reason, attempt, attemptErr,
		a.currentDateTimeGetter.Now(),
	); err != nil {
		return nil, false, err
	}
	// The worker_exited reason is scoped to an open, unanswered permission card;
	// other card classes and answered cards stay out of its reach.
	if err := workerExitedCloseAllowed(ctx, *item, itemID, reason); err != nil {
		return nil, false, err
	}
	// A tier-manager held card's question reconciler close must wait out the
	// answer grace window: the manager's in-memory answer ends the question, and
	// the store write that records it waits out the same window and reposts with
	// the live invocation claim. Closing inside the window makes that retry land
	// on a closed card. See managerTierCloseDeferred.
	if managerTierCloseDeferred(
		*item, attempt, attemptErr, reason, a.currentDateTimeGetter.Now(),
	) {
		return nil, false, errors.Wrapf(
			ctx,
			ErrManagerTierCloseDeferred,
			"item %s is held for a manager (rule=tier-manager) and inside the %s answer grace window; deferring the %s close",
			itemID,
			ManagerTierAnswerGrace,
			reason,
		)
	}
	return item, false, nil
}

// stampArmForClose reads the item's claim and stamps the close arm.
//
// ⚠️ A permission gate is closeable by the OPERATOR's arm only. A live claim
// means the prompt can still be released (the board offers Deny); a claimless
// gate is closed by the operator's own X — a headless card is claimless for its
// whole life, so this is the operator dismissing it, and any other arm is still
// refused. Measured 2026-12-04: a permission card whose 15-minute park was long
// gone could not be dismissed — the frontend X was inert and the server refused
// the close.
func (a *attentionStore) stampArmForClose(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	itemID ItemID,
	answeredBy string,
	answeredClient *AnsweredClient,
) error {
	claim, claimErr := a.claims.Get(ctx, tx, itemID.String())
	if claimErr != nil && !isNotFound(claimErr) {
		return errors.Wrap(ctx, claimErr, "get claim failed")
	}
	hasClaim := claimErr == nil && claim != nil &&
		a.currentDateTimeGetter.Now().Time().Before(claim.ExpiresAt.Time())
	return stampCloseArm(ctx, item, itemID, answeredBy, answeredClient, hasClaim)
}

// stampCloseArm records the arm on the open -> closed row only — that row is
// the acknowledgement of an `ack` item, which the schema routes to answered_by
// with answered_at left unset because nothing is routed back. On the
// answered -> closed row answered_by already names the arm that answered, and
// writing here would replace it with the arm that merely closed.
//
// The client rides that same row and only when an arm caused it, because the
// schema sets the field on an *arm-caused* open -> closed: a producer
// withdrawing its own item through this route names no arm, and recording a
// client for it would put a causer on the record that the schema does not name.
//
// ⚠️ A HELD card is `open` with AnsweredAt set: the store holds an answer it has
// not yet delivered, and the board renders it as a dimmed record. From
// 2026-11-21 the board's corner X closes it, and this write must be skipped for
// it — the item is already answered, so overwriting AnsweredBy would replace the
// arm that answered with the arm that merely closed. Its `permission` arm also
// already carries its Decision, so the unanswered-gate refusal below does not
// describe it: closing a held gate retires a card whose answer was recorded, it
// does not consume an unanswered one. See [[Attention Item Schema]] § The corner
// X's dimmed row and § The held card.
func stampCloseArm(
	ctx context.Context,
	item *Item,
	itemID ItemID,
	answeredBy string,
	answeredClient *AnsweredClient,
	hasClaim bool,
) error {
	if item.State != OpenState || item.AnsweredAt != nil {
		return nil
	}
	// A `permission` item leaves `open` only through a write that records a
	// decision, EXCEPT the operator's own dismissal of a CLAIMLESS gate. A live
	// claim means the prompt can still be released (the board offers Deny, which
	// carries a decision), so an arm-caused close is refused. ⚠️ "No claim" is
	// NOT "park gone": a headless card is claimless for its whole life, including
	// its live park, so only the operator's arm (the corner X) may dismiss it —
	// any other arm still gets the refusal, because closing a live headless gate
	// consumes its only card-side release path and the worker waits out its
	// wrapper timeout.
	if item.AnswerMechanism == PermissionAnswerMechanism && answeredBy != "" {
		if hasClaim || !operatorArm(answeredBy) {
			return errors.Wrapf(
				ctx,
				ErrPermissionCloseWithoutDecision,
				"item %s is a permission gate and a close naming arm %q records no decision",
				itemID,
				answeredBy,
			)
		}
	}
	// A manager park card is closed only by its producer's retract (the empty
	// arm), never acknowledged away: see ErrParkCardCloseWhileParked.
	if managerParkCardArmClose(item, answeredBy) {
		return errors.Wrapf(
			ctx,
			ErrParkCardCloseWhileParked,
			"item %s is a park card and arm %q may not close it while the session is parked",
			itemID,
			answeredBy,
		)
	}
	// An operator-tier message card may not be closed by a lower arm. The empty
	// arm is allowed here: a producer withdrawing its own card names no actor and
	// answers nothing.
	if operatorTierLowerArmRefused(item, answeredBy, true) {
		return errors.Wrapf(
			ctx,
			ErrOperatorTierLowerArm,
			"item %s is operator-tier and arm %q may not close it",
			itemID,
			answeredBy,
		)
	}
	// ⚠️ An UNANSWERED card that carries a selectable choice is a live question,
	// and the arm-caused close below records no answer — it stamps answered_by
	// with answered_at unset, the schema's ACK row. On a question card that row
	// reads "acknowledged" while the question was never put to anyone, and
	// `closed` is terminal, so the operator's only answer path is consumed.
	// Measured 2026-12-01: a manager's arm dismissed 11 close-obsolete-decide:*
	// pick cards within a minute of posting, answer: null; all eleven were still
	// live questions eleven days later.
	//
	// ⚠️ The choice is tested at BOTH levels a card can carry one: the item's own
	// Options and any per-tab Question's Options. A multi-question card keeps its
	// choices on the questions (`Item.Questions` supersedes the item-level set),
	// and normalizeInterruptClass keeps it a pick for exactly that reason — so a
	// guard reading only item.Options would leave the same defect open for that
	// shape.
	//
	// ⚠️ Keyed on a NON-EMPTY, NON-OPERATOR arm only. The empty arm is a producer
	// withdrawing its own card — it answers nothing, so there is no
	// acknowledgement to mistake for an answer. An operator arm (the board's
	// corner X, `attention-board`) is the operator deliberately retiring the
	// question and keeps working unchanged.
	if item.State == OpenState &&
		item.AnsweredAt == nil &&
		itemOffersSelectableOptions(*item) &&
		answeredBy != "" &&
		!operatorArm(answeredBy) {
		return errors.Wrapf(
			ctx,
			ErrUnansweredQuestionClose,
			"item %s is an unanswered question card and arm %q may not close it",
			itemID,
			answeredBy,
		)
	}
	item.AnsweredBy = answeredBy
	if answeredBy != "" {
		item.AnsweredClient = answeredClient
	}
	return nil
}

// recordCloseAttempt writes the terminal delivery record for an answered card
// that a close path retired before any arm carried its answer.
//
// ⚠️ Without this, a card answered through one of the close paths that do not
// carry answers ends `never_attempted` — the read surface says *no arm ever
// picked this answer up*, which is indistinguishable from a delivery that was
// never even looked at, and the operator cannot tell whether their answer
// arrived. Measured live 2026-11-17: 5 of the 61 answered cards closed since
// 23:00 read `never_attempted`, two of them carrying a real answer.
//
// ⚠️ It lives in closeItem, not in each caller, for the same reason
// countLostAnswer does: every close site already funnels through this helper, so
// a fourth close path added later cannot silently skip the record. The close
// sites are Close, the answered sweep's closeAnsweredItem, and the
// redundant-re-raise sweep's closeOpenItem.
//
// ⚠️ An existing DELIVERED or FAILED record is never overwritten. A `delivered`
// must not be downgraded to `held` by the sweep retiring a card an hour after a
// successful delivery, and a `failed` from a real attempt is a better record
// than a post-hoc one. The record is written once, at the close transition,
// which is also why it cannot repeat on a poll: a close is terminal.
//
// ⚠️ AMENDED 2026-11-22 — one upgrade is legal, and it is not an overwrite of a
// verdict. A card still `retrying` when it is closed ends its delivery here:
// the close is terminal, so no later attempt can carry the answer. Left as
// `retried` the record reads "still trying" forever and carries no undeliverable
// marker, so the operator is never told the answer was abandoned — measured
// 2026-11-22 on the live board, nine `permission` cards. markAbandonedRetry
// takes that record over with the same marker the delivery bound writes.
//
// ⚠️ The failure is returned, not logged and swallowed. A close that committed
// without its record is exactly the defect this helper removes, so the
// transaction must abort instead — the item stays answered and the sweep retries
// on its next tick.
func (a *attentionStore) recordCloseAttempt(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	now libtime.DateTime,
	closeArm string,
) error {
	if item.AnsweredAt == nil {
		// ⚠️ An OPERATOR dismissal of a claimless permission gate is NOT an ack
		// clear: the operator's X IS the record, so it must say so, with a reason,
		// rather than read as a clear that answers nothing. Every other no-answer
		// close stays a clear (a redundant re-raise, an expired ask, an ack).
		if item.AnswerMechanism == PermissionAnswerMechanism && operatorArm(closeArm) {
			return a.recordOperatorDismissal(ctx, tx, item, now)
		}
		return nil
	}
	existing, err := a.attempts.Get(ctx, tx, item.ItemID.String())
	switch {
	case err == nil:
		return a.markAbandonedRetry(ctx, tx, item, existing, now, closeArm)
	case !isNotFound(err):
		return errors.Wrap(ctx, err, "get delivery attempt failed")
	}
	attempt := DeliveryAttempt{
		ItemID:      item.ItemID,
		Carrier:     closeAttemptCarrier(*item),
		Outcome:     HeldOutcome,
		AttemptedAt: now,
	}
	if err := attempt.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate close attempt failed")
	}
	if err := a.attempts.Add(ctx, tx, item.ItemID.String(), attempt); err != nil {
		return errors.Wrap(ctx, err, "add close attempt failed")
	}
	glog.V(2).Infof(
		"job=attention-watcher action=close_attempt item=%s carrier=%s outcome=%s",
		item.ItemID,
		attempt.Carrier,
		HeldOutcome,
	)
	return nil
}

// recordOperatorDismissal records the operator's dismissal of a claimless
// permission gate: the marker, under the operator's own carrier, with a reason.
//
// ⚠️ The card was never answered, so there is no answer whose delivery is in
// question — but the dismissal is a deliberate operator act, and a row that read
// as an ack clear would lose it. The reason travels on the attempt-count record,
// which the delivery report falls back to.
func (a *attentionStore) recordOperatorDismissal(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	now libtime.DateTime,
) error {
	// The count record is written below; the commit hook invalidates the cached
	// count population once this transaction commits.
	a.attemptCountsDirty.Store(true)
	attempt := DeliveryAttempt{
		ItemID:      item.ItemID,
		Carrier:     operatorDismissedCarrier,
		Outcome:     FailedOutcome,
		AttemptedAt: now,
	}
	if err := attempt.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate operator dismissal failed")
	}
	if err := a.attempts.Add(ctx, tx, item.ItemID.String(), attempt); err != nil {
		return errors.Wrap(ctx, err, "add operator dismissal failed")
	}
	// The reason rides the attempt-count record, the field the delivery report
	// reads — written in THIS transaction, because NoteAttemptReason opens its own
	// and bbolt would deadlock against the close's write lock.
	const reason = "operator dismissed a permission gate whose park was gone"
	count := DeliveryAttemptCount{ItemID: item.ItemID, LastAttemptedAt: now}
	if existing, getErr := a.attemptCounts.Get(ctx, tx, item.ItemID.String()); getErr == nil {
		count = *existing
	}
	count.LastReason = reason
	if err := a.attemptCounts.Add(ctx, tx, item.ItemID.String(), count); err != nil {
		return errors.Wrap(ctx, err, "add operator dismissal reason failed")
	}
	glog.V(2).Infof(
		"job=attention-watcher action=close_marker item=%s carrier=%s outcome=%s reason=%q",
		item.ItemID,
		operatorDismissedCarrier,
		FailedOutcome,
		reason,
	)
	return nil
}

// markAbandonedRetry upgrades a still-`retrying` record to the undeliverable
// marker when a close retires a held card.
//
// ⚠️ It only upgrades `retried`. A `delivered` is never downgraded, a `failed`
// is already the marker, and a `held` record means nothing was attempted (no
// delivery went wrong) — a different fact, left as recorded.
//
// ⚠️ It reuses the delivery bound's own carrier and outcome, so the record a
// close writes is indistinguishable from the one the bound writes for the same
// terminal condition: the answer will not arrive. That is deliberate — a reader
// asking "was this answer delivered?" gets one answer either way, and the
// card's `closed_at` says which path ended it.
func (a *attentionStore) markAbandonedRetry(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	existing *DeliveryAttempt,
	now libtime.DateTime,
	closeArm string,
) error {
	// ⚠️ An operator dismissal is recorded even when a WATCHER marker already sits
	// on the card — a retrying held card the bound marked `failed` and left held.
	// Without this the dismissal keeps the watcher's carrier and still counts
	// against the criterion. A `delivered` record is never downgraded.
	operator := operatorArm(closeArm)
	if operator {
		if existing.EffectiveOutcome() == DeliveredOutcome {
			return nil
		}
	} else if existing.EffectiveOutcome() != RetriedOutcome {
		return nil
	}
	// ⚠️ The attempt bucket holds ONE record per item, so the operator's carrier
	// becomes the effective one. The earlier watcher attempt is preserved in the
	// log line below as evidence rather than silently lost.
	if operator {
		glog.V(2).Infof(
			"job=attention-watcher action=close_marker_supersede item=%s prior_carrier=%s prior_outcome=%s",
			item.ItemID, existing.Carrier, existing.EffectiveOutcome(),
		)
	}
	carrier := attentionWatcherUndeliverableCarrier
	if operator {
		carrier = operatorDismissedCarrier
	}
	attempt := DeliveryAttempt{
		ItemID:      item.ItemID,
		Carrier:     carrier,
		Outcome:     FailedOutcome,
		AttemptedAt: now,
	}
	if err := attempt.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate close marker failed")
	}
	if err := a.attempts.Add(ctx, tx, item.ItemID.String(), attempt); err != nil {
		return errors.Wrap(ctx, err, "add close marker failed")
	}
	glog.V(2).Infof(
		"job=attention-watcher action=close_marker item=%s carrier=%s outcome=%s",
		item.ItemID,
		carrier,
		FailedOutcome,
	)
	return nil
}

// closeAttemptCarrier names why the close backfill is being written, so a
// reader can tell a lost answer from an answer with nothing to deliver by
// carrier alone.
//
// ⚠️ The outcome is `held` in both cases and therefore carries no information —
// [[Attention Item Schema]] § Delivery attempts says the lost-answer counter
// separates the two by carrier, never by outcome. Writing the same carrier for
// both would make the two indistinguishable on the record and re-create the
// over-count this distinction removes.
func closeAttemptCarrier(item Item) string {
	if answerCarriesDelivery(item) {
		return attentionCloseCarrier
	}
	return attentionNothingToDeliverCarrier
}

// countLostAnswer records one lost-answer CANDIDATE when item is an answered
// item whose answer carried something to deliver, with no delivery attempt ever
// recorded, and reports that it did so.
//
// The condition is "answered, closed, never attempted, and something to carry":
// AnsweredAt is what makes it an answer rather than a clear, the absence of an
// attempt record is what makes it lost, and answerCarriesDelivery is what keeps
// a hidden dismissal or a no-content supervisor answer out of the count — those
// have nothing for an arm to deliver, so no arm looking is correct rather than a
// loss. Any attempt record — delivered, held or failed — means a delivery arm
// looked, so it is not counted either; the no-target hold path is a separate
// mechanism, deliberately out of scope here.
//
// ⚠️ The verdict is NOT final here and the durable total is not moved. The
// delivery arm keeps delivering an already-closed card and writes its attempt
// record only after it has pushed the answer, so at close time a delivery can be
// in flight and invisible. Measured 2026-11-18 on the live board: five of the 24
// closes counted as lost had a `delivered` record written 22–560 ms after the
// close. Nothing at close time separates those from a genuine loss, so this
// writes a durable candidate and finalizeLostAnswers takes the verdict after
// LostAnswerGrace, re-reading the attempt trail.
//
// ⚠️ Read the attempt inside the same transaction as the close. A read failure is
// NOT a lost answer: counting it would report a condition nothing established, so
// the failure is logged and the item is left uncounted.
//
// ⚠️ A failed durable write is returned, not swallowed: a close that committed
// without its candidate would lose the fact forever. The transaction aborts, the
// item stays answered, and the sweep retries on its next tick.
func (a *attentionStore) countLostAnswer(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
) error {
	if item.AnsweredAt == nil {
		return nil
	}
	// ⚠️ An answer with nothing to deliver cannot be a LOST answer. Two shapes
	// reach this close with no attempt record precisely because no arm was
	// supposed to look: a `hidden` dismissal and a no-content supervisor answer
	// (see attentionNothingToDeliverCarrier). Counting them made the metric
	// unable to read zero — measured 2026-11-18/19: 5 of the 29 closes in the
	// counter's windows were these shapes. recordCloseAttempt still writes a
	// terminal record for them, under its own carrier, so the read surface does
	// not fall back to `never_attempted`.
	if !answerCarriesDelivery(*item) {
		return nil
	}
	_, err := a.attempts.Get(ctx, tx, item.ItemID.String())
	switch {
	case err == nil:
		return nil
	case isNotFound(err):
		if item.ClosedAt == nil {
			return nil
		}
		if err := a.addPendingLostAnswer(ctx, tx, item.ItemID, *item.ClosedAt); err != nil {
			return errors.Wrap(ctx, err, "persist pending lost answer failed")
		}
		return nil
	default:
		glog.Warningf("lost-answer check for item %s failed: %v", item.ItemID, err)
		return nil
	}
}

// addLostAnswersTotal adds count to the in-process counter for closes that have
// COMMITTED.
//
// ⚠️ It is the only writer of the in-process half, and every caller invokes it
// after db.Update returned nil. Calling it from inside a transaction would
// re-open the divergence countLostAnswer exists to close: the durable total
// rolls back on abort and this would not.
func (a *attentionStore) addLostAnswersTotal(count int) {
	if a.lostAnswers == nil {
		return
	}
	for i := 0; i < count; i++ {
		a.lostAnswers.LostAnswersTotalCounterInc()
	}
}

// cancelPendingDelivery ends an item's pending-delivery entry as cancelled
// inside the caller's transaction; a missing entry is a no-op.
func (a *attentionStore) cancelPendingDelivery(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
) error {
	pending, err := a.pendingDeliveries.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return errors.Wrap(ctx, err, "get pending delivery failed")
	}
	if pending.Status != PendingWaiting {
		return nil
	}
	now := a.currentDateTimeGetter.Now()
	pending.Status = PendingCancelled
	pending.ReasonCode = ""
	pending.Reason = ""
	pending.UpdatedAt = &now
	if err := pending.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate pending delivery failed")
	}
	return a.pendingDeliveries.Add(ctx, tx, itemID.String(), *pending)
}

// WithLostAnswers attaches the lost-answer counter the store moves on a close.
func WithLostAnswers(counter LostAnswerCounter) AttentionStoreOption {
	return lostAnswersOption{counter: counter}
}

type lostAnswersOption struct {
	counter LostAnswerCounter
}

func (o lostAnswersOption) applyAttentionStoreOption(store *attentionStore) {
	if store.lostAnswers == nil {
		store.lostAnswers = o.counter
	}
}
