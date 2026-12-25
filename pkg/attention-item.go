// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// ItemID is the stable unique id for an item. It survives the producer's exit,
// so an answer can name an item whose asker is gone.
type ItemID string

// String returns the item id as a string.
func (i ItemID) String() string {
	return string(i)
}

// ProducerID is who asked — the session id, agent id, or job id that made the
// claim. This is the field the answer routes back to, and the identity a
// duplicate is judged against.
type ProducerID string

// String returns the producer id as a string.
func (p ProducerID) String() string {
	return string(p)
}

// LivenessRef is how to tell whether the item's survival subject is still
// alive. Three models exist and only two probes, and the producer declares
// which model its item uses:
//
//	session:<id>     a long-lived producer whose absence is meaningful
//	owner:<id>       a producer that is supposed to exit, whose question is the
//	                 owner's to answer — its survival follows the owner's, and
//	                 an owner's absence cannot be read, so it reads as live
//	heartbeat:<path> a short-lived producer that exits by design
//
// ⚠️ None of the three removes an item any more. `expires_at` is the one clock
// that clears an item ([[Attention Item Schema]] § Expiry); liveness decides
// duplicate suppression and whether a defaulted deadline is renewed.
type LivenessRef string

// String returns the liveness ref as a string.
func (l LivenessRef) String() string {
	return string(l)
}

// Validate returns an error when the ref is neither model.
func (l LivenessRef) Validate(ctx context.Context) error {
	if _, _, err := l.Parse(ctx); err != nil {
		return err
	}
	return nil
}

// DedupKey is the value two pushes must share to be the same item. Duplicate
// suppression compares this, not the prose.
type DedupKey string

// String returns the dedup key as a string.
func (d DedupKey) String() string {
	return string(d)
}

// InterruptClass is the producer's declaration of how much this deserves the
// operator — the channel ladder's rung, declared at push time. Stored, never
// derived: the store never reorders, recomputes or promotes.
type InterruptClass string

// String returns the interrupt class as a string.
func (i InterruptClass) String() string {
	return string(i)
}

// Payload is the operator-facing content: the question, the gate, the failure.
// Plain, self-explaining sentences — no pane ids, session ids or commit SHAs in
// the sentence being read.
type Payload string

// String returns the payload as a string.
func (p Payload) String() string {
	return string(p)
}

// ItemContext is the operator-facing background for an ask — what is being built
// and why, what is blocked until the answer, what each option changes.
//
// It carries Payload's contract (plain, self-explaining sentences, no machine
// handles) and is deliberately a separate field rather than more Payload: the
// question has to stay readable on its own at the top of a board row, and
// folding the background into it buries the ask.
type ItemContext string

// String returns the context as a string.
func (c ItemContext) String() string {
	return string(c)
}

