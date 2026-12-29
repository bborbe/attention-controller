// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"io"
	"regexp"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

//counterfeiter:generate -o ../mocks/attention-store.go --fake-name AttentionStore . AttentionStore

// AttentionStore is the durable home for attention items. It implements the
// attention item schema's lifecycle and redefines nothing in it.
//
// It never ranks: InterruptClass is stored and read back unchanged, and
// CreatedAt is a timestamp rather than an ordering.
type AttentionStore interface {
	// Push stores a producer's claim that a human is needed and returns the
	// stored item. A push whose DedupKey matches an item already open for the
	// same live ProducerID updates that item rather than adding a row; a push
	// from a producer whose liveness has already failed creates a new row
	// rather than reviving the dead one.
	Push(ctx context.Context, request PushRequest) (*Item, error)

	// Get returns a single item by id.
	Get(ctx context.Context, itemID ItemID) (*Item, error)

	// Read returns the items an arm should render: the open items whose
	// `expires_at` has not passed, whatever their liveness subject reads.
	// Expired open items are removed from the store as a side effect of the
	// read, so the window between expiry and removal is one read at most.
	Read(ctx context.Context) (Items, error)

	// ReadBoard returns the items the board renders: the open items Read
	// returns, plus the `answered` items the board shows as dimmed records
	// carrying the answer the store recorded. A `closed` item is absent from
	// both.
	//
	// It is a second method rather than a parameter on Read because the two
	// readers differ by intent: Read feeds the JSON read API, whose consumers
	// act on what they are given, while the board is the surface where the
	// operator checks what stands recorded in their name. It prunes exactly as
	// Read does — an `answered` item is never removed, because the schema says
	// its history is never rewritten.
	ReadBoard(ctx context.Context) (Items, error)

	// History returns items newest-first, up to limit of them, skipping the
	// first offset. It is the store's full history for counting what resolved
	// and what escalated rather than for rendering.
	//
	// It is deliberately not Read: Read answers "what should an arm show now"
	// and prunes expired items as a side effect, which makes it blind to anything
	// that has left the queue — and a pruning read cannot report a history,
	// because the act of reading would delete part of what it reports. History
	// never prunes, never filters on liveness and never filters on state.
	//
	// ⚠️ limit <= 0 means unbounded, which is the compatibility path for a caller
	// that needs the whole store rather than a page. offset < 0 is treated as 0.
	// Both bounds exist because the unbounded form is what this endpoint used to
	// do unconditionally, and it decoded all ~22,000 rows on every request.
	//
	// filters, when given, narrow the page (see HistoryFilter); they are applied
	// before limit and offset, so a page holds up to limit MATCHING items. No
	// filter — or a zero one — narrows nothing, which is every existing caller.
	//
	// ⚠️ The slice is a fresh decode of the cached body on every call, so a
	// caller may modify it. That is a change from the shared backing array this
	// method used to hand out, and it is the price of the cache holding the
	// encoded page: the endpoint takes HistoryJSON and pays no decode at all.
	History(ctx context.Context, limit int, offset int, filters ...HistoryFilter) (Items, error)

	// HistoryEach walks the population History(0, 0) returns and hands each item
	// to visit as it is decoded, without collecting them.
	//
	// ⚠️ It is the folding form of the unbounded History read. A caller that
	// aggregates the population (a metrics collector, a count) does not need the
	// decoded items to coexist, and over the ~40,000 rows this store carries the
	// slice History returns is what a scrape cannot afford to hold. The walk,
	// the exclusions and the order are History's, so a fold here sees the same
	// population.
	HistoryEach(ctx context.Context, visit func(Item) error) error

	// HistoryJSON returns the same page as History, encoded, and is the form the
	// history endpoint serves.
	//
	// ⚠️ It exists so the page cache can hold the ENCODED body rather than the
	// decoded Items: the decoded form of one 10,000-row page measured 156 MB of
	// live heap against a 112 MiB GOMEMLIMIT, which is the GC death spiral of
	// 2026-11-16. A caller that only forwards the page takes this form and pays
	// no decode; one that needs the structs calls History, which decodes this
	// body.
	//
	// ⚠️ The returned slice is the cached body, not a copy: a caller must treat it
	// as read-only, because another reader holds the same backing array.
	//
	// The bounds, filters and narrowing are History's exactly — this is that
	// read, encoded — and the body carries no trailing newline: the endpoint
	// serves it through `json.RawMessage`, whose encoder supplies one.
	HistoryJSON(
		ctx context.Context,
		limit int,
		offset int,
		filters ...HistoryFilter,
	) ([]byte, error)

	// AnsweredByProducersJSON returns every answered item of the requested
	// producers as one JSON array, newest-first within each producer (producers
	// in sorted order), in the same row shape HistoryJSON serves.
	//
	// ⚠️ It walks the producer-keyed answered index — one reverse cursor per
	// producer over its own prefix — never the whole history index, so a
	// producer-filtered answered read costs that producer's rows rather than
	// every row in the store. The wake job's answered view is its caller.
	AnsweredByProducersJSON(
		ctx context.Context,
		producers []ProducerID,
	) ([]byte, error)

	// HistoryCreatedSince returns every item whose CreatedAt is at or after
	// since, in ANY state, newest-first.
	//
	// ⚠️ It is a TIME bound, for callers whose question is time-shaped. The
	// history index is keyed by creation time, so the walk stops at the first
	// older key WITHOUT decoding it: the cost is one window's items, never the
	// store's lifetime. A page-size bound is the wrong shape for the same
	// question (it miscounts whenever a window holds more items than the page),
	// and an unbounded read is correct but decodes every row ever written.
	//
	// ⚠️ Unlike History it applies no expiry narrowing and is NOT cached: since
	// moves on every call, so a cache entry could never be hit again and would
	// only hold the result on the heap.
	HistoryCreatedSince(ctx context.Context, since libtime.DateTime) (Items, error)

	// SweepAnswered closes every answered item whose AnsweredAt is older than
	// maxAge, and every open item that repeats an ask already answered,
	// returning how many it closed in total.
	//
	// ⚠️ The second clause is not an age rule: an open row repeating an
	// already-answered ask is due the moment its twin is answered, because the
	// operator has already disposed of that question. Waiting for maxAge would
	// leave its producer parked for the twin's whole remaining lifetime, which is
	// the stranding this clause removes. It matches on producer, dedup key AND
	// payload, so a row reusing a key for a DIFFERENT question is left open.
	//
	// ⚠️ The bound exists because the live index admits `answered` items —
	// liveIndexWorthy is `State != ClosedState` — so an answered item that is
	// never closed is decoded on every read for the life of the store. Measured
	// 2026-10-03: 2,547 answered against 16 open, so every read decoded ~2,563
	// items and ~3.4 MB to return 16, and the JSON read API is polled by every
	// supervisor, twice, every 2 s.
	//
	// ⚠️ The max age is a correctness constraint, not a tuning knob. Managers read
	// a card's answer with `attention-ask.py poll` only at the START of each tick
	// (15 min default), and both message-delivery and attention-poll skip any item
	// not in state `answered` — so an item closed before a consumer looks has lost
	// its verdict. One hour is 4x the tick.
	//
	// It is a separate call rather than a step inside Read because the read path
	// stays read-only: a read that writes is the writer-lock-across-a-scan shape
	// v0.23.2 removed.
	SweepAnswered(ctx context.Context, maxAge libtime.Duration) (int, error)

	// RenewLive pushes the defaulted `expires_at` of every open item whose
	// liveness subject is still live forward to now + DefaultItemExpiry, and
	// returns how many it moved.
	//
	// ⚠️ Liveness may extend a deadline and never removes an item: `expires_at`
	// is the one clock that clears one. It is what keeps a reaped-then-resumed
	// session's question — and the answer that landed on it — alive past the
	// first push's 24 h.
	//
	// ⚠️ A producer-set deadline is never renewed. Only an item whose deadline
	// came from the store's 24 h default is renewable, so a producer that named
	// its own TTL keeps it. A row carrying NO deadline — one written before the
	// default existed — counts as defaulted and is renewed like any other, and
	// the first renewal records `expires_at_defaulted` so it stays renewable.
	// See pkg/attention-item-expiry.go § defaultedDeadline.
	//
	// It is a separate call rather than a step inside Read because the read path
	// stays read-only: a read that writes is the writer-lock-across-a-scan shape
	// v0.23.2 removed, and the per-read liveness snapshot was removed for the
	// same class of cost.
	RenewLive(ctx context.Context) (int, error)

	// Answer applies open -> answered as an atomic compare-and-set. Exactly one
	// of two concurrent answers transitions the item; the loser receives
	// ErrAlreadyAnswered and must read back and report rather than retry.
	//
	// answeredBy names the *arm* that supplied the answer and resolvedBy names
	// the *session* that resolved it. They are separate fields because they
	// answer separate questions: the arm is the same value whether a manager or
	// the operator used it, so the arm alone cannot say who settled the item.
	// resolvedBy may be empty — the schema does not reject an omitted value, and
	// an item answered before the field existed reads back without one.
	//
	// decision is what the answer decided, and it is separate from answeredBy
	// for the same reason: an arm supplies an allow and a deny alike, so the arm
	// cannot say what was decided. It may be empty — the schema adds no
	// write-time rejection, and an empty value stores an item with no verdict
	// recorded, which is what a message- or ack-class item reads as.
	//
	// answer is what the operator actually said, and it is separate from both
	// for the same reason again: decision carries a `permission` item's verdict
	// and answer carries a `message` item's content, and a chosen label is not a
	// verdict. It may be nil — the schema adds no write-time rejection for an
	// omitted answer either, so a nil value stores an item with no answer
	// content recorded.
	//
	// answers is the same content for an item carrying `questions`: one entry
	// per tab. It may be empty, and it is mutually exclusive with answer — an
	// item holding both would have two places the operator's content could be
	// and no rule for which wins, so a call carrying both is rejected rather
	// than resolved by convention.
	//
	// answeredClient is what the store can say about the client that posted the
	// answer, composed by the caller from the HTTP request and the page's own
	// automation hint. It is separate from answeredBy for the reason the field
	// exists: answeredBy is a caller declaration, so a human's click and a
	// scripted client posting the same body write the identical value there.
	// Unlike every other argument above it is not a declaration the caller is
	// trusted for — the two server-derived members come from the request itself.
	// It may be nil, and a nil value stores an item with no client recorded,
	// which is what every item answered before this field existed reads as.
	Answer(
		ctx context.Context,
		itemID ItemID,
		answeredBy string,
		resolvedBy string,
		decision Decision,
		answer *Answer,
		answers Answers,
		answeredClient *AnsweredClient,
		// route carries where the answer came from and which rule produced it.
		// It is one value rather than further positional parameters so that the
		// next field costs no caller and no test — see AnswerRoute — and it is
		// variadic so that the callers which have no route to report stay
		// byte-identical. Every caller that does report one passes exactly one.
		route ...AnswerRoute,
	) (*Item, error)

	// SettleAnswer takes the hold's second half: it moves an ANSWERED-but-held
	// item from open to answered once an arm has observed delivery, so the card
	// leaves the open set only after a `delivered` attempt is on record.
	//
	// ⚠️ Idempotent on an item already answered — the legacy shape and a
	// re-settle both return it unchanged. A `delivered` attempt is the caller's
	// evidence; this method does not re-check the attempt trail.
	SettleAnswer(ctx context.Context, itemID ItemID) (*Item, error)

	// ClaimAnswer grants sessionID a lease on the item's current answer
	// generation identified by answerID and returns the claim token together
	// with the answer content it covers, both read in ONE transaction — so a
	// lease can never name one answer generation while its content describes
	// another. Concurrent claims yield exactly one lease; a repeated claim by
	// the same session for the same generation returns the live lease. A claim
	// whose answer id is not the item's current generation is refused
	// (ErrAnswerSuperseded), as is one from a session other than the answer's
	// target (ErrAnswerClaimSession).
	ClaimAnswer(
		ctx context.Context,
		itemID ItemID,
		answerID AnswerID,
		sessionID string,
	) (*AnswerClaimGrant, error)

	// ConsumeAnswer records the durable consumption receipt for the claimed
	// answer and settles the card — the item's open→answered transition and the
	// pending-delivery entry's delivered state — in ONE transaction, so
	// consumption and settlement can never diverge. Repeating a successful
	// consume returns the previous receipt; a stale token, an expired lease, a
	// missing claim or a superseded answer id is refused.
	ConsumeAnswer(
		ctx context.Context,
		itemID ItemID,
		answerID AnswerID,
		claimToken string,
	) (*AnswerConsumption, error)

	// AnswerConsumptionFor returns the item's consumption receipt, or nil when
	// the item has none. It is a read-only lookup.
	AnswerConsumptionFor(ctx context.Context, itemID ItemID) (*AnswerConsumption, error)

	// ReopenAfterFailedDelivery returns a card to the answerable set when its
	// delivery ended undelivered while the question was still open.
	//
	// It moves `answered` -> `open`, and a held card (`open` + `answered_at`)
	// back to `open` with its answer cleared. It keeps the failed answer's
	// value, answerer and time and the id of the attempt that failed in
	// FailedAnswer, sets AnswerDelivery to `failed_returned`, clears
	// `answered_at` so the card is answerable again, and clears the attempt
	// count and any delivery park so a second answer starts fresh.
	//
	// ⚠️ expectedAnsweredAt is a COMPARE-AND-SET, not advice. The caller passes
	// the answered_at it observed; if the stored item's answered_at differs (a
	// second answer arrived since that observation) the call is a no-op, so a
	// stale delivery cycle can never clear a fresher answer. Pass the item's
	// AnsweredAt as read; nil means "any" and is for tests only.
	//
	// ⚠️ It is a no-op on an item that carries no answer (nothing to reopen) and
	// on an item that is not `answered` or held. It never touches a `closed`
	// item — a close is terminal. attemptID and reason are recorded, never
	// invented: an unknown attempt id stays empty.
	//
	// See [[Attention Item Schema]] § Delivery attempts → The reopen contract.
	ReopenAfterFailedDelivery(
		ctx context.Context,
		itemID ItemID,
		attemptID string,
		reason string,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)

	// MarkSentUnrecorded records that an answer was typed (and may have been
	// submitted) but no delivery outcome was recorded, so the answer may have
	// arrived. It sets AnswerDelivery to `sent_unrecorded` and leaves the card's
	// answerable state untouched: it does NOT reopen, does NOT settle, and does
	// NOT clear answered_at — an ambiguous delivery is not a failure.
	//
	// ⚠️ expectedAnsweredAt is a COMPARE-AND-SET, exactly like
	// ReopenAfterFailedDelivery: the caller passes the answered_at it observed,
	// and a stale cycle that saw an older answer is a no-op. It never downgrades
	// a card already `delivered`, and it is idempotent.
	//
	// Nothing may resend a card marked `sent_unrecorded` before reconciliation;
	// that is the caller's rule, not this method's. See [[Attention Item Schema]]
	// § Delivery attempts → The reopen contract.
	MarkSentUnrecorded(
		ctx context.Context,
		itemID ItemID,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)

	// RecordSubmitIntent writes the line+offset a delivery typed, BEFORE the
	// Enter, so a restart reads it instead of losing the in-process pending marker
	// to a crash. offsetSessionID is the session whose transcript file the byte
	// mark was read from. See SubmitIntentStore.
	RecordSubmitIntent(
		ctx context.Context,
		itemID ItemID,
		line string,
		offset int64,
		hasOffset bool,
		offsetSessionID string,
	) error

	// RecordSubmitIntentEnter marks the submit-intent as having sent an Enter
	// for its line, keeping "typed" and "Enter sent" apart. offsetSessionID is
	// the session whose transcript file the byte mark was read from.
	RecordSubmitIntentEnter(
		ctx context.Context,
		itemID ItemID,
		line string,
		offset int64,
		hasOffset bool,
		offsetSessionID string,
	) error

	// SubmitIntent reads the recorded submit-intent, or nil when none is recorded.
	SubmitIntent(ctx context.Context, itemID ItemID) (*SubmitIntent, error)

	// ClearSubmitIntent removes the submit-intent once the delivery is confirmed.
	ClearSubmitIntent(ctx context.Context, itemID ItemID) error

	// RecordTypedLine writes the last line the carrier typed into a pane, so a
	// restart recognises a stranded draft as its own. See PaneTypedLineStore.
	RecordTypedLine(ctx context.Context, pane int, line PaneTypedLine) error

	// TypedLines returns every recorded pane line, keyed by pane.
	TypedLines(ctx context.Context) (map[int]PaneTypedLine, error)

	// ClearTypedLine removes a pane's record once that line is proven submitted.
	ClearTypedLine(ctx context.Context, pane int) error

	// Escalate records which session is carrying this item to the operator, as
	// an atomic compare-and-set. Exactly one of two concurrent escalations
	// stamps the item; the loser receives ErrAlreadyEscalated and must read
	// back EscalatedBy and report who holds it rather than stamping over it.
	//
	// Escalation is NOT a transition. The item stays in whatever state it was
	// in and no row of the schema's transitions table is involved — escalating
	// changes who is being asked, not where the item is in its lifecycle. An
	// implementation that models it as a state redefines the schema.
	//
	// Escalating an item that is not open is rejected with ErrItemNotOpen: the
	// item has left the queue, so nothing would render the stamp.
	//
	// Re-escalating by the session that already stamped the item succeeds and
	// returns the item unchanged. A manager re-running its own sweep must never
	// be blocked by its own stamp — the comparison is against the caller's
	// identity, not merely against the field's presence.
	Escalate(ctx context.Context, itemID ItemID, escalatedBy string) (*Item, error)

	// AdvanceTarget moves one open item's target up a tier when its
	// `escalate_at` has passed, and rewrites the deadline for the new tier. It
	// reports whether it moved anything.
	//
	// ⚠️ It is CONDITIONAL on `from`: the escalation job reads a page and then
	// writes each expired item, so an item answered or already moved in between
	// must not be clobbered. A mismatch returns false and nil — not an error.
	//
	// It is NOT Escalate: that records who asked for an escalation and leaves
	// the target alone. This changes who is being asked, which is what keeps a
	// card off a dead manager's queue instead of stranded on it.
	AdvanceTarget(
		ctx context.Context,
		itemID ItemID,
		from Target,
		to Target,
		escalateAt *libtime.DateTime,
	) (bool, error)

	// Flag records that the operator believes this item should never have
	// reached them, as a field write on an open item. It is NOT a transition and
	// NOT an answer: State and every answer field are left untouched, so a
	// flagged permission gate is still answerable and the flag releases nothing.
	//
	// The reason is required. An empty, absent or whitespace-only reason is
	// rejected with ErrFlagReasonRequired before any write is attempted.
	//
	// FlaggedAt is stamped from the store's own clock inside the same
	// compare-and-set that writes FlagReason, so the pair is always present
	// together or absent together. Two flags racing on one item leave the later
	// reason in place: both writes are valid flags.
	//
	// Flagging an item that is not open is rejected with ErrItemNotOpen — the
	// item has left the queue, and the misroute signal for an already-answered
	// card is deliberately out of scope.
	Flag(ctx context.Context, itemID ItemID, reason string) (*Item, error)

	// Unflag clears FlagReason and FlaggedAt and returns the item. It is
	// idempotent: unflagging an item that carries no flag succeeds and changes
	// nothing, because the caller's intent already holds. An unknown id is
	// ErrItemNotFound.
	Unflag(ctx context.Context, itemID ItemID) (*Item, error)

	// Hide records that the operator took this card off their board, as a field
	// write on an open item: HiddenAt is stamped from the store's own clock and
	// nothing else changes — not the state, not the answer fields, not the flag
	// pair. It is NOT a close (the item stays open and keeps suppressing the
	// park re-post) and NOT a flag (a flag feeds the misroute count, and a
	// correctly-routed park card is not a misroute). Hiding an item that is not
	// open is rejected with ErrItemNotOpen. A re-hide is valid; the later stamp
	// wins.
	Hide(ctx context.Context, itemID ItemID) (*Item, error)

	// Unhide clears HiddenAt and returns the item. Like Unflag it is not
	// state-gated and not presence-gated: clearing a stamp on an answered item
	// must stay possible, and unhiding an item that carries none succeeds and
	// changes nothing. An unknown id is ErrItemNotFound.
	Unhide(ctx context.Context, itemID ItemID) (*Item, error)

	// Rate records the operator's 👍/👎 judgement of an item ("up" / "down"),
	// or clears it ("" — NoRating). It is a measurement only: NOT a transition,
	// NOT an answer, NOT a flag. State, the answer fields, the delivery trail
	// and the flag pair are untouched, and it is accepted in every state —
	// open, answered and closed alike. Any other value is ErrRatingInvalid and
	// writes nothing. RatedAt is stamped from the store's clock with Rating and
	// cleared with it. An unknown id is ErrItemNotFound.
	Rate(ctx context.Context, itemID ItemID, rating Rating) (*Item, error)

	// MarkSeen records that a board rendered this item, stamping DisplayedAt from
	// the store's own clock. It is a field write, not a transition and not an
	// answer: State and every answer field are untouched, and it is accepted in
	// every state, because an answered card is a card the board paints too.
	//
	// ⚠️ First write wins, and that is the whole idempotence contract: a second
	// call leaves the stored value byte-identical and still succeeds, so the
	// board may call it once per paint without coordinating. There is no
	// ErrAlreadySeen — a repeat is a valid call, not a lost race.
	//
	// The caller supplies no time. A caller can therefore cause a first stamp on
	// an item that had none, and nothing else; because the first write wins, that
	// stamp is permanent — which is why the trigger is the board's own paint and
	// never the server render.
	//
	// It is a LOCAL write: a card this store does not hold answers
	// ErrItemNotFound and writes nothing.
	MarkSeen(ctx context.Context, itemID ItemID) (*Item, error)

	// Close applies open -> closed or answered -> closed. Closing an item that
	// is already closed is rejected with ErrIllegalTransition.
	//
	// answeredBy names the arm that caused the close, and it is recorded **only
	// on the open -> closed row** — the acknowledgement of an `ack` item, which
	// the schema routes to `answered_by` with `answered_at` left unset because
	// nothing is routed back. It may be empty: the row's other causers (the
	// producer withdrawing its own item, the store on a producer-exit sweep) are
	// not arms, and an empty value stores a close with no arm recorded, which is
	// what every item closed before this parameter existed reads as.
	//
	// On the answered -> closed row the value is deliberately NOT written: that
	// row is the store's own step after an answer, and overwriting answeredBy
	// there would replace the arm that *answered* with the one that closed.
	//
	// answeredClient is what the store can say about the client that caused the
	// close, composed by the caller from the HTTP request and the page's own
	// automation hint. It rides the same rule as answeredBy rather than a rule of
	// its own: it is written on the arm-caused `open` -> `closed` row and left
	// alone on `answered` -> `closed`, where it already names the client that
	// answered. A close no arm caused — a producer withdrawing its own item —
	// records none, because the schema sets the field on an arm-caused row only.
	// It may be nil, exactly as answeredBy may be empty.
	Close(
		ctx context.Context,
		itemID ItemID,
		answeredBy string,
		answeredClient *AnsweredClient,
	) (*Item, error)

	// CloseIfOpen is the idempotent sibling of Close, for a caller whose intent
	// is "this card must not be open" rather than "perform this transition". It
	// closes an item that is open, answered or awaiting evidence and reports
	// true; an item already closed is a no-op that reports false with no error.
	//
	// ⚠️ It exists because Close's ErrIllegalTransition on `closed -> closed` is
	// a correct contract for an ARM and a wrong one for a WITHDRAWAL. The wake
	// job reads the open set once per pass and closes park cards from that
	// snapshot (manager-wake-job.go newPass → retractPark), so another closer —
	// the board arm, the answered sweep, an expiry — can retire the card in the
	// gap. The retract then asked to close a card that was already closed, which
	// is the intent met, not a failure: measured 2026-12-07 on `park:d8c941d1`,
	// the board closed the card 38 s before the retract ran, and the pass logged
	// `transition closed -> closed` for a retract that had already succeeded.
	//
	// ⚠️ It deliberately does NOT widen Close. Close keeps its contract and the
	// board's 409 on an already-closed card, because an arm closing a card it
	// believes is live has lost a race it must report. Only the wake job's
	// retract leg calls this.
	CloseIfOpen(ctx context.Context, itemID ItemID) (bool, error)

	// CloseWithReason closes an item that is no longer its session's open
	// question, recording WHY in `close_reason` — the field the schema reserves
	// for "why the item left the queue without an answer".
	//
	// ⚠️ It is idempotent, like CloseIfOpen and unlike Close: the caller is a
	// reconciler that reads the board once per pass, so another closer can retire
	// the card in the gap, and "this card must not be open" is satisfied rather
	// than raced. It names no arm — a producer-side reconcile is not an answer
	// path, and a permission card must not be closed by a non-operator arm (see
	// stampCloseArm).
	//
	// reason must be a legal CloseReason; an empty one is rejected rather than
	// stored, because this method exists only to record one.
	CloseWithReason(ctx context.Context, itemID ItemID, reason CloseReason) (*Item, error)

	// BindGate stamps the wrapper's pending-request id on a HELD permission card
	// once its own park registers, clearing GateHeld so the card becomes
	// answerable.
	//
	// ⚠️ It is first-write-wins and only touches an open, unanswered, held
	// permission card: a card that already carries a request id, has been
	// answered, or is closed is a no-op and returns (nil, nil), so a caller can
	// tell a bind that landed from one that changed nothing. The caller has
	// already proved the park is this card's by the exact tool_use_id and the
	// full input, so this write only records the id — it never picks a park.
	BindGate(ctx context.Context, itemID ItemID, requestID string) (*Item, error)

	// BindQuestionID stamps the question's stable id on an open card created
	// without one because the session record lagged at creation.
	//
	// ⚠️ First-write-wins and only touches an open card whose question id is
	// empty: a card that already carries an id or is closed is a no-op that
	// returns (nil, nil), so a late bind can never re-point a card at another
	// question.
	BindQuestionID(ctx context.Context, itemID ItemID, questionID string) (*Item, error)

	// CloseUndeliveredQuestionEnded closes a HELD card (open with answered_at
	// set) whose question provably ended before its answer could be delivered.
	//
	// ⚠️ It is NOT a reopen and NOT a plain close. The old contract skipped a
	// held card on question-ended evidence because "the hold owns that
	// transition" — but a question that has provably ended has no menu left to
	// type the answer into, so the hold can only retry to the delivery bound and
	// reopen a card nobody can ever answer. Measured 2026-12-16 on item
	// 7fb12c2e…: answered on the board at 08:19:05Z after the question's
	// approve-by deadline had passed, the menu was already gone, and the card
	// reopened as `failed_returned` with the operator's selections lost.
	//
	// It records answer_delivery=failed_closed, preserves the answer fields on
	// the closed card, writes a `failed` attempt under the question-ended
	// carrier, and is idempotent: an already-closed, already-delivered,
	// un-answered, or ambiguous (`sent_unrecorded`) card is returned unchanged.
	// expectedAnsweredAt is a compare-and-set so a fresher answer is never
	// closed by a stale snapshot.
	CloseUndeliveredQuestionEnded(
		ctx context.Context,
		itemID ItemID,
		reason CloseReason,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)

	// CloseUndeliveredPointerFallback closes a pointer-ready HELD card after the
	// pointer fallback bound, refusing atomically when the pointer route holds a
	// live answer claim or a consumption receipt for its current answer.
	CloseUndeliveredPointerFallback(
		ctx context.Context,
		itemID ItemID,
		reason CloseReason,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)

	// MarkSessionEnded records that the asking session ended while this card
	// held an answer — the start of the wait for the session to come back.
	// First-write-wins for one end; a card that is not held is unchanged.
	MarkSessionEnded(
		ctx context.Context,
		itemID ItemID,
		at *libtime.DateTime,
	) (*Item, error)

	// ClearSessionEnded drops the session-ended time when the session is seen
	// alive again, so a later end starts a new wait.
	ClearSessionEnded(ctx context.Context, itemID ItemID) (*Item, error)

	// ReconcileSessionEndedHeld applies the session-ended wait to a held card
	// whose session is positively gone: stores session_ended_at, raises the ONE
	// kept-answer notice past HeldAnswerNoticeDelay (card stays open), and closes
	// the card `failed_closed` at the final bound, updating that same notice.
	// A transcript that already holds the answer line settles it delivered.
	ReconcileSessionEndedHeld(
		ctx context.Context,
		itemID ItemID,
		reason CloseReason,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)

	// PrepareUndeliveredNotices records when this version first ran on the store
	// and retires the per-item undelivered notices of an earlier version into the
	// grouped one. Idempotent; it reports whether it retired any.
	PrepareUndeliveredNotices(ctx context.Context) (bool, error)

	// RecordAttempt stores what an attempting arm observed about one item's
	// answer — which arm tried, and whether it delivered.
	//
	// ⚠️ It is called by the arm that ATTEMPTS delivery, never by the arm that
	// records the answer. The answering script resolves a target and delivers
	// nothing, so writing the attempt where the answer is recorded would make
	// every answer read as attempted.
	//
	// The item must exist: an attempt against an unknown item is
	// ErrItemNotFound rather than an orphan record, because the read surface
	// joins the record to the item's CreatedAt and a record with nothing to
	// join to could never be read back.
	//
	// ⚠️ A settled `delivered` is first-write-wins. Later writes keep the
	// top-level carrier/outcome/attempted_at, but the settlement is carried
	// forward, so a redundant carrier arriving after the gate was settled cannot
	// erase a real delivery. Read `Delivery` or `DeliveryAttempt.EffectiveOutcome`
	// rather than the raw Outcome.
	RecordAttempt(
		ctx context.Context,
		itemID ItemID,
		carrier string,
		outcome DeliveryOutcome,
		targetSession string,
	) (*DeliveryAttempt, error)

	// RecordAttemptWithReason is RecordAttempt carrying the arm's own
	// explanation for the outcome, so a card reading `undeliverable` can say
	// why. Same semantics, including the first-write-wins settlement.
	RecordAttemptWithReason(
		ctx context.Context,
		itemID ItemID,
		carrier string,
		outcome DeliveryOutcome,
		reason string,
		targetSession string,
	) (*DeliveryAttempt, error)

	// RecordAttemptForAnswer is RecordAttempt bound to the answer the caller
	// observed. It refuses with ErrAnswerSuperseded when the item's current
	// `answered_at` differs from expectedAnsweredAt, or when the item carries no
	// answer — so a receipt for an answer the card no longer holds cannot settle
	// a card the delivery arm has reopened. Same semantics as
	// RecordAttemptWithReason otherwise.
	RecordAttemptForAnswer(
		ctx context.Context,
		itemID ItemID,
		carrier string,
		outcome DeliveryOutcome,
		reason string,
		targetSession string,
		expectedAnsweredAt *libtime.DateTime,
	) (*DeliveryAttempt, error)

	// RecordAttemptForAnswerWithExecutor is RecordAttemptForAnswer carrying the
	// session that CONSUMED the answer, for an arm that acts on it from a session
	// other than the asker's — `approve-run` executing an approved card.
	//
	// ⚠️ targetSession stays the ASKER. An arm that acts on the answer from
	// elsewhere must not name itself there: the record answers "did the answer
	// reach the session that asked", and naming the executor made a card answered
	// by the operator read `delivered` to a session that never asked (measured
	// 2026-12-08: 8 of 4,127 answered cards, all carrier `approve-run:client`).
	// executedBy is where the executor goes, and it is empty for every pane-typing
	// arm.
	RecordAttemptForAnswerWithExecutor(
		ctx context.Context,
		itemID ItemID,
		carrier string,
		outcome DeliveryOutcome,
		reason string,
		targetSession string,
		executedBy string,
		expectedAnsweredAt *libtime.DateTime,
	) (*DeliveryAttempt, error)

	// RecordAcceptance stores that the session's own process ACCEPTED the
	// answer, before the release was confirmed.
	//
	// ⚠️ It is first-write-wins and it is what stops an accepted answer being
	// posted twice: the wrapper refuses a second answer for the same request
	// (`request already answered`), which the client reads as a permanent
	// refusal, and the card would settle `failed` over a verdict that did land.
	// The acceptance is written BEFORE the confirmation so a restart resumes
	// confirming rather than re-sending.
	RecordAcceptance(
		ctx context.Context,
		itemID ItemID,
		carrier string,
		requestID string,
		reason string,
		targetSession string,
	) (*DeliveryAttempt, error)

	// RecordAttemptCount increments how many times this item's answer has been
	// attempted, and returns the new total.
	//
	// ⚠️ It is a separate write because it records a different fact. An attempt
	// HAPPENED — true for `ok`, `refuse`, `no-pane` and `retry` alike — while an
	// outcome was OBSERVED — true only for `delivered` and `failed`, which is
	// exactly why RecordAttempt is called only for those. § Delivery attempts
	// derives `never_attempted` from the attempt record's ABSENCE, so a count
	// carried on that record would make the derivation unreachable; this sibling
	// record leaves both facts true.
	//
	// ⚠️ Call it BEFORE the verdict is known. A counter that increments only on
	// an observed outcome reads ~1 per window while the loop it exists to bound
	// runs untouched — the items that loop forever are the ones no carrier can
	// reach, and those write no attempt record at all.
	RecordAttemptCount(
		ctx context.Context,
		itemID ItemID,
		verdict DeliveryVerdict,
		reason string,
	) (int, error)

	// NoteAttemptReason replaces the count record's last reason without touching
	// the count or the timestamp.
	//
	// ⚠️ It exists for the reason discovered AFTER the attempt was counted — the
	// headless arm's own refusal text. Incrementing again would distort the park
	// threshold, so this annotates the existing record; an item with no count
	// record is a no-op.
	NoteAttemptReason(ctx context.Context, itemID ItemID, reason string) error

	// PutPendingWake records that a wake for itemID is owed to managerSession
	// because the manager's pane composer was busy.
	//
	// ⚠️ It is the DURABLE half of a deferral that flushPending otherwise keeps
	// only in memory (wakePass.pending): a controller restart would forget the
	// wake was owed, and a manager continuously busy past every pass never frees.
	// Written by the arm that ATTEMPTS delivery, on the deferral verdict — never
	// by the arm that records the answer.
	//
	// The item must exist: a pending wake against an unknown item is
	// ErrItemNotFound rather than an orphan record, because the drain returns the
	// items it drains and a record with nothing to return could never be read.
	// An empty manager session is ErrManagerSessionRequired — the session is the
	// key half, and a wake queued for nobody is never drained.
	//
	// ⚠️ The write is refused when the wake record already shows a delivery for
	// this card and target at or after `since`, and the check shares the write's
	// transaction. `since` is the instant the deferral is about — the batch's own
	// start — so a delivery that predates it never suppresses the record.
	PutPendingWake(
		ctx context.Context,
		managerSession string,
		itemID ItemID,
		since libtime.DateTime,
	) error

	// DrainPendingWakes returns the wakes owed to managerSession and deletes
	// their records in ONE transaction — drain-and-mark, never drain-and-hope.
	//
	// ⚠️ The atomicity IS the idempotency: the `Stop` hook that drains can fire
	// more than once for one turn boundary, and a second call finds the bucket
	// empty because the first committed the deletion, so a wake is delivered
	// exactly once.
	//
	// An item no longer open is dropped rather than returned — the wake is moot —
	// but its record is still deleted. The items are returned as they stand
	// NOW, re-read inside the drain, not as they stood when queued: a gate
	// answered since queueing is dropped rather than handed to the manager.
	DrainPendingWakes(ctx context.Context, managerSession string) (Items, error)

	// PendingWakes returns the wakes owed to managerSession without draining
	// them. It is the read half the tests and the no-double-delivery check use;
	// the drain never calls it.
	PendingWakes(ctx context.Context, managerSession string) (Items, error)

	// ClearPendingWakes deletes the records for the given items without
	// returning them, for a wake delivered by a pass rather than by the drain.
	//
	// ⚠️ Without it, a record written on a deferral outlives a later successful
	// pass delivery, and the turn-boundary drain returns the still-open item a
	// second time — exactly-once would hold within each path but not across
	// them. An unknown key is not an error.
	ClearPendingWakes(ctx context.Context, managerSession string, itemIDs []ItemID) error

	// AppendWakeEvent writes one timestamped event to the append-only wake
	// record: a reservation, a release, a delivery or an uncertain send.
	AppendWakeEvent(ctx context.Context, event WakeEvent) error

	// PruneWakeEvents deletes the wake events older than WakeEventRetention and
	// returns how many it removed. The wake pass calls it once per pass; a
	// delivery check must not, because the walk visits every key in the bucket.
	PruneWakeEvents(ctx context.Context, now libtime.DateTime) (int, error)

	// WakeEvents returns one card's wake record, oldest first.
	WakeEvents(ctx context.Context, itemID ItemID) ([]WakeEvent, error)

	// WakeDeliveredSince reports whether the record shows a delivery for this
	// card and target at or after since.
	WakeDeliveredSince(
		ctx context.Context,
		itemID ItemID,
		managerSession string,
		since libtime.DateTime,
	) (bool, error)

	// WakeReplayLine returns the line the most recent attempt put into the pane
	// for this card and target, when that attempt has no recorded outcome — the
	// last event is `attempted` or `uncertain`.
	//
	// ⚠️ It is the replay guard: the caller rebuilds the delivery's PendingLine
	// from it, so the carrier's at-most-once check runs even for a bare send,
	// which skips the transcript check when no marker is present. A settled
	// attempt returns no line.
	WakeReplayLine(
		ctx context.Context,
		itemID ItemID,
		managerSession string,
	) (string, bool, error)

	// ReserveWake takes one allowance for a card and target inside a rolling
	// WakeBudgetWindow, or refuses at WakeBudgetCap. The read and the write share
	// one transaction, so a typed send and a store drain racing at the last
	// allowance cannot both be granted.
	ReserveWake(
		ctx context.Context,
		itemID ItemID,
		managerSession string,
		carrier string,
		stateAtEmission string,
		now libtime.DateTime,
	) (bool, error)

	// DeliveryAttemptCounts returns every attempt count, keyed by item id — the
	// deliver arm consults it for every item on every cycle.
	//
	// ⚠️ The returned map is a shared, read-only snapshot: the store may serve it
	// again to another caller without a read, so a caller that mutates it corrupts
	// every other reader. Copy it before changing anything.
	DeliveryAttemptCounts(ctx context.Context) (map[ItemID]DeliveryAttemptCount, error)

	// ParkDelivery records that an item's answer stopped being attempted, naming
	// the verdict and reason that ended it.
	ParkDelivery(ctx context.Context, park DeliveryPark) error

	// DeliveryParks returns every parked item, keyed by item id.
	DeliveryParks(ctx context.Context) (map[ItemID]DeliveryPark, error)

	// ClearDeliveryPark ends a park and forgets the attempt count that earned
	// it, so the item starts a fresh backoff cycle.
	ClearDeliveryPark(ctx context.Context, itemID ItemID) error

	// IsSessionLive reports whether the session a parked item is addressed to
	// currently has a live process.
	//
	// ⚠️ It exists so the deliver arm can decide whether to RE-OPEN a park
	// without attempting a delivery first. Probing by attempting would defeat
	// the park: every probe increments the count, so a session that never comes
	// back would still be retried forever — the loop the park exists to stop.
	// The registry is the only thing that can answer this without an attempt.
	IsSessionLive(ctx context.Context, sessionID string) bool

	// Delivery returns the derived delivery status for one item — the one query
	// that answers "did my answer reach the session?".
	//
	// It returns the DERIVED status rather than the raw record, because
	// `never_attempted` and `pre_trail_unknown` are stored nowhere: nobody is
	// present to write them. They are separated by the item's own CreatedAt
	// against DeliveryTrailEpoch, so an absent record is never the sole encoding
	// of both.
	//
	// It deliberately does not key on State. Per the schema, a close is a clear
	// rather than an answer, so a `closed` item with no `answered_at` was never
	// delivered — and reading it as delivered would repeat the overstatement
	// this record exists to remove.
	Delivery(ctx context.Context, itemID ItemID) (*DeliveryReport, error)

	// DeliveryReports returns the derived delivery status for every item given,
	// in ONE read transaction.
	//
	// It exists for the board, which derives a report for every row it draws.
	// Delivery opens one read transaction per item, which is right for a single
	// card and wrong for a page of them: measured 2026-11-16, the live board
	// rendered 772 rows per render at 3.5 renders per second, so a per-row call
	// cost ~2700 read transactions a second. This reads the same records once.
	//
	// The items are passed in because every caller already holds them from
	// ReadBoard. Each item gets a report — an item with no attempt record
	// included, since the absent case is derived from the item's own
	// timestamps. The map is non-nil and empty for an empty input.
	DeliveryReports(ctx context.Context, items Items) (map[ItemID]*DeliveryReport, error)

	// DeliveryAttempts returns every recorded delivery attempt, keyed by item
	// id.
	//
	// It exists for a whole-population read. Delivery opens one read
	// transaction per item, which is right for a single card and wrong for a
	// metrics scrape over every card, so this returns the same records in one
	// transaction. It reads exactly the records Delivery reads, so the two
	// cannot disagree about an attempt — only about how many transactions it
	// took to say so.
	//
	// ⚠️ The map is non-nil but empty when nothing has ever been attempted. An
	// absent key means "no attempt recorded", which is not the same as a failed
	// attempt and must not be read as one.
	DeliveryAttempts(ctx context.Context) (map[ItemID]DeliveryAttempt, error)

	// DeliveryAttemptsEach walks every recorded delivery attempt in one read
	// transaction and hands each to visit, without building the map
	// DeliveryAttempts returns.
	//
	// ⚠️ It is the folding form of the same read, for a caller that aggregates
	// the attempts and retains only some fields of some of them. It reads the
	// same records, so the two forms cannot disagree about an attempt.
	DeliveryAttemptsEach(ctx context.Context, visit func(ItemID, DeliveryAttempt) error) error

	// StageDeltaObservationsEach walks every completed leg of every card's
	// journey, handing the pair id and its seconds to visit.
	//
	// ⚠️ It is the source the stage-delta collector folds, and the reason that
	// collector no longer decodes a history row per scrape. The records are
	// written on the transition that completes each leg and pruned with their
	// item, so the population it walks is the history population's.
	StageDeltaObservationsEach(
		ctx context.Context,
		visit func(pairID uint8, seconds float64) error,
	) error

	// BackfillStageDeltaObservations fills the stage-delta records from the
	// history index for a store that predates them, in short batched write
	// transactions, and resumes where an interrupted run stopped. It is a no-op
	// (AlreadyBuilt) once the marker is set. Run by StageDeltaBackfillJob at
	// boot, never from a read path.
	BackfillStageDeltaObservations(
		ctx context.Context,
		onBatch func(StageDeltaBackfillResult) error,
	) (StageDeltaBackfillResult, error)

	// ListPendingBySession returns the pending-delivery entries waiting for the
	// given producer session, in item-id order. Phase C's drain hook reads this.
	ListPendingBySession(ctx context.Context, targetSession string) (PendingDeliveries, error)

	// PendingDeliveryFor returns the pending-delivery record for one item, or
	// nil when none exists.
	PendingDeliveryFor(ctx context.Context, itemID ItemID) (*PendingDelivery, error)

	// PendingDeliveriesFor returns the pending-delivery records for the given
	// items in ONE read transaction; items without an entry are absent.
	PendingDeliveriesFor(
		ctx context.Context,
		items Items,
	) (map[ItemID]*PendingDelivery, error)

	// SetPendingDeliveryWaiting records that the answer is still waiting on the
	// named blocker, with the next attempt time.
	SetPendingDeliveryWaiting(
		ctx context.Context,
		itemID ItemID,
		reasonCode PendingReasonCode,
		reason string,
		nextAttemptAt *libtime.DateTime,
	) error

	// MarkPendingDeliveryDelivered records that the pending answer reached its
	// producer session.
	MarkPendingDeliveryDelivered(ctx context.Context, itemID ItemID) error

	// MarkPendingDeliveryCancelled records that the operator closed the card.
	MarkPendingDeliveryCancelled(ctx context.Context, itemID ItemID) error

	// MarkPendingDeliveryExpired records that a time-sensitive answer's
	// validity deadline passed before delivery.
	MarkPendingDeliveryExpired(ctx context.Context, itemID ItemID) error

	// ExpirePendingDeliveries moves every waiting pending-delivery entry whose
	// delivery deadline has passed to expired_before_delivery.
	ExpirePendingDeliveries(ctx context.Context) (int, error)

	// ReconcileBacklog walks the failed-delivery backlog, re-arms the
	// pending-delivery entry of every unconsumed item (waiting, next attempt
	// now), and writes one `item=<id> disposition=<redeliver|skip>` line per
	// backlog item to w. It returns how many backlog items it reported.
	ReconcileBacklog(ctx context.Context, w io.Writer) (int, error)

	// ReportBacklog walks the failed-delivery backlog and writes one
	// `item=<id> disposition=<redeliver|skip>` line per backlog item to w,
	// re-arming nothing and writing nothing to the store. It returns how many
	// backlog items it reported — the read-only report the operator reads
	// before any bulk redelivery.
	ReportBacklog(ctx context.Context, w io.Writer) (int, error)
}

