// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the ANSWER HOLD: the two transitions that keep an answered
// card in the open set until delivery is observed, and then either settle it or
// close it undelivered. It lives beside attention-store-impl.go rather than
// inside it because that file sits at the repository's 2000-line ceiling.

import (
	"context"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// ManagerTierAnswerGrace is how long a `permission` card the routine policy
// held for a manager (`rule=tier-manager`) refuses an automated arm's answer.
//
// ⚠️ 120 s clears the wake's two-tick minimum (~20 s) and the measured answer
// latency (median 46 s), and bounds the worst case to a 120 s delay rather than
// the card's 24 h expiry. It is deliberately independent of GoalTierWindow: the
// rule keys on the attempt carrier, not on `target`, so a card that escalated
// while still carrying the hold stays governed.
const ManagerTierAnswerGrace = 120 * time.Second

// managerTierAnswerGraceRefused reports whether this answer must be refused
// because an automated arm is answering a tier-manager held permission card
// inside the grace window.
//
// ⚠️ The release write is exempt, and that exemption is load-bearing. A held
// permission card is settled by a SECOND Answer carrying `resolved_by` — the
// delivery arm's own write, which heldAnswerRefused deliberately exempts for the
// permission class so the release path can attach the resolver. That write
// carries the delivery arm, which is neither operator nor manager; without the
// exemption the guard would refuse it for up to ManagerTierAnswerGrace and every
// held card inside the window would stay open and never settle.
//
// ⚠️ The exemption is scoped to `item.AnsweredAt != nil`, i.e. a second write.
// A non-empty `resolved_by` alone is not evidence of a release write: every
// answer `attention-answer.py` posts carries one, so the automated watcher does
// too. See the inline note at the check.
func managerTierAnswerGraceRefused(
	item *Item,
	attempt *DeliveryAttempt,
	answeredBy string,
	resolvedBy string,
	now libtime.DateTime,
) bool {
	if item.AnswerMechanism != PermissionAnswerMechanism {
		return false
	}
	// ⚠️ Only a SECOND write on an already-answered card is the release write.
	// `attention-answer.py` stamps `resolved_by` from `CLAUDE_CODE_SESSION_ID` on
	// EVERY answer it posts, so the automated watcher (launched from a manager's
	// session) sends a non-empty `resolved_by` too. Exempting any non-empty value
	// let `attention-watch-auto` answer inside the window — measured 2026-12-02 on
	// item 49f33144: refused at 6.4 s without `resolved_by`, then answered at
	// 30.9 s when the watcher's own request carried the manager's inherited id.
	// The delivery arm's release write always follows the manager's first answer,
	// so `AnsweredAt != nil` separates it from an automated arm's first attempt.
	if resolvedBy != "" && item.AnsweredAt != nil {
		return false
	}
	// ⚠️ The hold is read from the durable marker, never from the top-level
	// Carrier/Outcome. Those are last-write-wins on a single mutable slot, so any
	// other arm's attempt write erased the evidence that the settle job held the
	// gate — measured 2026-12-03 on item 4864d5f1, where `claude-wrapper`'s failed
	// attempt overwrote `tier-manager`/`held` and a `supervisor` answer landed 30 s
	// into the 120 s grace with no refusal line.
	//
	// ⚠️ The top-level fallback covers a record written before the Held sub-record
	// shipped: the upgrade happens inside carryHold, which runs only on an attempt
	// write, and an answer can land before any such write. It is safe because every
	// new-code write populates Held, so the fallback only ever reads legacy data;
	// Settled == nil keeps a delivered record from being read as held.
	if attempt == nil {
		return false
	}
	if heldCarrierOf(attempt) != routineBashRuleTierManager {
		return false
	}
	if operatorArm(answeredBy) || managerArm(answeredBy) {
		return false
	}
	// asked_at is the gate's own ask time and is preferred over created_at; it is
	// a pointer and absent on items pushed before the field existed.
	base := item.CreatedAt
	if item.AskedAt != nil {
		base = *item.AskedAt
	}
	elapsed := now.Sub(base)
	if elapsed >= libtime.Duration(ManagerTierAnswerGrace) {
		return false
	}
	// The refusal is the measurement the fix exists to produce, so it carries the
	// arm and the elapsed seconds rather than only the item: "who was stopped and
	// how far into the window" is what tells a manager-first answer from an
	// automated one that merely arrived late.
	glog.V(2).Infof(
		"job=attention-store action=manager_tier_answer_grace_refused item=%s arm=%q "+
			"elapsed_s=%.1f grace_s=%.0f",
		item.ItemID,
		answeredBy,
		elapsed.Duration().Seconds(),
		ManagerTierAnswerGrace.Seconds(),
	)
	return true
}

// managerArm reports whether arm is one a manager answers a gate through. The
// goal/topic/fleet tiers answer as `manager`, and the dispatched gate answerer
// carries its own name.
func managerArm(arm string) bool {
	return arm == "manager" || strings.Contains(arm, "gate-answerer")
}

// heldCard reports whether the item is a HELD card: an answer the store has
// recorded but not yet delivered, still in the open set.
//
// ⚠️ ONE predicate for every site that asks the question — the close guard, the
// event sink's skip, and the close-time marker. A site that spelled it
// differently (`state == open && decision != nil`, say) would disagree with the
// delivery arm about which cards the hold owns, and the disagreement would show
// up as a card that is held in one path and closable in another.
func heldCard(item Item) bool {
	return item.State == OpenState && item.AnsweredAt != nil
}

// holdsAnswer reports whether Answer must leave the card OPEN (held) instead of
// settling it `answered`.
//
// ⚠️ It is the answer-time half of the hold, and it covers every answer with
// something to DELIVER — not only `permission` cards. A `permission` card always
// holds (the wrapper is parked on it, and the click is not the delivery). Every
// other class holds exactly when its answer carries content an arm must type; an
// answer with nothing to carry (an `ack`, a hidden dismissal, a no-content
// supervisor answer) settles immediately, because no arm will ever look and a
// hold would leave it open forever.
//
// Measured 2026-12-12 on item 6365e5cd658b4590df14a880e07cd476: a `message` pick
// card settled `answered` at 12:00:26 while the carrier was still refusing at
// 12:01:17, so the board showed an answer the asking session did not have.
//
// ⚠️ A card with NO deliverable session target is NOT held. A producer label
// such as `stalled-tab:<slug>` or `keeper-census` is not a session id, so no arm
// can ever type the answer into a pane or a headless worker and no `delivered`
// attempt can ever exist. The producer drains its own answer by polling
// ([[Attention Item Schema]] § Delivery attempts → `not_deliverable`), and
// `attention-ask.py poll` reads any `state: open` item as OPEN — so a hold left
// the card open forever and the producer could never read the operator's answer.
// Measured 2026-12-16: 85 stalled-tab cards and 47 cron cards sat open with
// answers set; the stalled-tabs tick logged `reason=carded` 2,441 times and
// `reason=restart` zero times.
func holdsAnswer(item Item) bool {
	if itemHasNoDeliverableSession(item) {
		return false
	}
	return item.AnswerMechanism == PermissionAnswerMechanism || answerCarriesDelivery(item)
}

// itemHasNoDeliverableSession reports whether an arm could deliver this card's
// answer into a session — false means no arm can, so holding the answer open
// waits on a delivery that cannot happen.
//
// ⚠️ Two shapes have no deliverable session, and both are keyed on the card's
// own declaration, never on a hand-built guess:
//   - a cron producer's card with a non-session target — the schema's
//     `not_deliverable` class ([[Attention Item Schema]] § Delivery attempts);
//   - a card whose liveness ref is the producer's own label (`owner:<producer
//     id>`, a non-UUID producer id) — the legacy stalled-tab and keeper-census
//     cards posted before their producer declared `cron`. The producer drains
//     the answer by polling; no session exists to deliver into.
func itemHasNoDeliverableSession(item Item) bool {
	if notDeliverableByDesign(&item, sessionIDFromRef(string(item.LivenessRef))) {
		return true
	}
	ref := string(item.LivenessRef)
	return strings.HasPrefix(ref, ownerLivenessPrefix) &&
		sessionIDFromRef(ref) == string(item.ProducerID) &&
		!isUUID(string(item.ProducerID))
}

// cardAnswered reports whether the card carries an answer an ANSWER ARM may act
// on: settled `answered`, or HELD (open + answered_at) and therefore awaiting
// delivery.
//
// ⚠️ The arms that execute an answer (the menu arm, the compact trio) keyed on
// `State == AnsweredState` alone. Since the hold now covers every deliverable
// answer, that test would make them skip a held card and its answer would never
// be executed. They ask this predicate instead, which is the same question the
// delivery arm asks.
func cardAnswered(item Item) bool {
	return item.State == AnsweredState || heldCard(item)
}

// stateAfterAnswer writes the state an answer leaves behind, once the park
// decision is known.
//
// ⚠️ Extracted from Answer to keep that method inside the lint's cognitive
// complexity bound — the same reason parkForEvidence lives in its own function.
//
// Three cases, and each one is a rule rather than a default:
//   - parked: the card waits for its claimed artifact; the park already set the
//     state and nothing here touches it.
//   - prior == answered: a `permission` card's ARM write carrying `resolved_by`.
//     The card is settled, and moving it back to open would put a settled gate
//     on the board.
//   - otherwise: HELD (open + answered_at) when the answer carries something to
//     deliver, settled immediately when it carries nothing. `answered` means the
//     asking session has it, so no card can read answered over an answer whose
//     last verdict is `retry`.
func stateAfterAnswer(item *Item, prior State, parked bool) {
	if parked || prior == AnsweredState {
		return
	}
	if holdsAnswer(*item) {
		item.State = OpenState
		return
	}
	item.State = AnsweredState
}

// heldCloseAllowed validates Close's held-card guard.
//
// ⚠️ A HELD card — open with answered_at set — is an answer the store recorded
// but has not delivered. Retiring it abandons that answer: the asking session
// never receives it and stays parked until its own timeout. The event feed's
// producer-side clear and the producer-withdrawal route both close by dedup key
// naming NO arm, and on a held card that is a path racing the delivery arm
// rather than the operator choosing to drop the answer — measured 2026-11-22 on
// the live board, nine `permission` cards left the open set `retrying` and
// carrying no undeliverable marker this way.
//
// ⚠️ It refuses a close in TWO shapes, and the second one is the one the counter
// needed. The board's corner X names `attention-board` and the operator's
// 2026-11-21 ruling keeps that control on every dimmed card, held included — so
// an arm-named close is legal. But legal is not enough: when NO delivery arm has
// ever written a record for the answer, that close retires an answer nothing has
// looked at, and `countLostAnswer` then counts it as lost from the trail's
// absence alone. Measured 2026-12-13: eight such closes since the 2026-12-03
// baseline (counter 46 → 55), one of them the card that asked how to take the
// zero-increment window. The operator's ruling of the same day is to keep
// counting those losses and stop the path: a corner X may retire a held card
// only once an arm has looked at the answer.
//
// ⚠️ The never-attempted refusal is what preserves the operator's ability to
// clear a genuinely undeliverable card: the delivery arm writes `retrying` on
// its first look and the undeliverable marker at AttentionDeliveryBound, so the
// card becomes closable exactly when something is known about the answer. The
// refusal is bounded by the arm's own cadence, not by a deadline of its own.
// See [[Attention Item Schema]] § The corner X's dimmed row and § The held card.
func heldCloseAllowed(
	ctx context.Context,
	item Item,
	itemID ItemID,
	answeredBy string,
	attempt *DeliveryAttempt,
	attemptErr error,
) error {
	if !heldCard(item) {
		return nil
	}
	if answeredBy == "" {
		return errors.Wrapf(
			ctx,
			ErrHeldCardCloseNeedsArm,
			"item %s holds an undelivered answer; a close naming no arm cannot retire it",
			itemID,
		)
	}
	// ⚠️ An unreadable trail is treated as never-attempted, not as "an arm
	// looked": the two failures are not symmetric. Refusing costs the operator a
	// retry; allowing would abandon an answer on the strength of a read that
	// failed.
	if attemptErr == nil && attempt != nil {
		return nil
	}
	return errors.Wrapf(
		ctx,
		ErrHeldCardNeverAttempted,
		"item %s holds an undelivered answer no delivery arm has looked at; it becomes closable once an arm records an attempt",
		itemID,
	)
}

// heldCarrierOf returns the carrier that recorded the manager-tier hold, reading
// the durable Held marker first and the legacy top-level fields only when no Held
// record exists.
//
// ⚠️ ONE definition for both guards that ask the question — the answer-grace
// refusal and the close-before-dispatch refusal. A second copy would drift, and
// the two would disagree about whether a gate is held the moment the legacy
// fallback changes.
func heldCarrierOf(attempt *DeliveryAttempt) string {
	if attempt == nil {
		return ""
	}
	if attempt.Held != nil {
		return attempt.Held.Carrier
	}
	if attempt.Settled == nil && attempt.Outcome == HeldOutcome {
		return attempt.Carrier
	}
	return ""
}

// managerTierCloseAllowed refuses an ARM-LESS, REASON-LESS close of a
// `permission` gate the routine policy held for a manager (`rule=tier-manager`)
// that no manager has answered yet.
//
// ⚠️ This is the close-path sibling of managerTierAnswerGraceRefused. That guard
// stops an automated arm from ANSWERING a held gate inside the grace window; this
// one stops the producer from CLOSING it outright. Both are needed because the
// close, not the answer, is what actually retires the card: the event feed's
// producer-side clear names no arm, and without this refusal it retires the held
// gate 30–90 s after it was raised, before the manager can be dispatched —
// measured 2026-12-14: 5,419 of 7,129 `rule=tier-manager` gates in a 7-day window
// closed with no answer, every one via this arm-less close, 16 min to 24 h before
// the gate's own `expires_at`.
//
// ⚠️ A REASON is exempt, and that exemption is load-bearing: `CloseWithReason` is
// the expiry sweep and the question reconciler, both of which end the card for a
// real reason (`expired`, `question_closed`) rather than the producer withdrawing
// it. Only the arm-less, reason-less withdrawal is refused, so a genuinely
// resolved question and a card past its deadline still retire normally.
// routineGatePreHoldWindow bounds how soon after creation an interactive/tab
// gate can be refused an arm-less close before its first manager hold lands.
// The settle arm holds every routine gate on its 2 s tick; a gate older than
// this never received a manager hold (an interactive/tab gate answered in the
// pane) and stays closeable. A headless gate is refused until its first hold
// lands, with no window — see managerTierPreHoldCloseRefused.
const routineGatePreHoldWindow = 4 * RoutineGateSettleInterval

func managerTierCloseAllowed(
	ctx context.Context,
	item Item,
	itemID ItemID,
	answeredBy string,
	reason CloseReason,
	attempt *DeliveryAttempt,
	attemptErr error,
	now libtime.DateTime,
) error {
	if item.AnswerMechanism != PermissionAnswerMechanism {
		return nil
	}
	// A reason names a real close path (expiry, reconcile) — never the producer
	// withdrawal this guard exists to stop.
	if reason != "" {
		return nil
	}
	// An operator or manager arm is entitled to settle the gate.
	if operatorArm(answeredBy) || managerArm(answeredBy) {
		return nil
	}
	// An already-answered card is the held-card path, guarded by heldCloseAllowed.
	if item.AnsweredAt != nil {
		return nil
	}
	// An unreadable trail is not evidence of a hold; fail open here, as the answer
	// guard does, so a store read fault cannot strand a closeable card. A
	// not-found attempt is not a read fault: it is a gate whose first
	// `hold_routine_gate` tick has not landed yet.
	if attemptErr != nil && !isNotFound(attemptErr) {
		return nil
	}
	if attempt == nil {
		return managerTierPreHoldCloseRefused(ctx, item, itemID, now)
	}
	if heldCarrierOf(attempt) != routineBashRuleTierManager {
		return nil
	}
	return errors.Wrapf(
		ctx,
		ErrManagerTierCloseBeforeDispatch,
		"item %s is held for a manager (rule=tier-manager) and not yet answered; an arm-less close cannot retire it before dispatch",
		itemID,
	)
}

// managerTierPreHoldCloseRefused refuses an arm-less close of a hook-provenance
// approve permission gate that has no attempt recorded yet.
//
// ⚠️ The arm-less close can arrive before the first `hold_routine_gate
// rule=tier-manager` tick — `attempt == nil` at close time — measured
// 2026-12-21: 3 of 15 premature closes.
func managerTierPreHoldCloseRefused(
	ctx context.Context,
	item Item,
	itemID ItemID,
	now libtime.DateTime,
) error {
	if item.ProvenanceClass != HookProvenanceClass ||
		item.InterruptClass != ApproveInterruptClass {
		return nil
	}
	// ⚠️ A headless worker's gate is classified by the settle arm on its first
	// tick, and that first tick can land well past routineGatePreHoldWindow:
	// measured 2026-12-23 on the 7-day window — first holds 13.4 s, 18.4 s and
	// 61.0 s after creation (201 of 4,199 gates > 8 s, 31 > 30 s, 10 > 60 s,
	// 5 > 120 s). The wrapper owns a headless gate's answer route, so an
	// arm-less close before its first hold must never retire it, however long
	// the classification takes.
	if item.WorkerMode == HeadlessWorkerMode {
		return errors.Wrapf(
			ctx,
			ErrManagerTierCloseBeforeDispatch,
			"item %s is a headless hook-provenance approve permission gate with no attempt recorded yet; an arm-less close cannot retire it before dispatch",
			itemID,
		)
	}
	// An interactive/tab gate answered in the pane never receives a manager
	// hold, so it stays closeable once the routine settle window has passed.
	withinHoldWindow := time.Time(now).
		Sub(time.Time(item.CreatedAt)) <=
		routineGatePreHoldWindow
	if !withinHoldWindow {
		return nil
	}
	return errors.Wrapf(
		ctx,
		ErrManagerTierCloseBeforeDispatch,
		"item %s is a hook-provenance approve permission gate with no attempt recorded yet; an arm-less close cannot retire it before dispatch",
		itemID,
	)
}

// workerExitedCloseAllowed keeps the `worker_exited` reason to the one card
// class it names: an OPEN, UNANSWERED `permission` card. A decision, approval,
// ack or message card is not the wrapper's exited-park path, and an already
// answered card is not touched.
//
// ⚠️ The live-worker check is NOT here: it reads the host-local session
// registry, so it runs before the write transaction (see
// workerExitedWhileLive), never under bbolt's single writer lock.
func workerExitedCloseAllowed(
	ctx context.Context,
	item Item,
	itemID ItemID,
	reason CloseReason,
) error {
	if reason != WorkerExitedCloseReason {
		return nil
	}
	if item.AnswerMechanism != PermissionAnswerMechanism {
		return errors.Wrapf(
			ctx,
			ErrWorkerExitedCloseRefused,
			"item %s is a %s card; worker_exited applies only to permission cards",
			itemID,
			item.AnswerMechanism,
		)
	}
	if item.State != OpenState || item.AnsweredAt != nil {
		return errors.Wrapf(
			ctx,
			ErrWorkerExitedCloseRefused,
			"item %s is already answered or not open; worker_exited applies only to an open, unanswered card",
			itemID,
		)
	}
	return nil
}

// managerTierCloseDeferred reports whether a REASON-BEARING close of an open,
// UNANSWERED `permission` card held for a manager (`rule=tier-manager`) must
// wait until the manager-tier answer grace window has elapsed.
//
// ⚠️ The question reconciler closes a card `question_closed` as soon as the
// session record says the question ended. For a tier-manager held card the
// manager answers the worker in-memory (`mcp__supervisor__answer_permission`),
// which ends the question, while the supervisor server's store write waits out
// the same 120 s grace window (`MANAGER_TIER_ANSWER_GRACE`) and reposts naming
// the live invocation claim. Closing the card inside that window leaves the
// refused answer landing on a closed card (`ITEM_CLOSED`) and the gate recorded
// `closed` with `answered_at: null` — measured 2026-12-21 on items
// `c88d4b33…`, `deb076…`, `4d8a8009…`. Deferring the close lets the grace-window
// retry land the answer while the claim is live; after the window the reconciler
// closes the card as usual.
func managerTierCloseDeferred(
	item Item,
	attempt *DeliveryAttempt,
	attemptErr error,
	reason CloseReason,
	now libtime.DateTime,
) bool {
	if reason == "" {
		return false
	}
	if item.AnswerMechanism != PermissionAnswerMechanism {
		return false
	}
	if item.State != OpenState || item.AnsweredAt != nil {
		return false
	}
	// An unreadable trail is not evidence of a hold; fail open here, as the
	// answer guard does.
	if attemptErr != nil || attempt == nil {
		return false
	}
	if heldCarrierOf(attempt) != routineBashRuleTierManager {
		return false
	}
	base := item.CreatedAt
	if item.AskedAt != nil {
		base = *item.AskedAt
	}
	return now.Sub(base) < libtime.Duration(ManagerTierAnswerGrace)
}

// heldAnswerRefused reports whether a second answer must be refused because the
// card is already answered but not yet settled (held).
//
// ⚠️ A `permission` item accepts the ARM's own write (`resolved_by` set) so the
// release path can attach the resolver; every other class keeps first-write-wins
// on a message/ack item.
func heldAnswerRefused(item *Item, resolvedBy string) bool {
	return item.AnsweredAt != nil &&
		(item.AnswerMechanism != PermissionAnswerMechanism || resolvedBy == "")
}

// answerTransitionAllowed validates Answer's open→answered compare-and-set. It
// succeeds from open, and from answered on a `permission` item only when the
// write is an ARM answer. The failure modes are distinct and a caller can tell
// them apart.
//
// It lives here rather than inline in Answer because the switch is what pushed
// that function over the repository's cognitive-complexity ceiling.
func answerTransitionAllowed(
	ctx context.Context,
	item *Item,
	itemID ItemID,
	answeredBy string,
	resolvedBy string,
	decision Decision,
	answer *Answer,
	answers Answers,
	attempts libkv.StoreTx[string, DeliveryAttempt],
	tx libkv.Tx,
	now libtime.DateTime,
) error {
	// An operator-tier card may not be answered by a lower arm. Unlike the close
	// route, the empty arm is NOT allowed here: an answer must name who gave it,
	// and an armless answer cannot be shown to be the operator's.
	//
	// ⚠️ The release write on an already-answered permission card is exempt ONLY
	// when it adds nothing but the resolver — no answer content, and a decision
	// that is empty or equal to the stored one — so a lower arm cannot re-answer
	// an already-answered operator-target card. A fresh answer to a parked
	// `awaiting_evidence` card is NOT a release write.
	releaseWrite := item.AnswerMechanism == PermissionAnswerMechanism &&
		item.AnsweredAt != nil && item.State != AwaitingEvidenceState &&
		answer == nil && len(answers) == 0 &&
		(decision == "" || decision == item.Decision)
	if !releaseWrite && operatorTierLowerArmRefused(item, answeredBy, false) {
		return errors.Wrapf(
			ctx,
			ErrOperatorTierLowerArm,
			"item %s is operator-tier and arm %q may not answer it",
			itemID,
			answeredBy,
		)
	}
	// A permission card the routine policy held for a manager gets a grace window
	// before an automated arm may answer it, so the manager's wake pass can type
	// it first. ⚠️ The attempt is read inside THIS transaction: a separate View
	// followed by this Update could let an arm answer against an attempt the
	// settle arm replaced in between. A missing record is not an error — a gate
	// that never reached the settle arm is not this rule's population.
	attempt, attemptErr := attempts.Get(ctx, tx, itemID.String())
	if attemptErr != nil && !isNotFound(attemptErr) {
		return errors.Wrap(ctx, attemptErr, "get delivery attempt failed")
	}
	if managerTierAnswerGraceRefused(item, attempt, answeredBy, resolvedBy, now) {
		return errors.Wrapf(
			ctx,
			ErrManagerTierAnswerGrace,
			"item %s is held for a manager and arm %q may not answer it yet",
			itemID,
			answeredBy,
		)
	}
	switch item.State {
	case OpenState:
		// ⚠️ The HOLD: a card answered but not yet delivered stays OPEN, so it
		// remains in the board's open set until an arm observes delivery. A second
		// answer while it is held is refused rather than overwriting the first —
		// except the ARM's own write (resolved_by set), which exists to attach the
		// resolver the release path reads and must land.
		if heldAnswerRefused(item, resolvedBy) {
			return errors.Wrapf(
				ctx,
				ErrAlreadyAnswered,
				"item %s was already answered by %s",
				itemID,
				item.AnsweredBy,
			)
		}
	case AwaitingEvidenceState:
		// ⚠️ Without this arm the parked state falls to `default`, where
		// ValidateTransition(awaiting_evidence → answered) now returns nil because
		// that row exists — so Answer returned (nil, nil) and recorded NOTHING. A
		// re-answer of a parked card is the operator settling it directly; it takes
		// the normal answer path.
	case AnsweredState:
		// ⚠️ A `permission` item accepts a second answer when that answer is an
		// ARM answer; no other class does. `resolved_by` is the discriminator — the
		// arm sources it from its own CLAUDE_CODE_SESSION_ID, the board never sends
		// it. The relaxation is scoped to this class because a permission gate is
		// answered from two surfaces and both writes must land. `message` and `ack`
		// keep the first-write-wins rule untouched.
		if item.AnswerMechanism != PermissionAnswerMechanism || resolvedBy == "" {
			// Lost the race. The schema says the loser reads back and reports; it
			// must not retry and must not route its own answer anyway.
			return errors.Wrapf(
				ctx,
				ErrAlreadyAnswered,
				"item %s was already answered by %s",
				itemID,
				item.AnsweredBy,
			)
		}
	default:
		// `closed → answered` is not a row of the schema's table — illegal from
		// every state, not merely from this one.
		return ValidateTransition(ctx, item.State, AnsweredState)
	}
	return nil
}

// SettleAnswer moves an answered-but-held item from open to answered, so the
// card leaves the open set only after an arm observed delivery.
//
// ⚠️ Idempotent: an item already answered returns unchanged, because the
// delivery arm may settle twice across a restart and the legacy shape (answered
// at Answer time) must not fail here.
func (a *attentionStore) SettleAnswer(
	ctx context.Context,
	itemID ItemID,
) (*Item, error) {
	defer a.historyPage.invalidate()
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return err
		}
		if err := a.settleAnswerItem(ctx, tx, item); err != nil {
			return err
		}
		result = item
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "settle answer failed")
	}
	return result, nil
}