// Item is the one record every producer writes and every arm reads. Its fields,
// states and legal transitions come from the attention item schema; this type
// implements that schema and redefines nothing in it.
type Item struct {
	// ItemID is the stable unique id. Written by the store, not the producer.
	ItemID ItemID `json:"item_id"`
	// ProducerID is who asked.
	ProducerID ProducerID `json:"producer_id"`
	// ProducerKind is what kind of thing the producer is.
	ProducerKind ProducerKind `json:"producer_kind"`
	// ProvenanceClass is where the claim came from. Declared by the
	// producer, stored, never derived. Empty marks a pre-change item.
	ProvenanceClass ProvenanceClass `json:"provenance_class,omitempty"`
	// LivenessRef is how to tell whether the producer is still alive.
	LivenessRef LivenessRef `json:"liveness_ref"`
	// DedupKey is what two pushes must share to be the same item.
	DedupKey DedupKey `json:"dedup_key"`
	// InterruptClass is the producer's declaration of how much this deserves
	// the operator. Stored, never derived.
	InterruptClass InterruptClass `json:"interrupt_class"`
	// Risk is the producer's declaration of how much care this item deserves.
	// Stored, never derived, exactly as InterruptClass is: the store reads it
	// back unchanged and neither recomputes nor promotes it.
	//
	// Absent means DecisionRisk. What the board renders from it is escalated at
	// render time and never below the declaration, so a producer that
	// under-declares cannot make a destructive card render green. See Risk and
	// RiskOf.
	Risk Risk `json:"risk,omitempty"`
	// Payload is the operator-facing content.
	Payload Payload `json:"payload"`
	// Context is the operator-facing background for the ask. Optional, and the
	// same plain-sentence contract as Payload.
	Context ItemContext `json:"context,omitempty"`
	// AnswerMechanism is how this item is answered.
	AnswerMechanism AnswerMechanism `json:"answer_mechanism"`
	// Target is who must answer this item: `operator`, or a kinded manager
	// subject `goal:<slug>` / `topic:<slug>`. ⚠️ COMPUTED by the controller from
	// ownership and the operator-tier classification — never accepted from a
	// producer (a producer's only lever is PushRequest.OperatorOnly). The board
	// renders target==operator; a manager's gate feed renders target==its subject.
	// Empty reads as operator (the fail-open default). Derived at raise and moved
	// only by escalation. See the schema page.
	Target Target `json:"target,omitempty"`
	// RoutingReason is WHY Target holds what it holds: the branch of the
	// resolver that decided it, one of AvailableRoutingReasons. ⚠️ COMPUTED by
	// the controller and never accepted from a producer, exactly as Target is —
	// it is written by the same resolver call that writes Target, so the reason
	// and the target it explains are always stored together.
	//
	// It exists so a routing question is a field read rather than a replay of
	// the resolver against a source tree that may no longer exist: measured
	// 2026-12-12, 176 of 202 operator-targeted cards could not be explained
	// because the serving store had run an unrecorded `version=dev` build. Absent
	// on every item minted before the field existed; a reader renders that
	// absence as absent and never guesses a value for it.
	RoutingReason RoutingReason `json:"routing_reason,omitempty"`
	// Subject names what this card is ABOUT when that is not the session that
	// raised it — a manager's card about a task row it does not own. Stored as a
	// kind, a vault and a page NAME; the path is resolved at render against the
	// live vault, so a renamed or deleted page renders no link rather than a
	// wrong one. ⚠️ It never feeds Target: a producer says what its card is
	// about, never who answers it. Absent on the ordinary card, which is about
	// its own session. See [[Attention Item Schema]] § Fields.
	Subject *Subject `json:"subject,omitempty"`
	// EscalateAt is when an unanswered item's Target moves one tier up (worker's
	// manager -> topic -> fleet -> operator). ⚠️ COMPUTED by the controller from
	// the target's tier — never producer-set: a deadline a producer could set is
	// the routing lever by another name. Absent for an operator-targeted item,
	// which has nothing above it, so the escalation query tests for absence rather
	// than a far-future sentinel.
	EscalateAt *libtime.DateTime `json:"escalate_at,omitempty"`
	// Options are the choices a `message` item offers the operator.
	// Producer-declared, and rejected on a `permission` or `ack` item: a
	// `permission` item is approve-shaped and its verdict is Decision, so
	// options there would describe a choice the mechanism does not offer.
	Options AnswerOptions `json:"options,omitempty"`
	// AnswerCardinality is whether this item's question takes one pick or many.
	// Producer-declared, never derived, and rejected on a `permission` or `ack`
	// item exactly as Options is. Absent means single, which is what every item
	// pushed before this field existed reads as.
	AnswerCardinality AnswerCardinality `json:"answer_cardinality,omitempty"`
	// Questions are the question units of an item that carries more than one —
	// one per tab the board renders. Absent on a single-question item, which
	// uses Payload, Options and AnswerCardinality as its one unit; when present
	// it supersedes those three as the question units, and Payload becomes the
	// card's title rather than a question.
	Questions Questions `json:"questions,omitempty"`
	// AskTool is the harness tool whose call raised this item, as the producer's
	// own hook record names it (`AskUserQuestion`, `Bash`, …). Empty when the
	// event carried no tool — a `Stop` closer is the case that matters.
	//
	// ⚠️ It exists to make "a menu is open in this session" PROVEN rather than
	// guessed. A closer `👤 You: pick — …` line and a single-question
	// AskUserQuestion both reach the store as `message` + `hook` + `options`, so
	// options alone cannot separate them: the menu arm waited for a menu a closer
	// never shows, gave up after 15 cycles and lost the operator's answer. The
	// Python watcher read `tool_name` off the hook record directly; this field is
	// where the Go path carries the same fact.
	AskTool string `json:"ask_tool,omitempty"`
	// State is where the item is in its lifecycle. Written by the store.
	State State `json:"state"`
	// CreatedAt is when the item entered the stack. Written by the store.
	//
	// ⚠️ It is a re-ask timestamp, not a first sighting: a duplicate-suppressed
	// re-push rewrites it (updateExistingIfLive). It is therefore NOT the board's
	// ordering key — FirstSeenAt is. See [[Attention Item Schema]] § Fields.
	CreatedAt libtime.DateTime `json:"created_at"`
	// FirstSeenAt is when the store FIRST received this item — the board's
	// ordering key. Written once at insert from the same instant as CreatedAt,
	// and FIRST WRITE WINS: a duplicate re-push rewrites CreatedAt (it is a
	// re-ask) but never this field, so a card keeps its place while the operator
	// works the queue.
	//
	// ⚠️ A row written before this field existed is filled on its first re-push
	// from that row's PRIOR CreatedAt, read before the re-push overwrites it — so
	// a legacy card freezes where it already sits instead of jumping once to the
	// bottom. Absent on a row never re-pushed since the field existed; a reader
	// orders it by CreatedAt and renders the absence as absent, never as a zero
	// timestamp. See [[Attention Item Schema]] § Fields.
	FirstSeenAt *libtime.DateTime `json:"first_seen_at,omitempty"`
	// AskedAt is when the gate was actually asked — the pane hook event's own
	// timestamp, forwarded by the watcher. Supplied by the producer, never
	// derived, and never written by the store.
	//
	// It is distinct from CreatedAt, which is when the STORE received the item:
	// the gap between the two is the forwarding lag, and exposing that gap is the
	// only reason the field exists.
	//
	// Absent on every item pushed before the field existed, and on any push whose
	// producer carries no ask timestamp. A reader renders that absence as absent
	// and must never fall back to CreatedAt: a fabricated zero delta hides exactly
	// the lag the field exists to expose. See docs/attention-item-timeline.md.
	AskedAt *libtime.DateTime `json:"asked_at,omitempty"`
	// DisplayedAt is when a board first rendered this card. Stamped from the
	// STORE's own clock inside the compare-and-set that handles the board's
	// "seen" call — never supplied by the caller, and first write wins, exactly as
	// FlaggedAt and EscalatedAt are stamped.
	//
	// One value per item, recorded by the store that OWNS it: writing it would
	// write a field this store does not own. Absent on every item not rendered
	// since the field existed.
	// See docs/attention-item-timeline.md.
	DisplayedAt *libtime.DateTime `json:"displayed_at,omitempty"`

	// AnsweredAt is when an answer arrived. Absent while unanswered.
	AnsweredAt *libtime.DateTime `json:"answered_at,omitempty"`
	// SessionEndedAt is when the asking session was last seen gone while this
	// card held an answer — the start of the wait for the session to come back
	// and take it. Written by the store from the SessionEnd close record's own
	// time (or the reconciler's first sighting when no record exists), cleared
	// when the session is seen alive again, so a second end starts a new wait.
	// ⚠️ Stored on the item, not in process memory: the controller restarts
	// often, and an in-memory clock would start the wait over on every restart.
	SessionEndedAt *libtime.DateTime `json:"session_ended_at,omitempty"`
	// KeptAnswerNoticeAt is when the ONE kept-answer notice was raised for the
	// current session-ended wait. The notice is an ack card: once the operator
	// acknowledges it the open-notice check no longer finds it, so this time is
	// what keeps the wait from raising a fresh notice on every reconciler pass.
	// Cleared together with SessionEndedAt when the session is seen alive again,
	// so a second end may raise a new kept-answer notice.
	KeptAnswerNoticeAt *libtime.DateTime `json:"kept_answer_notice_at,omitempty"`
	// SessionReturnedAt is when the ended session was seen alive again for this
	// held card — the instant the reconciler stopped protecting it from the
	// question-ended close. The protection lasts only HeldAnswerReturnGrace, so
	// the SessionStart drain gets its chance to take the answer and the normal
	// close applies afterwards. A session that never ended has no returned-at.
	SessionReturnedAt *libtime.DateTime `json:"session_returned_at,omitempty"`
	// UndeliveredMembers are the undelivered answers this card reports. Written
	// by the store, and present only on its grouped undelivered-answer notice.
	UndeliveredMembers UndeliveredMembers `json:"undelivered_members,omitempty"`
	// AnswerID is the immutable identity of the item's current answer
	// generation. It is generated in the same write that stamps AnsweredAt and
	// is kept unchanged through every delivery retry and transport; a revised
	// answer (a fresh generation after a reopen or a parked re-answer) gets a
	// new id. Absent on answers recorded before this field existed.
	AnswerID AnswerID `json:"answer_id,omitempty"`
	// AnsweredBy is which arm supplied the answer. Recorded so the
	// one-item-many-arms property is auditable rather than merely asserted.
	//
	// ⚠️ It is a caller declaration, so it cannot tell a human's click from a
	// scripted client posting the same body. AnsweredClient carries what the
	// store itself can say about the client instead.
	AnsweredBy string `json:"answered_by,omitempty"`
	// AnsweredClient is what the store can say about the client that posted the
	// answer — derived from the request, never declared by it. RemoteAddr is the
	// only member a caller cannot spoof; UserAgent is server-read but
	// caller-set — the caller writes its own User-Agent header — so it sits in
	// the weaker class with Automation, which carries the page's own
	// navigator.webdriver reading.
	//
	// It is store-written inside the same compare-and-set that writes AnsweredAt
	// and AnsweredBy, so a rejected transition records nothing: set on the
	// `open` -> `answered` transition and on an arm-caused `open` -> `closed`.
	// Absent on every item answered before this field existed, and its pointer
	// with omitempty is what keeps such an item reading exactly as it did.
	AnsweredClient *AnsweredClient `json:"answered_client,omitempty"`
	// EscalatedBy is which session escalated this item to the operator — a
	// session id, never a pane id and never a boolean. A pane id is recycled
	// across tab moves and WezTerm restarts, so a stale one returns another
	// session's pane rather than failing; a boolean cannot answer "is it me",
	// which the self-stamp rule requires. Absent until a manager escalates.
	//
	// The store rejects a value that is not a well-formed session id rather than
	// normalizing it: a placeholder has no UUID to normalize to, so "repair"
	// could only mean inventing an identity. See the schema's § Escalation.
	EscalatedBy string `json:"escalated_by,omitempty"`
	// EscalatedAt is when the item was escalated to the operator, stamped by the
	// store from its own clock inside the same compare-and-set that writes
	// EscalatedBy — never supplied by the caller, so the two are always present
	// together. Its one reader is the latency measure: the operator rung's
	// time-to-answer is AnsweredAt minus EscalatedAt.
	//
	// This comment previously said the opposite — that there was deliberately no
	// EscalatedAt companion because nothing would read it. That held while the
	// field had no reader; the latency measure is one. See the schema page's
	// silence 13, resolved 2026-09-25.
	EscalatedAt *libtime.DateTime `json:"escalated_at,omitempty"`
	// FlagReason is why the operator flagged this card as misrouted — free text
	// supplied by the operator's flag call and written by the store. A flag is
	// not an answer: the item stays open with AnsweredAt absent and remains
	// answerable afterwards, so the routing defect can be counted instead of
	// disappearing when the card is answered. See docs/attention-item-flagging.md.
	FlagReason string `json:"flag_reason,omitempty"`
	// FlaggedAt is when the item was flagged as misrouted, stamped by the store
	// from its own clock inside the same compare-and-set that writes FlagReason —
	// never supplied by the caller, so the two are always present together.
	// Present exactly when FlagReason is present, and shares its lifetime:
	// unflagging clears both. Distinct from AnsweredAt, which records that a
	// question was answered — a flag records that it should not have been asked.
	FlaggedAt *libtime.DateTime `json:"flagged_at,omitempty"`
	// HiddenAt is when the operator took this card off their board without
	// answering or closing it, stamped by the store from its own clock — never
	// supplied by the caller. It is not an answer, not a close and not a flag:
	// State, AnsweredAt, AnsweredBy and FlagReason are all left exactly as they
	// were, so the item stays open, answerable and closeable. What it changes is
	// one render decision — the board's `hidden` filter withholds the row by
	// default. Distinct from FlaggedAt because a flag asserts "this should never
	// have reached me" and feeds the weekly per-producer misroute count, while a
	// live park card is correctly routed: hiding it is not a misroute claim.
	// See the schema page's § The corner X's park row.
	HiddenAt *libtime.DateTime `json:"hidden_at,omitempty"`
	// Rating is the operator's 👍/👎 judgement of the card — "up", "down", or
	// empty for unrated. It is a measurement and nothing else: it is not an
	// answer, not a transition and not a flag, it may be written in any state
	// (open, answered or closed), and nothing reads it to route, hide, reorder
	// or notify. Kept separate from FlagReason on purpose — a flag is open-only,
	// carries a reason and parks the card; a rating is none of those. See
	// docs/attention-item-rating.md.
	Rating Rating `json:"rating,omitempty"`
	// RatedAt is when Rating was last written, stamped from the store's own
	// clock inside the same compare-and-set — present exactly when Rating is
	// present; clearing the rating clears both.
	RatedAt *libtime.DateTime `json:"rated_at,omitempty"`
	// ResolvedBy is which session resolved this item — a session id, never a
	// pane id and never a boolean, supplied by the caller of the answer path
	// exactly as AnsweredBy is. It is distinct from AnsweredBy, which names the
	// arm that supplied the answer rather than the identity that gave it, and
	// from EscalatedBy, which names the session that carried the item to the
	// operator.
	//
	// It is a declaration, not a proof. The store records the value the caller
	// sent and does not authenticate it or derive it from the request, so two
	// callers claiming one session id are indistinguishable here — the same
	// trust model InterruptClass and ProvenanceClass already carry. Empty means
	// absent, which is what an item resolved before this field existed reads as.
	ResolvedBy string `json:"resolved_by,omitempty"`
	// Decision is what the answer decided — allow or deny. It is distinct from
	// AnsweredBy, which names the arm that supplied the answer: an arm is not a
	// decision, so before this field an item answered allow and one answered
	// deny were indistinguishable on the record.
	//
	// It is a caller's declaration, exactly as AnsweredBy and ResolvedBy are,
	// and it is optional. Empty means no verdict was recorded, which is what a
	// message- or ack-class item reads as and what every item answered before
	// this field existed reads as.
	Decision Decision `json:"decision,omitempty"`
	// RequestID is the permission gate this card is ABOUT — the wrapper's own
	// request id, not the store's item id. They are different identifiers for
	// different things: the item id names the card, the request id names the
	// pending question inside the process that can answer it.
	//
	// ⚠️ It is fixed when the card is CREATED, not when it is answered. An
	// answer that carried it only at settle time could not bind the verdict to
	// the gate it was decided for: the delivery arm would resolve whatever the
	// session had parked by then, which is the mis-delivery this field removes.
	// The answer may restate it; `stampAnswerRoute` is present-only, so a board
	// answer that posts none cannot blank the creation-time value.
	//
	// Empty means absent — a card created before this field existed, or a
	// permission card whose producer could not resolve a pending request. The
	// headless delivery arm refuses an unbound permission card rather than
	// guessing which gate to release.
	RequestID string `json:"request_id,omitempty"`
	// QuestionID is the stable id of the question this card stands for — the
	// same value the session record carries as `question.id`.
	//
	// ⚠️ It is NOT `RequestID`. RequestID names the wrapper's pending request,
	// which the child's permission tool mints from its own clock per call, so it
	// changes on every resume and a card keyed on it cannot survive one. The
	// question id is the harness's `tool_use_id` of the call that raised the
	// prompt — `<session_id>:closer:<turn-key>` for a closer — so the same
	// question keeps one id from open to close. See `docs/session-record.md`
	// § The question id.
	//
	// ⚠️ Fixed when the card is CREATED, first-write-wins. A later re-push may
	// supply it when creation could not resolve the record, but it never
	// replaces a value already stored: re-pointing a card at a different
	// question is the defect the reconciler closes, not a repair.
	//
	// Empty means the producer could not prove which question this card is
	// about — a card created before this field existed, or a hook line that
	// carried no `tool_use_id` and no matching park. The reconciler never
	// closes an empty-id card on a mismatch; absence is not a contradiction.
	QuestionID string `json:"question_id,omitempty"`
	// GateHeld reports that this permission card was created without a matching
	// wrapper park — the prompt is queued behind another permission prompt of
	// the same session — so it is not answerable until its own park registers
	// and binds it on the exact `tool_use_id` both sides carry.
	//
	// ⚠️ A held card is NOT answerable: the board offers no decision and the
	// answer endpoint refuses one. It is bound later by the gate-bind job, or
	// closed with a reason when its park never appears or the prompt ends.
	GateHeld bool `json:"gate_held,omitempty"`
	// WorkerMode is the kind of worker the asking session is, as the wrapper
	// resolved it at spawn: `headless` or `interactive`.
	//
	// ⚠️ It is a push-time declaration, written once and never rewritten — the
	// mode is a property of how the session was started, so a later re-push that
	// disagrees is ignored rather than allowed to relabel the card.
	//
	// Its one consumer is the claimless-answer predicate: an answer that arrives
	// through a channel that names no claim is admitted only for a `headless`
	// worker. An ABSENT value is not a refusal — it is a card created before the
	// field existed (or a producer that does not declare it), and those are
	// admitted and counted as legacy rather than silently dropped.
	WorkerMode WorkerMode `json:"worker_mode,omitempty"`
	// Policy is the rule that decided this answer, named by the arm that applied
	// it — `routine-tool:Read`, or `no-routine-rule` on a gate that arm declined
	// to settle. It is what separates a record produced by a policy from one
	// produced by a constant: an arm that stamped a literal would be
	// indistinguishable from one that decided nothing.
	//
	// A caller's declaration, exactly as Decision is. Empty means no policy was
	// recorded.
	Policy string `json:"policy,omitempty"`
	// Answer is what the operator actually said on a `message` item. Written by
	// the store on the open -> answered transition, exactly as AnsweredAt,
	// AnsweredBy and Decision are.
	//
	// It is a pointer so an absent answer is absent on the wire rather than an
	// empty object: a struct field carrying omitempty still serialises, which
	// would make every unanswered item look like one holding a blank answer.
	Answer *Answer `json:"answer,omitempty"`
	// Answers is what the operator said on each question of a multi-question
	// item — an ordered list of {question, kind, value}, where question is the
	// Tab of the Questions entry it answers.
	//
	// It is distinct from Answer rather than a replacement for it, so a
	// single-question item's wire shape is unchanged from the one already
	// shipped. The two are mutually exclusive: an item carrying both would have
	// two places the operator's content could be and no rule for which wins,
	// which validateAnswers rejects rather than leaving to convention.
	Answers Answers `json:"answers,omitempty"`
	// AnswerDelivery is the fate of the answer at the delivery layer — see
	// AnswerDelivery and [[Attention Item Schema]] § Delivery attempts → The
	// reopen contract. Empty when the item has no answer or predates the field.
	AnswerDelivery AnswerDelivery `json:"answer_delivery,omitempty"`
	// PointerReady is the capability flag the Stop-hook pointer route reads: set
	// on the arms' read (GET /api/1.0/attention) for a held answer the pointer
	// may deliver. Absent on every other item and on an old controller, which
	// keeps the hook inert until this half is live. Derived, never stored.
	PointerReady bool `json:"pointer_ready,omitempty"`
	// FailedAnswer preserves the answer a failed delivery could not carry, so a
	// reopened card keeps the failed answer's value, answerer and time and the id
	// of the attempt that failed. Absent unless the delivery layer reopened the
	// card — see FailedAnswer.
	FailedAnswer *FailedAnswer `json:"failed_answer,omitempty"`
	// ClosedAt is when the item left the queue. Absent while open or answered.
	ClosedAt *libtime.DateTime `json:"closed_at,omitempty"`
	// CloseReason is why the item left the queue without an answer — the path
	// that closed it, never a constant. Absent when the close was caused by an
	// answer, which AnsweredAt and AnsweredBy already record.
	CloseReason CloseReason `json:"close_reason,omitempty"`
	// ExpiresAt is the producer's own deadline. A push that carries none is
	// stored with CreatedAt + DefaultItemExpiry, so every item written by this
	// store carries one; see effectiveExpiresAt for rows written before that.
	ExpiresAt *libtime.DateTime `json:"expires_at,omitempty"`
	// EvidenceClaims are the artifacts a `done`-class answer named as proof: the
	// GitHub pull-request URLs and absolute file paths in its text. Empty when
	// the answer named none, in which case the item can never be verified and
	// reopens at its deadline.
	//
	// ⚠️ ALL of them must be observed before the item closes. The incident this
	// state exists for answered `done — reviewed and flipped both` and named two
	// PRs; recording only the first would close the card as soon as one merged
	// while the other claim was still untouched — the same false `done`, one
	// artifact narrower.
	//
	// ⚠️ They are recorded from the operator's own words and are never inferred:
	// a claim invented by the store would be evidence the store supplied for
	// itself, which is exactly the false satisfaction this state exists to stop.
	EvidenceClaims []string `json:"evidence_claims,omitempty"`
	// EvidenceDeadline is when an unobserved claim stops waiting and the item
	// returns to the board. Set when the item parks in `awaiting_evidence` and
	// cleared when it leaves that state.
	EvidenceDeadline *libtime.DateTime `json:"evidence_deadline,omitempty"`
	// ExpiresAtDefaulted records that ExpiresAt came from the store's 24 h
	// default rather than from the producer. Written by the store on every push
	// and on every dedup re-push, and true exactly when the push carried no
	// ExpiresAt.
	//
	// ⚠️ It exists so the renewal pass can tell a defaulted deadline from a
	// producer's own TTL, and only the former is renewed. Comparing ExpiresAt
	// against CreatedAt + DefaultItemExpiry cannot carry that: a renewal moves
	// the value, and a producer may legitimately set exactly that instant.
	// Absent means false, which is what a producer-declared deadline reads as.
	//
	// ⚠️ Absent is also what every row written before this field reads as, and
	// those carry no ExpiresAt either — so the renewal pass treats a MISSING
	// deadline as defaulted too (see defaultedDeadline), and a legacy row with a
	// live producer is renewed rather than dying at created_at + 24 h.
	ExpiresAtDefaulted bool `json:"expires_at_defaulted,omitempty"`
}