// Items is a collection of Item.
type Items []Item

// PushRequest carries a producer's declaration. The store owns ItemID, State,
// CreatedAt and the answer fields; the producer owns everything else.
type PushRequest struct {
	ProducerID      ProducerID      `json:"producer_id"`
	ProducerKind    ProducerKind    `json:"producer_kind"`
	ProvenanceClass ProvenanceClass `json:"provenance_class,omitempty"`
	LivenessRef     LivenessRef     `json:"liveness_ref"`
	DedupKey        DedupKey        `json:"dedup_key"`
	InterruptClass  InterruptClass  `json:"interrupt_class"`
	// Risk is the producer's declaration of how much care this deserves.
	// Stored unchanged, exactly as InterruptClass is: the store reads it back
	// and neither recomputes nor promotes it. Absent means DecisionRisk.
	//
	// ⚠️ Without this field on the REQUEST the declaration never reaches the
	// store at all. The push body carried it, the Item had a place to put it,
	// and nothing joined the two — so `--risk` on the poster was silently
	// dropped. Caught by exercising the deployed board end to end, not by a unit
	// test: the render-time derivation kept working, so every card still
	// coloured correctly and the only symptom was that a producer could not
	// declare anything at all.
	Risk              Risk              `json:"risk,omitempty"`
	Payload           Payload           `json:"payload"`
	Context           ItemContext       `json:"context,omitempty"`
	AnswerMechanism   AnswerMechanism   `json:"answer_mechanism"`
	Options           AnswerOptions     `json:"options,omitempty"`
	AnswerCardinality AnswerCardinality `json:"answer_cardinality,omitempty"`
	Questions         Questions         `json:"questions,omitempty"`
	// AskTool is the harness tool whose call raised this item (`AskUserQuestion`,
	// `Bash`, …), or empty when the event carried none. It is what lets the menu
	// arm require PROOF of an open menu instead of inferring one from `options`:
	// a `Stop` closer carries options for rendering and never shows a menu.
	AskTool string `json:"ask_tool,omitempty"`
	// OperatorOnly is the ONE lever a producer has over routing: mark the card
	// operator-only so the controller skips the escalation chain and targets
	// operator. A boolean, NOT a free-form target — a producer gets to say "this
	// is yours", never "this goes to that manager". The controller sets it from
	// the operator-tier classification for permission-class gates; a producer may
	// also set it explicitly. The computed Target is never accepted from a
	// producer (see Item.Target).
	OperatorOnly bool `json:"operator_only,omitempty"`
	// Subject names what the card is ABOUT when that is not the session that
	// raised it — the task row a manager's blocker card refers to. Absent is the
	// ordinary case. See [[Attention Item Schema]] § Fields.
	Subject   *Subject          `json:"subject,omitempty"`
	ExpiresAt *libtime.DateTime `json:"expires_at,omitempty"`
	// AskedAt is when the producer's own hook event says the gate was asked.
	// Supplied, never derived; absent is legal and means the producer carries no
	// ask timestamp, which is what every producer predating the field does.
	//
	// ⚠️ Without this field on the REQUEST the declaration never reaches the
	// store at all: the body carries it, Item has a place to put it, and nothing
	// joins the two — the same silent drop `Risk` documents.
	AskedAt *libtime.DateTime `json:"asked_at,omitempty"`
	// RequestID is the wrapper's pending-request id this card is ABOUT, fixed when
	// the card is created for a `permission` gate.
	//
	// ⚠️ It is not the answer's own field. The board posts no request id, so a
	// card that carried one only after being answered could not bind the answer
	// to the gate it was decided for: the delivery arm would resolve whatever the
	// session has parked at delivery time. Writing it at creation is what makes
	// `expectRequestID` a check rather than a guess.
	RequestID string `json:"request_id,omitempty"`
	// GateHeld marks a permission card created without a matching wrapper park:
	// it is queued behind another prompt of the same session and is not
	// answerable until its park registers and binds it. Set by the hook-event
	// ingest; stored as Item.GateHeld.
	GateHeld bool `json:"gate_held,omitempty"`
	// QuestionID is the stable id of the question this card stands for — the
	// same value the session record carries as `question.id`.
	//
	// ⚠️ Without this field on the REQUEST the declaration never reaches the
	// store at all — the same silent drop `Risk`, `AskedAt` and `WorkerMode`
	// document. It is the card-side half of the id `docs/session-record.md`
	// § The question id defines.
	QuestionID string `json:"question_id,omitempty"`
	// WorkerMode is the producer's declaration of what kind of worker the asking
	// session is — `headless` or `interactive`. Stored first-write-wins: the mode
	// is fixed at spawn, so a later re-push cannot relabel the card.
	//
	// ⚠️ Without this field on the REQUEST the declaration never reaches the
	// store at all — the same silent drop `Risk` and `AskedAt` document.
	WorkerMode WorkerMode `json:"worker_mode,omitempty"`
	// fullPayload is the uncut card text the in-process event ingest sink read
	// from the producer's event record, carried only for the permission-tier
	// classifier. It is unexported so no producer can set it over the HTTP push
	// API (encoding/json ignores it); the stored Payload stays the cut card text.
	fullPayload Payload
	// fullPayloadProven reports that fullPayload is the whole command, proven by
	// the event id rather than read from the producer's cut detail, so its length
	// is no sign of a cut.
	fullPayloadProven bool
	// parkSeen reports that the wrapper probe saw an open park for the session
	// during the creation-time bind — an open question, so a transcript-settled
	// skip must keep the card.
	parkSeen bool
	// settledByTranscript reports that the card was skipped because every
	// transcript block matching the ask already carries its tool_result.
	settledByTranscript bool
}