// settleAnswerItem performs the settle transition on item inside tx.
//
// Extracted from SettleAnswer to keep that function inside the gocognit
// ceiling. It also records the consumption receipt for the item's current
// answer generation, in the same transaction: a pane delivery and a
// claim/consume converge on ONE receipt keyed on the answer id.
func (a *attentionStore) settleAnswerItem(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
) error {
	now := a.currentDateTimeGetter.Now()
	if item.State == AnsweredState {
		return a.recordDeliveryConsumption(ctx, tx, *item, now)
	}
	if item.State != OpenState || item.AnsweredAt == nil {
		// Nothing to settle: the item is not a held answer.
		return nil
	}
	if err := ValidateTransition(ctx, OpenState, AnsweredState); err != nil {
		return err
	}
	item.State = AnsweredState
	// ⚠️ A settle only ever happens on a CONFIRMED delivery (the caller passes
	// a `delivered` attempt), so this is the one production writer of
	// `delivered`. Without it `answer_delivery` would only ever read
	// `failed_returned` and a reader could not tell the good case apart.
	//
	// ⚠️ A card with NO deliverable session is the exception: its answer is
	// drained by the producer's poll, never delivered by an arm, so stamping
	// `delivered` would claim a delivery that never happened. It settles with
	// `answer_delivery` left empty (the schema's "unknown"), and the board's
	// derived status reads `not_deliverable` from the producer kind and target.
	//
	// ⚠️ A command-approval card is the same case: its answer is consumed by
	// the approve-run helper or executor (or declined, so nothing runs) and
	// never delivered into a session, so stamping `delivered` here would
	// claim a delivery that never happened. Its delivery trail carries the
	// consumer's own outcome instead.
	if !itemHasNoDeliverableSession(*item) && !IsCommandApprovalCard(*item) {
		item.AnswerDelivery = DeliveredAnswerDelivery
	}
	if err := a.putItem(ctx, tx, *item); err != nil {
		return err
	}
	// The kept-answer notice closes inside putItem on the settled state
	// (closeKeptNoticeOnTerminalState).
	return a.recordDeliveryConsumption(ctx, tx, *item, now)
}