// Validate returns an error when the item violates the schema's field rules.
func (i Item) Validate(ctx context.Context) error {
	return validation.All{
		validation.Name("ItemID", validation.NotEmptyString(i.ItemID)),
		validation.Name("ProducerID", validation.NotEmptyString(i.ProducerID)),
		validation.Name("ProducerKind", i.ProducerKind),
		validation.Name("ProvenanceClass", i.ProvenanceClass),
		validation.Name("LivenessRef", i.LivenessRef),
		validation.Name("DedupKey", validation.NotEmptyString(i.DedupKey)),
		validation.Name("InterruptClass", validation.NotEmptyString(i.InterruptClass)),
		validation.Name("Risk", i.Risk),
		validation.Name("Payload", validation.NotEmptyString(i.Payload)),
		validation.Name("Options", validation.HasValidationFunc(i.validateOptions)),
		validation.Name(
			"AnswerCardinality",
			validation.HasValidationFunc(i.validateAnswerCardinality),
		),
		validation.Name("Questions", validation.HasValidationFunc(i.validateQuestions)),
		validation.Name("AnswerMechanism", i.AnswerMechanism),
		validation.Name("Target", i.Target),
		validation.Name("RoutingReason", i.RoutingReason),
		validation.Name("Decision", i.Decision),
		validation.Name("Answer", validation.HasValidationFunc(i.validateAnswer)),
		validation.Name("Answers", validation.HasValidationFunc(i.validateAnswers)),
		validation.Name("State", i.State),
		validation.Name("CreatedAt", i.CreatedAt),
		validation.Name("ExpiresAt", validation.HasValidationFunc(i.validateExpiresAt)),
		validation.Name("CloseReason", i.CloseReason),
		validation.Name("AnswerDelivery", i.AnswerDelivery),
	}.Validate(ctx)
}

