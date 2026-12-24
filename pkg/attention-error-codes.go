// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Error codes this service defines for failure modes libhttp has no constant
// for. They live here rather than inline at the call site so a typo fails at
// compile time and every use is greppable from one place — which is the whole
// point of libhttp's own ErrorCodeXxx set.
//
// They are deliberately not folded into the generic libhttp codes: a caller
// that lost an answer race must be able to tell that apart from a validation
// failure, and collapsing them onto ErrorCodeValidation would erase exactly the
// distinction the compare-and-set exists to report.
//
// ⚠️ They live in `pkg` rather than `pkg/handler` because they are the wire
// names of this package's own sentinel errors — ErrAlreadyAnswered,
// ErrIllegalTransition and ErrItemNotFound are declared here, and a code is
// what those sentinels read as on the wire. A client that maps a response BACK
// into the sentinel cannot import `pkg/handler`: handler imports pkg, so the
// reverse edge is a cycle. Pairing each code with the sentinel it names is what
// lets a response round-trip an error faithfully instead of collapsing the two
// 409s.
const (
	// ErrorCodeAlreadyEscalated is the code a caller receives when another
	// session stamped the item first. Distinct from ErrorCodeItemNotOpen: the
	// item is still open and renderable, it is simply already carried.
	ErrorCodeAlreadyEscalated = "ALREADY_ESCALATED"

	// ErrorCodeItemNotOpen is the code a caller receives when escalating an
	// item that has already left the queue, so nothing would render the stamp.
	ErrorCodeItemNotOpen = "ITEM_NOT_OPEN"

	// ErrorCodeAlreadyAnswered is the code an arm receives when another arm
	// answered the item first.
	ErrorCodeAlreadyAnswered = "ALREADY_ANSWERED"

	// ErrorCodeQuestionEnded is the code a caller receives when it answers a
	// question card whose question is already over — its transcript holds a
	// tool_result for the AskUserQuestion call, or its session is gone. The
	// answer was not delivered; the card was closed failed_closed and the
	// attempt record carries the refusal with its reason.
	ErrorCodeQuestionEnded = "QUESTION_ENDED"

	// ErrorCodeQuestionAnsweredElsewhere is the code a caller receives when it
	// answers a card that closed as a duplicate because another card for the
	// same question already holds the answer. The operator's answer stays
	// recorded on the closed card; the details name the answer that is used.
	ErrorCodeQuestionAnsweredElsewhere = "QUESTION_ANSWERED_ELSEWHERE"

	// ErrorCodeItemClosed is the code an arm receives when it answers an item
	// that left the queue between the render and the answer — the
	// render-snapshot race. The item was real and open when the arm drew it; the
	// producer's exit closed it underneath the arm before the answer arrived.
	//
	// It is deliberately not ErrorCodeValidation. The request was well formed
	// and named a real item, so reporting it as a malformed request asks the
	// caller to correct something that is not wrong — and the operator reading
	// that body cannot tell "I sent it wrong" from "this had already gone".
	//
	// It is deliberately not ErrorCodeAlreadyAnswered either. A lost race means
	// another arm answered and the answer was routed; this means nobody did and
	// nothing was routed. The store keeps the two apart — ErrAlreadyAnswered
	// names the arm that won, ErrIllegalTransition names no arm because there
	// was none — and collapsing them here would erase the distinction between
	// "already handled" and "no longer exists".
	//
	// ⚠️ Both are HTTP 409, which is why a client reads this field
	// rather than the status: a status-only mapping cannot tell them apart, and
	// an answer that lost a race would report "no longer exists".
	//
	// The response carries the item's closed_at, because the terminal state is
	// the whole of what the caller can act on: the item is not coming back, and
	// the arm's next move is to return to the queue rather than to retry.
	ErrorCodeItemClosed = "ITEM_CLOSED"

	// ErrorCodePermissionCloseWithoutDecision is the code a caller receives when
	// it closes an open `permission` item naming an arm and carrying no decision.
	//
	// It is deliberately not ErrorCodeValidation, which is what it used to
	// arrive as. The request was well formed and named a real item, so reporting
	// it as a malformed request asks the caller to correct something that is not
	// wrong — and the caller cannot tell "this transition does not exist" from
	// "this close is not an acceptable way to end a gate".
	//
	// It is deliberately not the illegal-transition reading either: `open ->
	// closed` IS a row of the schema's table, so the transition exists and is
	// merely not one that records a decision. The refusal is keyed on the
	// stored item's mechanism, never on anything the caller supplied.
	ErrorCodePermissionCloseWithoutDecision = "PERMISSION_CLOSE_WITHOUT_DECISION"

	// ErrorCodeHeldCardCloseNeedsArm is the code a caller receives when it
	// closes a HELD card — an answer recorded but not yet delivered — without
	// naming the arm that caused the close.
	//
	// It is deliberately not ErrorCodeValidation: the request was well formed
	// and named a real item, and the caller's fix is to name its arm (or to
	// leave the card to the delivery arm) rather than to correct a body.
	// It is deliberately not ITEM_CLOSED or ALREADY_ANSWERED either: the card
	// is still open, and no answer was routed.
	ErrorCodeHeldCardCloseNeedsArm = "HELD_CARD_CLOSE_NEEDS_ARM"

	// ErrorCodeHeldCardNeverAttempted is the code a caller receives when it
	// closes a HELD card naming its arm while NO delivery arm has ever written a
	// record for the answer.
	//
	// It is the arm-named sibling of HELD_CARD_CLOSE_NEEDS_ARM, and it exists
	// because naming an arm was not enough: the board's corner X names
	// `attention-board`, so it passed the arm check, retired an answer no arm
	// had ever looked at, and `countLostAnswer` then counted it as lost. Measured
	// 2026-12-13 on the live board: eight such closes since the 2026-12-03
	// baseline, the last two while this very counter was being investigated.
	//
	// It is deliberately not ErrorCodeValidation: the request was well formed and
	// named a real item. The caller's fix is to let the delivery arm look at the
	// answer first — the card becomes closable as soon as any arm writes a
	// record, including the undeliverable marker.
	ErrorCodeHeldCardNeverAttempted = "HELD_CARD_NEVER_ATTEMPTED"

	// ErrorCodeUnansweredQuestionClose is the code a caller receives when it
	// closes an open, unanswered card that carries `options` naming an arm that
	// is not the operator's.
	//
	// Such a card is a live question, and the close route's arm-caused write
	// records no answer: it stamps `answered_by` with `answered_at` unset — the
	// schema's ACK row. On a question card that row reads "acknowledged" while
	// the question was never put to anyone, and `closed` is terminal, so the
	// operator's only answer path is consumed. Measured 2026-12-01: 11
	// `close-obsolete-decide:*` cards dismissed by a manager's arm within a
	// minute of posting, still live questions eleven days later.
	//
	// It is deliberately not ErrorCodeValidation: the request was well formed
	// and named a real, open item, so the caller's fix is to leave the question
	// to the operator (or to withdraw it naming no arm) rather than to correct a
	// body. It is deliberately not ErrorCodeOperatorTierLowerArm either — that
	// code is about who may settle a card whose TIER is operator, while this one
	// refuses the retirement of a question on any tier.
	ErrorCodeUnansweredQuestionClose = "UNANSWERED_QUESTION_CLOSE"

	// ErrorCodeParkCardCloseWhileParked is the code a caller receives when it
	// closes an open manager park card (`park:<sid8>`) naming an arm. The card
	// reports a prompt that lives in another session's pane; acknowledging it
	// answers nothing, so the card stays until the tracked-set watcher retracts
	// it when the pane's prompt resolves.
	ErrorCodeParkCardCloseWhileParked = "PARK_CARD_CLOSE_WHILE_PARKED"

	// ErrorCodeFlagReasonRequired is the code a caller receives when a flag
	// carries no usable reason. Distinct from ErrorCodeValidation: the request
	// may be well-formed JSON and still name no reason, and the caller's fix is
	// to supply the reason rather than to correct a malformed body.
	ErrorCodeFlagReasonRequired = "FLAG_REASON_REQUIRED"

	// ErrorCodeRatingInvalid is the code a caller receives when a rating is not
	// "up", "down" or "" (clear).
	ErrorCodeRatingInvalid = "RATING_INVALID"

	// ErrorCodeOperatorTierLowerArm is the code a caller receives when an arm
	// that is not the operator's tries to answer or close an operator-tier
	// message card — an `approve`/`decision` card, or a `pick` the placement
	// table rates operator.
	//
	// It is deliberately not ErrorCodeValidation: the request was well formed
	// and named a real, open item, so the caller's fix is to leave the card to
	// the operator rather than to correct a body. It is deliberately not
	// ITEM_CLOSED or ALREADY_ANSWERED either — the card is still open and no
	// answer was routed.
	ErrorCodeOperatorTierLowerArm = "OPERATOR_TIER_LOWER_ARM"

	// ErrorCodeNoLiveClaim is the code a caller receives when it posts a
	// board-shaped (resolver-less) decision for an interactive card that has no
	// live hook invocation. There is no channel the board can deliver through, so
	// only the pane can release the prompt.
	//
	// It is deliberately not ErrorCodeValidation: the request was well formed and
	// named a real, open item, so the caller's fix is to answer in the pane rather
	// than to correct a body. It is deliberately not ALREADY_ANSWERED or
	// ITEM_CLOSED either — the card is still open and no answer was routed.
	ErrorCodeNoLiveClaim = "NO_LIVE_CLAIM"

	// ErrorCodeGateHeld is the code a caller receives when it answers a HELD
	// permission card — a prompt queued behind another permission prompt of its
	// session whose park has not registered yet. No answer can be bound to a
	// gate that does not exist, so the answer is refused before it is recorded.
	//
	// It is deliberately not ErrorCodeValidation: the request was well formed
	// and named a real, open item, so the caller's fix is to wait until the card
	// is bound, not to correct a body. It is deliberately not ITEM_CLOSED or
	// ALREADY_ANSWERED either — the card is still open and no answer was routed.
	ErrorCodeGateHeld = "GATE_HELD"

	// ErrorCodeManagerTierAnswerGrace is the code a caller receives when an
	// automated arm answers a `permission` card the routine policy held for a
	// manager (`rule=tier-manager`) inside ManagerTierAnswerGrace.
	//
	// It is deliberately not ErrorCodeValidation: the request was well formed
	// and named a real, open item, so the caller's fix is to wait (or leave the
	// card to the manager), not to correct a body. It is deliberately not
	// ITEM_CLOSED or ALREADY_ANSWERED either — the card is still open and no
	// answer was routed.
	ErrorCodeManagerTierAnswerGrace = "MANAGER_TIER_ANSWER_GRACE"

	// ErrorCodeUnavailable is the code a caller receives when a dependency the
	// request needs is still being built and the identical request can be
	// retried. The history endpoint's answered_at filter answers it with
	// Retry-After while the answered-at index's one-time lazy build is running.
	ErrorCodeUnavailable = "UNAVAILABLE"
)