// Validate returns an error when the declaration violates the schema's rules
// for the fields a producer owns.
//
// It is deliberately NOT Item.Validate. Three of the schema's fields —
// ItemID, State and CreatedAt — are written by the store, so a producer's
// request cannot carry them and must not be judged against them. Reusing
// Item.Validate here would reject every push for an empty ItemID, which is
// exactly what it did when this was first run end to end.
func (p PushRequest) Validate(ctx context.Context) error {
	return validation.All{
		validation.Name("ProducerID", validation.NotEmptyString(p.ProducerID)),
		validation.Name("ProducerKind", p.ProducerKind),
		validation.Name("ProvenanceClass", p.ProvenanceClass),
		validation.Name("LivenessRef", p.LivenessRef),
		validation.Name("DedupKey", validation.NotEmptyString(p.DedupKey)),
		validation.Name(
			"DedupKeyPerPostValue",
			validation.HasValidationFunc(p.validateDedupKey),
		),
		validation.Name("InterruptClass", validation.NotEmptyString(p.InterruptClass)),
		validation.Name("Risk", p.Risk),
		validation.Name("Payload", validation.NotEmptyString(p.Payload)),
		validation.Name("Options", validation.HasValidationFunc(p.validateOptions)),
		validation.Name(
			"AnswerCardinality",
			validation.HasValidationFunc(p.validateAnswerCardinality),
		),
		validation.Name("Questions", validation.HasValidationFunc(p.validateQuestions)),
		validation.Name("AnswerMechanism", p.AnswerMechanism),
		validation.Name("ExpiresAt", validation.HasValidationFunc(p.validateExpiresAt)),
		validation.Name("WorkerMode", p.WorkerMode),
		validation.Name("Subject", validation.HasValidationFunc(p.validateSubject)),
	}.Validate(ctx)
}