// validateExpiresAt applies the shared deadline rule to a stored item.
func (i Item) validateExpiresAt(ctx context.Context) error {
	return validateExpiresAt(ctx, i.ExpiresAt)
}

// validateExpiresAt refuses the zero instant. The field is optional, so absent
// is legal; what is refused is a deadline that is not one — the value a producer
// reaches by sending `0001-01-01T00:00:00Z`, or by serialising an
// uninitialised one.
//
// ⚠️ It matters only because the read path now enforces the field. Before that,
// a zero `expires_at` was inert and harmless; now it means "expire on the very
// next read", so a producer meaning "no deadline" would instead get one that
// fires immediately — and the symptom would look like a store that swallowed
// the card, which is the failure mode this whole area exists to remove.
//
// ⚠️ It is a package function rather than a method on either type because BOTH
// write paths must refuse it, and shipping it on `Item` alone left the guard
// half-armed. `Item.Validate` runs only from `newItem`, the fresh-item path; a
// re-push against an existing open dedup key goes through
// `updateExistingIfLive`, which never validates. So a producer re-pushing a zero
// instant onto a key it already holds stored it unchecked — the exact symptom
// this rule exists to prevent. `PushRequest.Validate` is the gate the HTTP push
// path calls, so both types delegate here and neither can drift.
func validateExpiresAt(ctx context.Context, expiresAt *libtime.DateTime) error {
	if expiresAt == nil {
		return nil
	}
	if expiresAt.Time().IsZero() {
		return errors.Wrapf(
			ctx,
			validation.Error,
			"expires_at must be a real instant or absent, got the zero time",
		)
	}
	return nil
}

