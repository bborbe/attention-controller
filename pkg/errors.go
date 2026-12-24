// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	stderrors "errors"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
)

var (
	// ErrItemNotFound is returned when no item carries the requested id.
	ErrItemNotFound = stderrors.New("item not found")

	// ErrPendingDeliveryNotWaiting is returned when a pending-delivery write
	// names an entry that is absent or has already left the waiting set
	// (delivered, cancelled, expired). The write is refused rather than
	// silently ignored, so a caller resetting the schedule cannot report success
	// for a reset that never happened.
	ErrPendingDeliveryNotWaiting = stderrors.New("pending delivery not waiting")

	// ErrAnswerSuperseded is returned when a delivery receipt names an answer the
	// item no longer carries — the card was reopened (its answer cleared) between
	// the receipt's reader observing the answer and the receipt committing.
	//
	// ⚠️ It exists so a receipt for a STALE answer cannot settle a card the
	// delivery arm has since reopened. The arm that runs an approved command reads
	// the answer, then writes a `delivered` receipt; a reopen in between clears
	// `answered_at`, and an unbound receipt would then mark the reopened card
	// delivered and suppress the operator's fresh answer. The caller must treat it
	// as "do not act on the answer you read" — not as a transient to retry.
	ErrAnswerSuperseded = stderrors.New("answer superseded")

	// ErrFailedAttemptWithoutReason refuses a `failed` delivery attempt that
	// carries no reason. A failure with no cause cannot be diagnosed: the board
	// rendered three such cards as "no reason recorded" on 2026-12-07, one of
	// them the menu arm's "gave up after 15 cycles" — logged, never stored.
	ErrFailedAttemptWithoutReason = stderrors.New("failed delivery attempt needs a reason")

	// ErrManagerSessionRequired refuses a pending-wake write or drain with no
	// manager session. The session is the record's key half: without it a wake
	// could be queued for nobody and would never be drained.
	ErrManagerSessionRequired = stderrors.New("manager session required")

	// ErrIllegalTransition is returned when a move is not a row of the schema's
	// transitions table — it is illegal from every state, not merely from the
	// one the item happens to be in.
	ErrIllegalTransition = stderrors.New("illegal transition")

	// ErrAlreadyAnswered is returned when an answer write loses the
	// compare-and-set: the item was no longer open, so another arm answered it
	// first. The loser reads back and reports; it must not retry and must not
	// route its own answer anyway.
	ErrAlreadyAnswered = stderrors.New("item already answered")

	// ErrQuestionEnded is returned by Answer when the question the card stands
	// for has provably ended before the answer arrived — its transcript holds a
	// tool_result for the AskUserQuestion call, or the session is gone. The
	// store closes the card failed_closed, records the failed attempt and
	// returns this error so the board tells the operator the click was not
	// delivered. It is deliberately not ErrAlreadyAnswered: no answer was
	// accepted, and the operator's fix is to answer in the terminal.
	ErrQuestionEnded = stderrors.New("question ended")

	// ErrQuestionAnsweredElsewhere is returned by Answer when the card it
	// answered closed as a duplicate because another card for the same question
	// already holds the answer. The store records the operator's answer on the
	// closed card and starts no delivery; the error names the answer that is
	// used so the board can tell the operator.
	ErrQuestionAnsweredElsewhere = stderrors.New("question answered elsewhere")

	// ErrAlreadyEscalated is returned when an escalation write loses the
	// compare-and-set: another session stamped the item first. The loser reads
	// back EscalatedBy and reports who holds it; it must not stamp over it,
	// which would erase the only record of who is carrying the item.
	//
	// This is NOT returned when the loser is the session that already stamped
	// the item — a manager re-running its own sweep must never be blocked by
	// its own stamp.
	ErrAlreadyEscalated = stderrors.New("item already escalated")

	// ErrItemNotOpen is returned when escalation is attempted on an item that
	// has already left the queue.
	//
	// It is deliberately not ErrIllegalTransition: escalation is not a
	// transition, and the item's state is untouched by it. The schema says a
	// stamp on a closed item is unreachable because the item has left the
	// queue, so the store refuses rather than stamping an item nothing renders.
	ErrItemNotOpen = stderrors.New("item not open")

	// ErrInvalidSessionID is returned when a value the schema requires to be a
	// session id is not one. The store refuses such a write rather than
	// normalizing it: a placeholder such as "session-a" has no UUID to normalize
	// to, so "repair" could only mean inventing an identity.
	//
	// Observed live before this check existed: `escalated_by` carried the literal
	// "session-a" on two items and a bare 8-hex prefix on a third, against
	// § Escalation's own rule. Those three predate the check and are left in
	// place — they sit on closed items and are the schema page's counterexamples.
	ErrInvalidSessionID = stderrors.New("invalid session id")

	// ErrSessionRecordNotFound is returned when a session id has no record. It is
	// the `absent` answer, and it is deliberately distinct from a record that
	// exists and is past the freshness window: `absent` is the only answer that
	// authorises a caller to resume onto a session, so collapsing the two would
	// let a stale record and a never-seen id authorise the same action.
	ErrSessionRecordNotFound = stderrors.New("session record not found")

	// ErrSessionRecordRefused is returned when an observed write does not carry
	// the token minted for the session id in its path.
	//
	// ⚠️ It is not a validation error and answers 403, never 400: the body may be
	// perfectly well formed and still be the wrong writer's. The contract states
	// the same split — "It is not a 400: the body may be perfectly well formed and
	// still be the wrong writer's. It is not a 409: nothing conflicted."
	ErrSessionRecordRefused = stderrors.New("session record write refused")

	// ErrResolverWithoutVerdict refuses an answer that names a resolver but
	// carries no verdict — `resolved_by` set with `decision`, `answer` and
	// `answers` all empty.
	//
	// ⚠️ The COMBINATION is refused, not the individual fields. `Attention Item
	// Schema` silences 9 and 11 deliberately accept an omitted `decision` and an
	// omitted `provenance_class`, on the ground that an absent value reads as a
	// pre-change item rather than as an error. That reasoning cannot reach this
	// combination: `resolved_by` was added on 2026-09-23 (silence 10), so no item
	// answered before the field existed can carry it. Silence 28 states the rule,
	// and both narrower silences are marked narrowed rather than reversed.
	//
	// The record it prevents is the one measured on card 3b682a0d on 2026-12-06:
	// `resolved_by` present, `decision: null · answer: null`, `state: answered` —
	// a manager's "no" indistinguishable from an answer that was lost.
	ErrResolverWithoutVerdict = stderrors.New("resolver recorded with no verdict")

	// ErrInvalidLivenessRef is returned when a liveness ref is not one of the
	// three models, or carries no value.
	ErrInvalidLivenessRef = stderrors.New("invalid liveness ref")

	// ErrSessionHeartbeatNotFound is returned when no heartbeat row exists for
	// a session id.
	//
	// ⚠️ It is deliberately NOT used for an unreadable store. "No row" is the
	// answer that renders a session's card Resume, so a read failure must never
	// be able to produce it — the read path reports an unreadable store as a
	// 500 and reserves this sentinel for a file that genuinely is not there.
	ErrSessionHeartbeatNotFound = stderrors.New("session heartbeat not found")

	// ErrSessionLedgerEntryNotFound is the read path's "no such row" sentinel.
	//
	// ⚠️ It is reserved for a row that genuinely is not there, exactly as the
	// heartbeat sentinel beside it is: an unreadable store reports a 500 and
	// must never be able to produce this. The distinction carries more weight
	// here than on the heartbeat path, because the row it answers for is what a
	// manager reads to decide whether a worker exists at all.
	ErrSessionLedgerEntryNotFound = stderrors.New("session ledger entry not found")

	// ErrSessionLedgerPatchInvalid is the write path's "this patch cannot be
	// applied" sentinel, and it is a CLIENT error (400), never a 500.
	//
	// ⚠️ It covers three refusals that would each otherwise be a SILENT NO-OP, and
	// silence is what makes them worth a sentinel of their own:
	//
	//   - a patch naming `session_id`, which the path owns — accepting it would
	//     mean either discarding the caller's value or moving the row;
	//   - a patch naming a field the row does not have, where a typo would
	//     otherwise be dropped by the decode and the unchanged row returned as a
	//     successful write;
	//   - a patch that would leave the row failing its own validation, which is
	//     the one way to store a row `Post` would have refused.
	//
	// ⚠️ It is deliberately NOT ErrSessionLedgerEntryNotFound: a patch against a
	// row that does not exist is `absent` (404), which is a different answer from
	// a patch that is malformed. Folding them would tell a caller its payload was
	// bad when the real answer is that the worker was never spawned.
	ErrSessionLedgerPatchInvalid = stderrors.New("session ledger patch invalid")

	// ErrPermissionCloseWithoutDecision is returned when a NON-OPERATOR arm-caused
	// close is attempted on an open `permission` item, or when ANY arm closes one
	// whose claim is live.
	//
	// A `permission` item is a gate the operator alone may answer, and the close
	// route's arm-caused write records no decision — it is the acknowledgement of
	// an `ack` item, which routes nothing back. Applying that write to a gate
	// does not clear it, it consumes it: `closed` is terminal, so the write takes
	// the gate's only answer path and the asking session stays parked.
	//
	// ⚠️ ONE exception: the OPERATOR's own arm (the board's corner X) may close a
	// CLAIMLESS permission gate. A headless card is claimless for its whole life,
	// so this is the operator dismissing a prompt whose park is gone — the only
	// control left on such a card. Every other arm is still refused, because
	// closing a live headless gate would consume its only card-side release path.
	//
	// ⚠️ It is deliberately NOT ErrIllegalTransition. `open -> closed` is a row
	// of the schema's table, so a caller told "illegal transition" would be told
	// the wrong thing — and could not tell "this transition does not exist" from
	// "this close is not an acceptable way to end a gate".
	ErrPermissionCloseWithoutDecision = stderrors.New("permission close without decision")

	// ErrOperatorTierLowerArm is returned when an arm that is not the operator's
	// tries to answer or close an operator-tier item.
	//
	// Two message-class interrupt classes are operator-tier by construction — an
	// `approve` card (and its `decision` alias), and a `pick` the placement table
	// rates operator (a manager producer, or a session producer whose payload
	// carries an operator-only word). `answered_by` is a caller declaration, so
	// the store can refuse only the declared arm, never verify it; that is the
	// same trust model every other actor field carries. The `permission` class is
	// governed separately by ErrManagerTierAnswerGrace below: a manager-tier
	// permission answer still lands, but not from an automated arm inside the
	// grace window.
	//
	// ⚠️ It is deliberately NOT ErrIllegalTransition. `open -> answered` and
	// `open -> closed` are both rows of the schema's table, so a caller told
	// "illegal transition" would be told the wrong thing — and could not tell
	// "this transition does not exist" from "this arm may not cause it".
	ErrOperatorTierLowerArm = stderrors.New("operator-tier item settled by a lower arm")

	// ErrManagerTierAnswerGrace is returned when an automated arm tries to
	// answer a `permission` card that the routine policy held for a manager
	// (`rule=tier-manager`) inside the grace window.
	//
	// ⚠️ It is a WINDOW, not a tier. After ManagerTierAnswerGrace every arm
	// answers exactly as before, so a manager that never answers delays the card
	// by the window and strands nobody past it. The operator's arms and a
	// manager's own arm answer throughout, and a release write (`resolved_by`
	// set) is exempt — without that exemption the delivery arm's own write would
	// be refused and every held card inside the window would stay open and never
	// settle.
	//
	// ⚠️ Like ErrOperatorTierLowerArm it is deliberately NOT ErrIllegalTransition
	// and NOT ErrAlreadyAnswered: the card is still open and no answer was
	// routed, so the caller's fix is to leave it to the manager, not to correct a
	// body.
	ErrManagerTierAnswerGrace = stderrors.New("manager-tier answer inside the grace window")

	// ErrHeldCardCloseNeedsArm is returned when a close naming NO arm is
	// attempted on a HELD card — an item that is `open` with `answered_at` set,
	// because the store recorded an answer it has not yet delivered.
	//
	// Retiring a held card before the delivery arm has observed delivery
	// abandons that answer: the asking session never receives it and stays
	// parked until its own timeout. The event feed's producer-side clear and the
	// producer-withdrawal route both close by dedup key naming no arm, and both
	// race the delivery arm — measured 2026-11-22 on the live board, nine
	// `permission` cards left the open set reading `retrying` and carrying no
	// undeliverable marker this way.
	//
	// ⚠️ It is deliberately NOT a refusal of every close on a held card. The
	// operator's 2026-11-21 ruling keeps the board's corner X on every dimmed
	// card, held included, and that close names `attention-board`; it is an
	// arm-caused act and stays legal. The refusal is keyed on the ABSENCE of an
	// arm, which is what distinguishes an event-driven clear from the operator
	// choosing to drop the answer.
	//
	// ⚠️ It is deliberately NOT ErrIllegalTransition: `open -> closed` is a row
	// of the schema's table. The transition exists; this caller is not entitled
	// to it while an answer is undelivered.
	ErrHeldCardCloseNeedsArm = stderrors.New("held card close needs arm")

	// ErrHeldCardNeverAttempted is returned when a close naming an ARM is
	// attempted on a HELD card whose answer no delivery arm has ever looked at —
	// there is no attempt record for it at all.
	//
	// ⚠️ Naming an arm was not enough to protect the answer. The board's corner X
	// names `attention-board`, so it passed ErrHeldCardCloseNeedsArm's check,
	// retired an answer no arm had ever seen, and `countLostAnswer` counted it as
	// lost because the trail held nothing but the close's own backfill. Measured
	// 2026-12-13: eight such closes since the 2026-12-03 baseline — the counter
	// went 46 → 54 → 55, and one of them was the very card that asked how to take
	// the zero-increment window.
	//
	// ⚠️ It refuses ONLY the never-attempted shape. A held card that carries any
	// attempt record — delivered, held, retrying, failed, or the undeliverable
	// marker — is closable as before: an arm has looked, the record already says
	// what happened to the answer, and retiring the card abandons nothing
	// invisible. That is what keeps a genuinely undeliverable card clearable by
	// the operator without waiting on a delivery that will never come.
	//
	// ⚠️ It is deliberately NOT ErrHeldCardCloseNeedsArm: that sentinel means
	// "say which arm did this", and the caller here has. This one means "let the
	// delivery arm look at the answer first".
	ErrHeldCardNeverAttempted = stderrors.New("held card close before any delivery attempt")

	// ErrManagerTierCloseBeforeDispatch is returned when an ARM-LESS, REASON-LESS
	// close is attempted on an open, UNANSWERED `permission` card that the routine
	// policy held for a manager (`rule=tier-manager`).
	//
	// Such a card is a routine permission a manager is meant to answer. The
	// producing session's hook clears its own local marker when the tool call
	// resolves, and the event feed forwards that clear as an arm-less close — which
	// retires the card 30–90 s after it was raised, before any manager is
	// dispatched. `closed` is terminal, so the gate's only manager-answer path is
	// consumed and it counts as "closed with no answer". Measured 2026-12-14: 5,419
	// of 7,129 `rule=tier-manager` gates in a 7-day window closed with no answer,
	// every one via this arm-less close, 16 min to 24 h before its own `expires_at`.
	//
	// ⚠️ A REASON is exempt. `CloseWithReason` is the expiry sweep and the question
	// reconciler, both of which end the card for a real reason (`expired`,
	// `question_closed`) rather than the producer withdrawing it. Only the
	// arm-less, reason-less withdrawal is refused, so a resolved question and a
	// card past its deadline still retire normally.
	//
	// ⚠️ An operator or manager arm is exempt: that is the gate being settled, not
	// withdrawn.
	//
	// ⚠️ It is deliberately NOT ErrManagerTierAnswerGrace. That one refuses an
	// automated arm's ANSWER inside the grace window; this one refuses the CLOSE
	// that would otherwise retire the gate before any answer can land. Both are
	// needed — the close, not the answer, is what actually removes the card.
	ErrManagerTierCloseBeforeDispatch = stderrors.New(
		"manager-tier gate closed before dispatch",
	)

	// ErrManagerTierCloseDeferred is returned when a REASON-BEARING close
	// (question-reconcile, expiry) is attempted on an open, UNANSWERED
	// `permission` card held for a manager (`rule=tier-manager`) while its
	// manager-tier answer grace window is still open.
	//
	// ⚠️ A DEFERRAL, not a refusal: the question reconciler retries on its next
	// pass and the card closes normally once `ManagerTierAnswerGrace` has
	// elapsed. The manager answers a held gate in-memory
	// (`mcp__supervisor__answer_permission`), which ends the question, while the
	// supervisor server's store write waits out the same grace window
	// (`MANAGER_TIER_ANSWER_GRACE`) and reposts naming the live invocation claim.
	// Closing the card inside that window leaves the refused answer landing on a
	// closed card (`ITEM_CLOSED`) and the gate recorded `closed` with
	// `answered_at: null` — measured 2026-12-21 on items `c88d4b33…`,
	// `deb076…`, `4d8a8009…`.
	ErrManagerTierCloseDeferred = stderrors.New(
		"manager-tier close deferred until the answer grace window elapses",
	)

	// ErrWorkerExitedCloseRefused is returned when the `worker_exited` close
	// reason is applied to anything but an open, unanswered `permission` card.
	// The reason names the exited-worker path only, so decision, approval, ack
	// and message cards stay out of its reach, and an already answered card is
	// not touched.
	ErrWorkerExitedCloseRefused = stderrors.New(
		"worker_exited close refused for a card that is not an open permission card",
	)

	// ErrWorkerExitedWhileLive is returned when a `worker_exited` close names a
	// permission card whose declared `session:` liveness ref still reads live.
	// The store cannot verify an arbitrary caller's claim that a worker exited,
	// so it checks the one thing it can read: a live session is refused.
	ErrWorkerExitedWhileLive = stderrors.New(
		"worker_exited close refused while the worker session reads live",
	)

	// ErrUnansweredQuestionClose is returned when a close naming a NON-OPERATOR
	// arm is attempted on an open, UNANSWERED card that carries `options`.
	//
	// Such a card is a live question put to the operator, and the close route's
	// arm-caused write records no answer — it writes `answered_by` with
	// `answered_at` unset, the schema's ACK row. On an ack item that row is the
	// acknowledgement; on a question card it reads "acknowledged" while the
	// question was never put to anyone, and `closed` is terminal, so the
	// operator's only answer path is consumed. Measured 2026-12-01: a Fleet
	// Manager session dismissed 11 `close-obsolete-decide:*` pick cards within
	// 29–58 s of their posting, `answer: null`; eleven days later every one of
	// those groups was still a live, operator-answerable question.
	//
	// ⚠️ TWO paths stay legal, and the refusal is keyed on neither. An EMPTY arm
	// is a producer withdrawing its own card — it names no actor and answers
	// nothing, so there is no acknowledgement to mistake for an answer. An
	// OPERATOR arm (the board's corner X, `attention-board`) is the operator
	// deliberately retiring the question. Neither may be refused here, or the
	// producer-withdrawal route and the operator's own control both break.
	//
	// ⚠️ It is deliberately NOT ErrOperatorTierLowerArm. That gate is about who
	// may settle a card whose tier is operator; this one fires on a card of ANY
	// tier that carries a question, because an unanswered question is not the
	// closer's to retire at all.
	ErrUnansweredQuestionClose = stderrors.New(
		"unanswered question card closed by a non-operator arm",
	)

	// ErrParkCardCloseWhileParked is returned when a close naming ANY arm —
	// the operator's board arm included — is attempted on an open manager park
	// card (`park:<sid8>`, produced by the manager wake job).
	//
	// The card reports a prompt parked in another session's pane, which no board
	// answer can release. An acknowledgement closed the card while the pane stayed
	// parked, and the operator was left with no card for a live gate. Measured
	// 2026-12-10: four goal managers' pane modals; each `park:` card was acked
	// within 15–30 s and closed while its modal stayed open.
	//
	// ⚠️ The EMPTY arm stays legal: it is the wake job's own retract, which
	// closes the card once the session stops being parked. That retract is the
	// card's only exit besides expiry.
	ErrParkCardCloseWhileParked = stderrors.New(
		"park card closed by an arm while its session is parked",
	)

	// ErrFlagReasonRequired is returned when a flag carries no usable reason —
	// empty, absent or whitespace-only. The store refuses before writing
	// anything: a flag without a reason is indistinguishable from a grumble and
	// cannot be counted, so the record is left exactly as it was.
	ErrFlagReasonRequired = stderrors.New("flag reason required")

	// ErrRatingInvalid is returned when a rating is not one of "up", "down" or
	// "" (clear). The store refuses before writing anything rather than
	// normalizing the value.
	ErrRatingInvalid = stderrors.New("rating invalid")

	// ErrMisrouteWeekInvalid is returned when the weekly misroute count is asked
	// for a window that is not an ISO-8601 week in the `YYYYWww` form.
	//
	// ⚠️ It exists so a malformed week is a 400 rather than an empty count. A
	// count of zero is a real answer — a week nobody flagged in — so a fallback
	// on an unparseable value would make a caller's typo indistinguishable from
	// a quiet week, which is the one reading a weekly count must never confuse.
	ErrMisrouteWeekInvalid = stderrors.New("misroute week invalid")
)