// validateSubject applies the subject rule to a push request. Absent is legal
// and is the ordinary case: a card is usually about its own session.
func (p PushRequest) validateSubject(ctx context.Context) error {
	if p.Subject == nil {
		return nil
	}
	return p.Subject.Validate()
}

// perPostDedupKeySuffix matches a dedup key whose trailing segment is a
// timestamp rather than part of the gate's identity.
//
// One shape is refused: an epoch second, behind any non-alphanumeric
// separator. A UUID is deliberately **not** refused — `compact:<session-uuid>`
// and `compact-approval:<session-uuid>` are stable, session-scoped keys, and a
// uuid arm refuses them: two live producers 400 on every push, to catch a
// shape the guard cannot tell apart from a legitimate identity. Same reasoning
// as the ISO date below.
//
// The eight-digit park id and the 40-character approval hash deliberately do
// not match — both are stable, and refusing them would break every producer
// that already posts them.
//
// ⚠️ Residual, accepted rather than hidden: a millisecond or nanosecond epoch
// (`date +%s%3N`) and a separator-less nonce still reach the store. Closing
// those needs a stability check across posts, not a wider regex.
//
// ⚠️ A bare ISO date is NOT refused either: a per-post date is
// indistinguishable from a stable dated name. `sun-k3s-migration-nuke-2026-11-24`
// (pkg/decision-record_test.go) is a real, stable key that ends in a date, and
// a date-shape guard would refuse it on the very day it was posted.
var perPostDedupKeySuffix = regexp.MustCompile(`(?:^|[^0-9A-Za-z])[0-9]{10}$`)