// validateOptions enforces the schema's message-only rule for `options`. The
// field is absent on `permission` and `ack` alike, because neither class offers
// the operator a choice to make.
//
// An empty list is legal: `options` is optional, and absent is what every
// `permission`- and `ack`-class item carries.
func (i Item) validateOptions(ctx context.Context) error {
	if len(i.Options) == 0 {
		return nil
	}
	if i.AnswerMechanism != MessageAnswerMechanism {
		return errors.Wrapf(
			ctx,
			validation.Error,
			"options are only allowed on a message item, got answerMechanism '%s'",
			i.AnswerMechanism,
		)
	}
	return i.Options.ValidateForCardinality(ctx, i.AnswerCardinality)
}

// validateAnswerCardinality enforces the schema's message-only rule for
// `answer_cardinality`, for the same reason validateOptions enforces it for
// `options`: neither a `permission` nor an `ack` item offers the operator a
// choice whose shape could be declared.
func (i Item) validateAnswerCardinality(ctx context.Context) error {
	if i.AnswerCardinality == "" {
		return nil
	}
	if i.AnswerMechanism != MessageAnswerMechanism {
		return errors.Wrapf(
			ctx,
			validation.Error,
			"answerCardinality is only allowed on a message item, got answerMechanism '%s'",
			i.AnswerMechanism,
		)
	}
	return i.AnswerCardinality.Validate(ctx)
}