// isNotFound reports whether a libkv read failed because the thing asked for
// does not exist — either the key is absent, or the bucket itself has never
// been created.
//
// Both cases are one answer to the caller. A store that has never been written
// to has no bucket at all, and libkv reports that as a bucket error rather than
// a key error: `tx.Bucket()` fails before the key is ever consulted. Treating
// only the key case as not-found would make the very first `Get` against an
// empty store surface a 500 instead of a 404.
func isNotFound(err error) bool {
	return errors.Is(err, libkv.ErrKeyNotFound) || errors.Is(err, libkv.ErrBucketNotFound)
}

// QuestionEndedError carries the close reason a refused raced answer names.
// It unwraps to ErrQuestionEnded so callers match on the sentinel.
type QuestionEndedError struct {
	Reason CloseReason
}

// Error renders the refusal with the close reason.
func (e *QuestionEndedError) Error() string {
	return "question already ended (" + e.Reason.String() + ")"
}

// Unwrap reports ErrQuestionEnded.
func (e *QuestionEndedError) Unwrap() error { return ErrQuestionEnded }

// QuestionAnsweredElsewhereError carries the answer of the twin card that
// counts, and unwraps to ErrQuestionAnsweredElsewhere so callers match on the
// sentinel.
type QuestionAnsweredElsewhereError struct {
	Answer string
}

// Error renders the refusal with the answer that is used.
func (e *QuestionAnsweredElsewhereError) Error() string {
	return "question already answered on another card (answer: " + e.Answer + ")"
}

// Unwrap reports ErrQuestionAnsweredElsewhere.
func (e *QuestionAnsweredElsewhereError) Unwrap() error {
	return ErrQuestionAnsweredElsewhere
}