// validateDedupKey refuses a key that carries a per-post value.
//
// Open-scoped suppression compares (producer_id, dedup_key), so a key that
// changes per post never matches its own previous post and every re-post mints
// another card. Measured 2026-12-13: session 090c392a composed
// `--dedup-key prw-v0331-mirror-fresh-$(date +%s)` inline and one approval
// question reached the board as three open cards.
//
// The rule is on the trailing segment's shape, not on a digit count: a
// `-\d{10}$` guard would pass this defect's own probe while leaving a
// uuid-shaped key live.
func (p PushRequest) validateDedupKey(ctx context.Context) error {
	if !perPostDedupKeySuffix.MatchString(p.DedupKey.String()) {
		return nil
	}
	return errors.Wrapf(
		ctx,
		validation.Error,
		"dedup key '%s' carries a per-post value; derive it from the gate's stable identity so a re-post returns the existing card",
		p.DedupKey.String(),
	)
}

// validateExpiresAt applies the shared deadline rule to a push request.
//
// ⚠️ This half is the one that covers a dedup RE-push, and leaving it out is how
// the guard first shipped half-armed. `Item.Validate` runs only on the
// fresh-item path; a re-push onto an existing open key goes through
// `updateExistingIfLive`, which never validates. Without this rule a producer
// re-pushing `expires_at: 0001-01-01T00:00:00Z` onto a key it already holds
// stores a zero instant unchecked, and that row is deleted on the next read.
// The rule itself lives in one place so the request gate and the stored item
// cannot disagree about what a deadline is.
func (p PushRequest) validateExpiresAt(ctx context.Context) error {
	return validateExpiresAt(ctx, p.ExpiresAt)
}