// validateQuestions enforces the message-only rule for `questions` and
// validates the units when present.
func (i Item) validateQuestions(ctx context.Context) error {
	if len(i.Questions) == 0 {
		return nil
	}
	if i.AnswerMechanism != MessageAnswerMechanism {
		return errors.Wrapf(
			ctx,
			validation.Error,
			"questions are only allowed on a message item, got answerMechanism '%s'",
			i.AnswerMechanism,
		)
	}
	return i.Questions.Validate(ctx)
}

// validateAnswers validates the per-question answers when present, and rejects
// an item carrying both Answer and Answers.
//
// The mutual exclusion is the schema's: the two fields are two places the
// operator's content could be, and an item holding both would leave a reader no
// rule for which is authoritative. An absent value stays legal, so an item
// answered before this field existed reads as it did.
func (i Item) validateAnswers(ctx context.Context) error {
	if len(i.Answers) == 0 {
		return nil
	}
	if i.Answer != nil {
		return errors.Wrap(
			ctx,
			validation.Error,
			"answer and answers are mutually exclusive, got both",
		)
	}
	if err := i.Answers.Validate(ctx); err != nil {
		return err
	}
	return i.validateAnswersMatchQuestions(ctx)
}

// validateAnswersMatchQuestions returns an error when an answer names a tab no
// question on this item carries, or carries its content in the field its
// question's declared cardinality does not name.
//
// The membership rule is what makes an answer routable: an answer to a question
// the item does not ask would leave the producer reading back a value for a tab
// that is not on the card, with nothing saying which question it was meant for.
//
// The carrier rule is what keeps a multi-pick answer reversible. The schema
// fixes `value` for a `single` question and `values` for a `multiple` one, and
// an entry using the other field would be indistinguishable on read-back from
// the shape it is not — a two-pick answer and a one-pick answer whose label
// happens to contain ", " would be the same string.
//
// This is the only place the pairing can be checked, because it is the only
// place both sides are in hand: QuestionAnswer does not hold its question's
// cardinality.
func (i Item) validateAnswersMatchQuestions(ctx context.Context) error {
	cardinalityOf := make(map[string]AnswerCardinality, len(i.Questions))
	for _, question := range i.Questions {
		cardinalityOf[question.Tab] = question.Cardinality
	}
	for _, answer := range i.Answers {
		cardinality, ok := cardinalityOf[answer.Question]
		if !ok {
			return errors.Wrapf(
				ctx,
				validation.Error,
				"answer names question '%s', which no question on this item carries",
				answer.Question,
			)
		}
		if err := validateAnswerCarrier(ctx, answer.Answer, answer.Question, cardinality); err != nil {
			return err
		}
	}
	return nil
}

// validateAnswerCarrier returns an error when an answer carries its content in
// the field the question's cardinality does not name.
//
// A `skip` carries neither field, and a `text` answer carries `value` whatever
// the cardinality: the operator's own words are one string either way, and
// there is no set of labels to list.
func validateAnswerCarrier(
	ctx context.Context,
	answer Answer,
	question string,
	cardinality AnswerCardinality,
) error {
	if answer.Kind != OptionAnswerKind {
		return nil
	}
	if cardinality == MultipleAnswerCardinality {
		if len(answer.Values) == 0 {
			return errors.Wrapf(
				ctx,
				validation.Error,
				"%s takes several picks, so its answer carries values, not value",
				questionLabel(question),
			)
		}
		return nil
	}
	if answer.Value == "" {
		return errors.Wrapf(
			ctx,
			validation.Error,
			"%s takes one pick, so its answer carries value, not values",
			questionLabel(question),
		)
	}
	return nil
}

// questionLabel names the question a carrier error is about, so one rule reads
// correctly on both paths it serves: the per-tab path, which names a tab, and
// the single-question path, which has no tab to name.
func questionLabel(tab string) string {
	if tab == "" {
		return "the item's question"
	}
	return "question '" + tab + "'"
}

// validateAnswer validates the answer content when one was recorded, and treats
// an absent answer as legal.
//
// The schema declines to reject an omitted answer, so a nil Answer reads as a
// pre-change item or as a `permission`- or `ack`-class item rather than as an
// error.
func (i Item) validateAnswer(ctx context.Context) error {
	if i.Answer == nil {
		return nil
	}
	// An item carrying questions is answered through `answers`, one entry per
	// tab. Accepting the single field here would store an answer with no tab
	// attached, so the producer reading `answers` back would find nothing for any
	// question and the routing `questions` exist to provide would be gone. The
	// mutual exclusion is therefore enforced in both directions, not only when
	// both fields are present.
	if len(i.Questions) > 0 {
		return errors.Wrap(
			ctx,
			validation.Error,
			"an item carrying questions is answered through answers, not answer",
		)
	}
	if err := i.Answer.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate answer failed")
	}
	// The single-question carrier is the item's own AnswerCardinality, so the
	// same pairing the per-tab path enforces applies here. Without it a
	// single-question item declared `multiple` could record one label in `value`
	// and silently drop the rest, and a `single` item could record a set where a
	// value was asked for.
	if err := validateAnswerCarrier(ctx, *i.Answer, "", i.AnswerCardinality); err != nil {
		return errors.Wrap(ctx, err, "validate answer failed")
	}
	return nil
}