// validateOptions enforces the schema's message-only rule for `options`, at push
// time rather than only at store time, so a producer learns its declaration is
// rejected from the push response rather than from a stored item it cannot read
// back.
//
// The field is absent on `permission` and `ack` alike, because neither class
// offers the operator a choice to make. An empty list is legal — `options` is
// optional.
func (p PushRequest) validateOptions(ctx context.Context) error {
	if len(p.Options) == 0 {
		return nil
	}
	if p.AnswerMechanism != MessageAnswerMechanism {
		return errors.Wrapf(
			ctx,
			validation.Error,
			"options are only allowed on a message item, got answerMechanism '%s'",
			p.AnswerMechanism,
		)
	}
	return p.Options.ValidateForCardinality(ctx, p.AnswerCardinality)
}

// validateAnswerCardinality enforces the message-only rule for
// `answer_cardinality` at push time rather than only at store time, so a
// producer learns its declaration is rejected from the push response rather
// than from a stored item it cannot read back.
//
// An empty value is legal — the schema declines to reject an omitted
// cardinality, and an absent value reads as `single`.
func (p PushRequest) validateAnswerCardinality(ctx context.Context) error {
	if p.AnswerCardinality == "" {
		return nil
	}
	if p.AnswerMechanism != MessageAnswerMechanism {
		return errors.Wrapf(
			ctx,
			validation.Error,
			"answerCardinality is only allowed on a message item, got answerMechanism '%s'",
			p.AnswerMechanism,
		)
	}
	return p.AnswerCardinality.Validate(ctx)
}

// validateQuestions enforces the message-only rule for `questions` at push
// time, and validates the units when present. An empty list is legal —
// `questions` is optional, and an absent value is what every single-question
// item carries.
func (p PushRequest) validateQuestions(ctx context.Context) error {
	if len(p.Questions) == 0 {
		return nil
	}
	if p.AnswerMechanism != MessageAnswerMechanism {
		return errors.Wrapf(
			ctx,
			validation.Error,
			"questions are only allowed on a message item, got answerMechanism '%s'",
			p.AnswerMechanism,
		)
	}
	return p.Questions.Validate(ctx)
}

// AttentionStoreBucketName is the bucket every item lives in.
var AttentionStoreBucketName = libkv.NewBucketName("attention-items")

// HistoryFilter narrows a History page. Every set field must hold for an item
// to be returned; a zero HistoryFilter narrows nothing. Several filters passed
// to one call are merged into one.
//
// ⚠️ It exists for the polling readers, not for counting. The store's own
// consumers read the whole history on a timer to find a handful of their own
// cards — measured 2026-11-03, 8 manager watchers each read `?limit=50000`
// every 60 s for `park:` cards — and a filter applied server-side is what lets
// them stop doing that.
type HistoryFilter struct {
	// Producers keeps items whose `producer_id` is one of these. Empty ids are
	// ignored: an empty id would match every item whose producer declared none.
	Producers []ProducerID
	// DedupKeyPrefix keeps items whose `dedup_key` starts with it.
	DedupKeyPrefix DedupKey
	// RatedOnly keeps items the operator has rated (`rating` is up or down).
	// It exists for the ratings readout, which counts rated cards and otherwise
	// has to walk the whole store: the read is O(offset) on the index, so
	// reading every page to find a few hundred rated rows is the cost this
	// removes. An unrated item carries no `rating` key at all, so the raw-byte
	// pre-check can rule it out before the decode.
	RatedOnly bool
	// RequestID keeps items whose `request_id` is exactly this — the wrapper's
	// own permission-gate id, not the store's item id.
	//
	// ⚠️ It exists because a park's request id is the ONLY identifier a
	// permission-integrity investigation still holds after the fact: the wrapper
	// logs the gate, and the item that carries the answer was until now
	// unreachable once it closed. History is the read that includes closed items,
	// so the join belongs here rather than on Read or ReadBoard, which exclude
	// `closed` by design.
	//
	// It is an EXACT match, unlike DedupKeyPrefix: two gates are never the same
	// gate, and a prefix match would answer a lookup for `dnfc19wabg5s` with
	// `dnfc19wabg5s2` as well.
	RequestID string
	// QuestionID keeps items whose `question_id` is exactly this — the question's
	// own id (the hook's content-hash event key or the tool-use id), not the
	// store's item id.
	//
	// ⚠️ It exists because a hook-created question item carries a content hash as
	// its `dedup_key` and the question id only in `question_id`, so a
	// DedupKeyPrefix lookup misses it entirely. It is an EXACT match for the same
	// reason RequestID is: a prefix would answer a lookup for one question with
	// another sharing its first characters.
	QuestionID string
	// AnsweredFrom keeps items whose `answered_at` is at or after this instant
	// (inclusive). An unanswered item carries no `answered_at` and never matches
	// a time-narrowed read. Absent means unbounded on the lower side.
	AnsweredFrom *libtime.DateTime
	// AnsweredTo keeps items whose `answered_at` is at or before this instant
	// (inclusive). Absent means unbounded on the upper side.
	//
	// ⚠️ The pair is what lets a caller read one answered window without walking
	// the whole creation-ordered history: the read walks the answered_at index
	// instead, so a card created long before the window but answered inside it is
	// still returned.
	AnsweredTo *libtime.DateTime
}
