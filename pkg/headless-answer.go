// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// AnswerContext is what a headless delivery needs beyond the item itself: the
// workspace the resumed child starts in, and the vault task the session is
// anchored to.
//
// Both are resolved from the item's own provenance — never guessed. An empty
// Cwd is legal (the wrapper inherits its own), and an empty TaskName is the
// normal shape for a session that is anchored to no task, which is why the
// delivery simply omits the closing command rather than inventing a name.
type AnswerContext struct {
	// Cwd is the session's working directory, used as the resumed child's cwd.
	Cwd string
	// TaskName is the vault task title, or "" when nothing resolved.
	TaskName string
}

// AnswerContextResolver resolves the delivery context for one answered item.
type AnswerContextResolver interface {
	// AnswerContext returns the item's delivery context, or a zero value when
	// nothing could be resolved.
	AnswerContext(ctx context.Context, item Item) AnswerContext
}

// NewProvenanceAnswerContext creates a resolver reading the item's cwd and task
// off the board's own provenance resolver.
//
// ⚠️ It reuses the provenance resolver rather than a second lookup of the vault
// index and the session registry: a second source would be a second answer to
// "which task is this session on", and the board would then be able to show one
// task while the delivery named another. A nil resolver resolves nothing, which
// is what a host with no configured vault gets.
func NewProvenanceAnswerContext(resolver ProvenanceResolver) AnswerContextResolver {
	return &provenanceAnswerContext{resolver: resolver}
}

type provenanceAnswerContext struct {
	resolver ProvenanceResolver
}

func (r *provenanceAnswerContext) AnswerContext(
	ctx context.Context,
	item Item,
) AnswerContext {
	if r.resolver == nil {
		return AnswerContext{}
	}
	provenance, ok := r.resolver.Resolve(ctx, Items{item})[item.ItemID]
	if !ok {
		return AnswerContext{}
	}
	return AnswerContext{Cwd: provenance.Cwd, TaskName: provenance.TaskName}
}

// HeadlessDeliveryResult is what one delivery attempt established.
//
// ⚠️ The two fields answer DIFFERENT questions and neither implies the other.
// `Terminal` says this arm will not look at the card again — delivered, failed
// for good, or expired. `Outcome` says WHAT it recorded. A caller that settles
// the card on `Terminal` alone settles a card whose delivery FAILED: the
// operator's answer leaves the board as answered while the worker was never
// released, and nothing re-asks. Settlement is therefore gated on
// `Outcome == DeliveredOutcome`, never on `Terminal`.
type HeadlessDeliveryResult struct {
	// Terminal reports that the card is finished for this arm.
	Terminal bool
	// Outcome is the delivery outcome recorded for the card, or "" when nothing
	// was recorded (still pending).
	Outcome DeliveryOutcome
}

// Delivered reports whether the attempt both finished and delivered.
func (r HeadlessDeliveryResult) Delivered() bool {
	return r.Terminal && r.Outcome == DeliveredOutcome
}

// ResumeCheck is the answer to "can this session be resumed through the
// headless path".
type ResumeCheck struct {
	// OK is true when the ledger and the transcript say the session can be
	// resumed.
	OK bool
	// Retry is true when the evidence could not be read: the answer is not
	// refused for good, it is retried within the item's bound.
	Retry bool
	// Reason names why the session cannot be resumed, or why the check could
	// not be answered.
	Reason string
}

// HeadlessAnswerDeliverer carries an answered card into a session that has no
// pane.
//
// ⚠️ It exists because a pane-less session is pane-less BY CONSTRUCTION — every
// headless `sdk-cli` worker — so the pane path does not fail on those cards, it
// has nothing to type into. Treating that as "nothing to do" silently dropped
// the operator's answer, and the worker re-asked the identical question.
type HeadlessAnswerDeliverer interface {
	// DeliverHeadless attempts one delivery of an answered card.
	//
	// The result is terminal when this arm will not look at the card again, and
	// carries the outcome it recorded. A caller settles the card only on a
	// DELIVERED outcome; a terminal failure is recorded and the card stays
	// visible.
	DeliverHeadless(ctx context.Context, item Item) HeadlessDeliveryResult

	// CanResume reports whether this session can be resumed through the
	// headless path, and when it cannot, why. Retry is set when the ledger could
	// not be read (unknown, not missing): the caller retries within the item's
	// bound instead of refusing for good.
	//
	// ⚠️ The verdict reads the spawn ledger (mode `headless`) and the session
	// transcript's last entrypoint (`sdk-cli`) — never the wrapper roster. The
	// wrapper removes a dead session's record at adoption, so the roster cannot
	// answer for a reaped session; a session spawned headless and later opened
	// as a tab keeps a ledger row that says headless while its transcript's last
	// entrypoint says cli.
	CanResume(ctx context.Context, sessionID string) ResumeCheck
}

// HeadlessAnswerDeliveryOption customises the headless arm at construction.
type HeadlessAnswerDeliveryOption func(*headlessAnswerDelivery)

// WithHeadlessAnswerSignaller sets the helper that emits the ANSWERED signal
// after a card is delivered.
func WithHeadlessAnswerSignaller(
	signaller AnsweredSignaller,
) HeadlessAnswerDeliveryOption {
	return func(delivery *headlessAnswerDelivery) {
		delivery.signaller = signaller
	}
}

// SessionLedgerRowReader reads one spawn-ledger row by session id.
//
// ⚠️ It is the ONE source for the facts a resume needs that the wrapper roster
// does not hold: the mode the session was spawned in and the cwd it ran in.
// The wrapper removes a dead session's record at adoption, so the roster cannot
// answer for a reaped session.
//
//counterfeiter:generate -o ../mocks/session-ledger-row-reader.go --fake-name SessionLedgerRowReader . SessionLedgerRowReader
type SessionLedgerRowReader interface {
	// Get returns the row for sessionID. found is false when the store holds
	// none — a distinct answer from a read error.
	Get(ctx context.Context, sessionID string) (SessionLedgerEntry, bool, error)
}

// TranscriptEntrypointReader reads the entrypoint of a session's last
// transcript record.
//
//counterfeiter:generate -o ../mocks/transcript-entrypoint-reader.go --fake-name TranscriptEntrypointReader . TranscriptEntrypointReader
type TranscriptEntrypointReader interface {
	// LastEntrypoint returns the entrypoint recorded on the last transcript
	// record that carries one ("sdk-cli" or "cli"), or ok=false when the
	// transcript is absent, unreadable, or carries none.
	LastEntrypoint(sessionID string) (string, bool)
}

// WithHeadlessAnswerLedger sets the spawn ledger the arm reads the session's
// mode and cwd from.
func WithHeadlessAnswerLedger(ledger SessionLedgerRowReader) HeadlessAnswerDeliveryOption {
	return func(delivery *headlessAnswerDelivery) {
		delivery.ledger = ledger
	}
}

// WithHeadlessAnswerTranscripts sets the transcript reader the arm reads the
// session's last entrypoint from.
func WithHeadlessAnswerTranscripts(
	transcripts TranscriptEntrypointReader,
) HeadlessAnswerDeliveryOption {
	return func(delivery *headlessAnswerDelivery) {
		delivery.transcripts = transcripts
	}
}

// HeadlessWrapperDeliverer is the wrapper surface the headless arm needs.
//
// ⚠️ A permission card and a message card take DIFFERENT routes: a verdict must
// go through the park-answer route (`AnswerViaWrapper`), bound to the request it
// was decided for, while a prose answer is a user turn (`DeliverMessage`). The
// arm depends on both, so the interface carries both; a wrapper that offered
// only the turn route could not release a parked prompt at all.
type HeadlessWrapperDeliverer interface {
	WrapperMessageDeliverer
	// AnswerViaWrapper delivers an existing verdict to the parked request.
	//
	// message is the answer text a question park's deny carries; empty for a
	// permission park, whose answer is the verdict alone.
	AnswerViaWrapper(
		ctx context.Context,
		sessionID string,
		decision string,
		expectRequestID *string,
		message string,
	) (DeliveryVerdict, string)
	// AwaitRelease reports whether the wrapper has stopped reporting requestID as
	// the session's pending question, within the arm's delivery bound. An accepted
	// write is not a release: the answer must be observed to have closed the gate.
	AwaitRelease(ctx context.Context, sessionID string, requestID string) bool
	// Probe asks the wrapper what it holds for the session, so an UNBOUND card can
	// be bound at delivery. It is the one read this arm needs from the wrapper
	// beyond the answer route, and it exists because the creation-time bind is
	// best-effort and never retried — see `rebindGate`.
	Probe(ctx context.Context, sessionID string) (WrapperProbeState, *WrapperSession)
}

// NewHeadlessAnswerDelivery creates the headless delivery arm.
func NewHeadlessAnswerDelivery(
	store AttentionStore,
	wrapper HeadlessWrapperDeliverer,
	contexts AnswerContextResolver,
	now libtime.CurrentDateTimeGetter,
	options ...HeadlessAnswerDeliveryOption,
) HeadlessAnswerDeliverer {
	delivery := &headlessAnswerDelivery{
		store:      store,
		wrapper:    wrapper,
		contexts:   contexts,
		now:        now,
		outcomes:   map[ItemID]DeliveryOutcome{},
		attempts:   map[ItemID]int{},
		inFlight:   map[ItemID]bool{},
		retried:    map[ItemID]bool{},
		answeredAt: map[ItemID]*libtime.DateTime{},
		marked:     map[ItemID]bool{},
	}
	for _, option := range options {
		option(delivery)
	}
	return delivery
}

type headlessAnswerDelivery struct {
	store     AttentionStore
	wrapper   HeadlessWrapperDeliverer
	contexts  AnswerContextResolver
	now       libtime.CurrentDateTimeGetter
	signaller AnsweredSignaller
	// ledger is the spawn ledger the arm reads the session's mode and resume cwd
	// from. ⚠️ A nil ledger refuses a resume rather than falling back to the
	// provenance cwd; a live session never consults it.
	ledger SessionLedgerRowReader
	// transcripts reads the entrypoint of the session's last transcript record,
	// so a session later opened as a tab is not resumed as headless.
	transcripts TranscriptEntrypointReader
	// mu guards delivered, attempts and inFlight. ⚠️ ONE instance serves BOTH the
	// attention-watcher and the menu-answer job, which run concurrently on
	// `run.NewConcurrentRunner`; a concurrent map read/write is an unrecoverable
	// fatal error, so an unsynchronised map here crashes the controller.
	mu sync.Mutex
	// outcomes is the at-most-once guard AND the record of what this arm
	// established: the store's attempt record is the durable half, but a delivery
	// whose record write failed would be re-sent next cycle — a second instruction
	// to a worker that already acted. A failed outcome is terminal here too, so a
	// card is not retried forever; it is simply never reported as delivered.
	outcomes map[ItemID]DeliveryOutcome
	// attempts counts the retries logged for one card, for the "failing N cycles"
	// count the operator reads.
	attempts map[ItemID]int
	// inFlight marks a card a concurrent cycle already works on, so two racing
	// jobs deliver it once rather than twice.
	inFlight map[ItemID]bool
	// retried marks a card whose retry this arm has already written to the
	// trail, so the record is written once per card rather than once per cycle.
	//
	// ⚠️ The loop this bounds is the hot one: measured 2026-11-18, a card whose
	// wrapper kept answering 409 was retried ~1800 times in an hour. One durable
	// write per retry is the write amplification AttentionDeliveryRetryBackoff
	// exists to stop, so the first retry writes and the rest are log lines.
	retried map[ItemID]bool
	// answeredAt records the ANSWER each in-process outcome/attempt entry belongs
	// to. ⚠️ A NEW answer must reset them: `outcomes` is never otherwise cleared,
	// so without this a re-answered card would be terminal forever and its new
	// answer would never be sent.
	answeredAt map[ItemID]*libtime.DateTime
	// marked records that this arm already wrote the undeliverable marker for the
	// CURRENT answer past the bound, so the marker is written once rather than
	// every cycle. The arm keeps retrying — a live resumable session can still
	// receive the answer.
	marked map[ItemID]bool
}

// begin reserves a card for this cycle: terminal=true when it already reached a
// terminal outcome, reserved=false when another cycle holds it — a non-terminal
// skip, because the owning cycle still reports the outcome.
func (d *headlessAnswerDelivery) begin(item Item) (terminal bool, reserved bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resetForNewAnswerLocked(item)
	id := item.ItemID
	if _, settled := d.outcomes[id]; settled {
		return true, false
	}
	if d.inFlight[id] {
		return false, false
	}
	d.inFlight[id] = true
	return false, true
}

// resetForNewAnswerLocked clears this arm's per-answer state when the item carries
// a NEW answer — its answered_at differs from the one the state was built for.
// ⚠️ It is what makes a re-answered card deliverable again: without it `outcomes`
// stays terminal for the process and the new answer is never sent.
func (d *headlessAnswerDelivery) resetForNewAnswerLocked(item Item) {
	prev, seen := d.answeredAt[item.ItemID]
	if seen && sameAnsweredAt(prev, item.AnsweredAt) {
		return
	}
	delete(d.outcomes, item.ItemID)
	delete(d.attempts, item.ItemID)
	delete(d.retried, item.ItemID)
	delete(d.marked, item.ItemID)
	if item.AnsweredAt == nil {
		delete(d.answeredAt, item.ItemID)
		return
	}
	d.answeredAt[item.ItemID] = item.AnsweredAt
}

// sameAnsweredAt reports whether two answered-at pointers name the same instant,
// treating two nils as equal.
func sameAnsweredAt(a, b *libtime.DateTime) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Time().Equal(b.Time())
}

// result renders this arm's standing for one card.
func (d *headlessAnswerDelivery) result(id ItemID) HeadlessDeliveryResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	outcome, ok := d.outcomes[id]
	if !ok {
		return HeadlessDeliveryResult{}
	}
	return HeadlessDeliveryResult{Terminal: true, Outcome: outcome}
}

// release clears the in-flight mark for a card this cycle reserved.
func (d *headlessAnswerDelivery) release(id ItemID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.inFlight, id)
}

// CanResume reports whether this session can be resumed through the headless
// path, and when it cannot, why. Retry is set when the ledger could not be read
// — unknown, not missing — so the caller retries within the item's bound rather
// than refusing the answer for good.
//
// ⚠️ The ledger is the one source of truth for the mode: the wrapper removes a
// dead session's record at adoption, so the roster cannot answer for a reaped
// session. The transcript's last entrypoint must be `sdk-cli`: a session spawned
// headless and later opened as a tab keeps a ledger row that says headless
// while its last run was a tab (`cli`), and that tab's refusal must stay. An
// unknown entrypoint (absent or unreadable transcript) refuses rather than
// guessing.
func (d *headlessAnswerDelivery) CanResume(
	ctx context.Context,
	sessionID string,
) ResumeCheck {
	if sessionID == "" {
		return ResumeCheck{Reason: "the session id is empty"}
	}
	if d.wrapper == nil {
		return ResumeCheck{Reason: "no wrapper configured"}
	}
	row, ledgerReason, retry := d.ledgerRow(ctx, sessionID)
	if ledgerReason != "" {
		return ResumeCheck{Retry: retry, Reason: ledgerReason}
	}
	mode := strings.TrimSpace(row.Mode)
	if !strings.EqualFold(mode, "headless") {
		if mode == "" {
			return ResumeCheck{Reason: "the session-ledger record carries no mode"}
		}
		return ResumeCheck{Reason: "the session-ledger record says mode " + mode + ", not headless"}
	}
	if d.transcripts == nil {
		return ResumeCheck{Reason: "the transcript reader is not configured"}
	}
	entrypoint, ok := d.transcripts.LastEntrypoint(sessionID)
	if !ok {
		return ResumeCheck{Reason: "the session transcript is unreadable or carries no entrypoint"}
	}
	if !strings.EqualFold(strings.TrimSpace(entrypoint), "sdk-cli") {
		return ResumeCheck{Reason: "the transcript's last entrypoint is not sdk-cli"}
	}
	return ResumeCheck{OK: true}
}

// ledgerRow returns the session's spawn-ledger row, or a reason naming why it
// could not be read and whether the failure is worth retrying (a read error is
// unknown, not missing).
func (d *headlessAnswerDelivery) ledgerRow(
	ctx context.Context,
	sessionID string,
) (SessionLedgerEntry, string, bool) {
	if d.ledger == nil {
		return SessionLedgerEntry{}, "the session ledger is not configured", false
	}
	row, found, err := d.ledger.Get(ctx, sessionID)
	if err != nil {
		return SessionLedgerEntry{}, "the session-ledger record could not be read", true
	}
	if !found {
		return SessionLedgerEntry{}, "no session-ledger record for this session", false
	}
	return row, "", false
}

// resumeCwd resolves the directory a resume starts in from the spawn-ledger
// row. It is called only when the wrapper must actually resume the session, so
// a live session never consults the ledger.
func (d *headlessAnswerDelivery) resumeCwd(
	ctx context.Context,
	sessionID string,
) ResumeCwdResult {
	row, ledgerReason, retry := d.ledgerRow(ctx, sessionID)
	if ledgerReason != "" {
		verdict := DeliveryRefuse
		if retry {
			verdict = DeliveryRetry
		}
		return ResumeCwdResult{Verdict: verdict, Reason: ledgerReason}
	}
	cwd := strings.TrimSpace(row.Cwd)
	if cwd == "" {
		return ResumeCwdResult{
			Verdict: DeliveryRefuse,
			Reason:  "the session-ledger record carries no cwd",
		}
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return ResumeCwdResult{
			Verdict: DeliveryRefuse,
			Reason:  "the spawn directory no longer exists",
		}
	}
	return ResumeCwdResult{Cwd: cwd, Verdict: DeliveryOK}
}

// DeliverHeadless attempts one delivery, retrying until delivered once or the
// item's own deadline passes.
func (d *headlessAnswerDelivery) DeliverHeadless(
	ctx context.Context,
	item Item,
) HeadlessDeliveryResult {
	if ctx.Err() != nil {
		// The cycle was cancelled before it could act — a shutdown, or a runner
		// draining. The card stays pending: nothing was attempted, so nothing may
		// be recorded, and the next cycle owns it.
		return HeadlessDeliveryResult{}
	}
	terminal, reserved := d.begin(item)
	if terminal {
		return d.result(item.ItemID)
	}
	if !reserved {
		// A concurrent cycle owns this card. Not terminal — that cycle still has
		// to report the outcome — so this cycle reports "not done" and moves on.
		return HeadlessDeliveryResult{}
	}
	defer d.release(item.ItemID)
	// Resolved once, before any settle: the target is the session the wrapper is
	// keyed by, and a record written after the attempt must name the session the
	// arm actually typed into rather than one re-derived later.
	targetSession, targetOK := deliverySessionID(ctx, item)
	if d.expired(item) {
		d.settle(ctx, item, FailedOutcome,
			"answer expired before it could be delivered ("+d.attemptsOf(item)+")", targetSession)
		return d.result(item.ItemID)
	}
	if d.wrapper == nil {
		// Nothing can deliver on this host. Left pending rather than failed: an
		// unconfigured wrapper is a configuration defect the item's deadline
		// bounds, and recording `failed` here would report a delivery attempt
		// that never happened.
		if d.retry(ctx, item, "no wrapper configured", targetSession) {
			return d.result(item.ItemID)
		}
		return HeadlessDeliveryResult{}
	}
	sessionID, ok := targetSession, targetOK
	if !ok {
		d.settle(ctx, item, FailedOutcome,
			"no wrapper-keyable session id for item "+string(item.ItemID), "")
		return d.result(item.ItemID)
	}
	if item.AnswerMechanism == PermissionAnswerMechanism {
		return d.deliverPermission(ctx, item, sessionID)
	}
	answerContext := AnswerContext{}
	if d.contexts != nil {
		answerContext = d.contexts.AnswerContext(ctx, item)
	}
	text, ok := AnswerTurnText(ctx, item, answerContext)
	if !ok {
		d.settle(ctx, item, FailedOutcome, "the card carries no answer to deliver", sessionID)
		return d.result(item.ItemID)
	}
	// ⚠️ The resume cwd is resolved lazily, only when the wrapper must actually
	// resume the session (the message route answered 404/410): a live session
	// delivers as before and never consults the ledger, so a missing row, a
	// missing cwd or a removed spawn directory cannot block a live delivery.
	verdict, reason := d.wrapper.DeliverMessage(ctx, sessionID, func() ResumeCwdResult {
		return d.resumeCwd(ctx, sessionID)
	}, text)
	switch verdict {
	case DeliveryOK:
		d.settle(ctx, item, DeliveredOutcome, reason, sessionID)
		return d.result(item.ItemID)
	case DeliveryRefuse:
		d.settle(ctx, item, FailedOutcome, reason, sessionID)
		return d.result(item.ItemID)
	default:
		if d.retry(ctx, item, reason, sessionID) {
			return d.result(item.ItemID)
		}
		return HeadlessDeliveryResult{}
	}
}

// deliverPermission releases a parked permission prompt through the wrapper's
// park-answer route.
//
// ⚠️ The verdict must NOT be rendered as a turn. A `/message` write is a user
// message to a child blocked in its permission tool call: the child queues it,
// the park stays open, and the gate auto-denies at its own timeout while the
// card reads answered. The park is released only by an answer naming the
// request, which is what `AnswerViaWrapper` posts.
//
// ⚠️ Two identifiers are load-bearing and neither may be guessed. `item.RequestID`
// is the gate the card was created for — it is passed as `expectRequestID`, so a
// wrapper now holding a DIFFERENT question refuses the answer instead of landing
// it on a gate the operator never saw. `item.Decision` is the verdict; an empty
// or unrecognised one is a failed delivery, never a default.
func (d *headlessAnswerDelivery) deliverPermission(
	ctx context.Context,
	item Item,
	sessionID string,
) HeadlessDeliveryResult {
	if !AvailableDecisions.Contains(item.Decision) {
		d.settle(ctx, item, FailedOutcome,
			"the card carries no permission verdict (decision "+item.Decision.String()+")",
			sessionID)
		return d.result(item.ItemID)
	}
	gate := strings.TrimSpace(item.RequestID)
	if gate == "" {
		// ⚠️ ORDER IS LOAD-BEARING, and it is why an acceptance is read before a
		// rebind. A durable acceptance names the gate this answer ALREADY landed
		// on, and the confirm branch below must resume exactly that one. Rebinding
		// first would compare the acceptance against a freshly derived park, miss
		// the match, and post a SECOND answer to a different gate — the double
		// delivery the acceptance record exists to prevent.
		gate = d.acceptedGate(ctx, item)
	}
	if gate == "" {
		// ⚠️ The bind runs ONCE, when the card is created, by probing the
		// wrapper's pending question. A card whose park was not registered at
		// that instant is left unbound forever — measured 2026-12-09, 11 of 263
		// permission cards (4.2%) carried no request_id, and their
		// `created_at − asked_at` median was 76 s against 2 s for bound cards:
		// late ingest consumes the event after the park is already gone, and a
		// registration race does the same at 0–3 s. An unbound card is not just
		// unfindable by request id, it is UNDELIVERABLE — so re-derive the bind
		// here with the SAME windowed rule the creation-time bind uses.
		gate = d.rebindGate(ctx, item, sessionID)
	}
	if gate == "" {
		// Fail closed. Without the gate id the answer cannot be bound to the
		// request it was decided for, and delivering it to whatever is parked now
		// is the exact mis-delivery this arm exists to prevent.
		d.settle(ctx, item, FailedOutcome,
			"the card carries no gate request id, so the answer cannot be bound to its request",
			sessionID)
		return d.result(item.ItemID)
	}
	// ⚠️ Never re-post an answer the wrapper already accepted. The acceptance is
	// durable (RecordAcceptance), so it survives a restart; without this check
	// the next cycle re-sends, the wrapper answers `request already answered`
	// (409), and the client's permanent-refusal mapping settles a delivered
	// verdict as failed. Only the CONFIRMATION is resumed.
	if d.acceptedGate(ctx, item) == gate {
		if d.wrapper.AwaitRelease(ctx, sessionID, gate) {
			d.settle(ctx, item, DeliveredOutcome,
				"release confirmed after an earlier acceptance", sessionID)
			return d.result(item.ItemID)
		}
		if d.retry(ctx, item, "answer accepted earlier, release still not confirmed", sessionID) {
			return d.result(item.ItemID)
		}
		return HeadlessDeliveryResult{}
	}
	message, ok := questionParkMessage(item)
	if !ok {
		d.settle(ctx, item, FailedOutcome,
			"the question card carries no answer text to send as the park's deny message",
			sessionID)
		return d.result(item.ItemID)
	}
	verdict, reason := d.wrapper.AnswerViaWrapper(
		ctx, sessionID, item.Decision.String(), &gate, message,
	)
	switch verdict {
	case DeliveryOK:
		// ⚠️ An accepted write is NOT a release. The wrapper records the answer
		// against the request; the card settles only once the wrapper stops
		// reporting that request as the session's pending question.
		//
		// The acceptance is recorded BEFORE the confirmation, so a cycle that
		// dies between the two — or a controller restart — resumes confirming
		// instead of re-posting. A failed acceptance write is logged, not fatal:
		// the answer has already landed, and re-posting it next cycle is the
		// worse outcome, so the in-process retry guard still holds this cycle.
		if _, err := d.store.RecordAcceptance(
			ctx, item.ItemID, attentionWatcherCarrier, gate, reason, sessionID,
		); err != nil {
			glog.Warningf(
				"job=attention-watcher action=acceptance_record_error item=%s error=%v",
				item.ItemID, err,
			)
		}
		if d.wrapper.AwaitRelease(ctx, sessionID, gate) {
			d.settle(ctx, item, DeliveredOutcome, reason, sessionID)
			return d.result(item.ItemID)
		}
		d.retry(ctx, item, "answer accepted, release not confirmed: "+reason, sessionID)
		return HeadlessDeliveryResult{}
	case DeliveryRefuse:
		// ⚠️ A tier refusal is not a failed delivery. The wrapper's answer route
		// refuses an operator-tier park by design, and the operator's own board
		// answer reaches that park through the wrapper's BOARD arm instead — that
		// arm carries no tier guard, because the operator is the one actor entitled
		// to settle the gate. Recording `failed` here marks the card dead while the
		// operator channel can still settle it, and it is what made a held card read
		// as an answer no carrier ever carried in the 2026-12-08 measurement.
		// `held` is the honest outcome: nothing went wrong, and this arm is not the
		// one that carries it. The card stays open for the board arm.
		if isTierRefusal(reason) {
			d.settle(
				ctx, item, HeldOutcome,
				reason+" — the wrapper's board arm owns an operator-tier park", sessionID,
			)
			return d.result(item.ItemID)
		}
		d.settle(ctx, item, FailedOutcome, reason, sessionID)
		return d.result(item.ItemID)
	case DeliveryResolved:
		// The gate is gone before the answer landed — nothing to release and
		// nothing went wrong. Recorded as held, so the card is not reported as a
		// delivered answer no worker ever consumed.
		//
		// ⚠️ `DeliveryResolved` only proves the wrapper holds no pending question;
		// it does NOT prove this card's answer reached the worker — the gate can
		// vanish via timeout auto-deny or another decision (measured 2026-12-17 on
		// item 46a10ea7…: the auto-mode classifier accepted the tool at
		// 17:38:13.405Z, 29 s before the store answer landed at 17:38:42.263Z).
		// Recording `delivered` here would suppress the question-ended close's
		// `failed` record for a lost answer (fleet-manager ruling 2026-12-18:
		// restrict `delivered` to provable delivery).
		d.settle(ctx, item, HeldOutcome, reason, sessionID)
		return d.result(item.ItemID)
	default:
		if d.retry(ctx, item, reason, sessionID) {
			return d.result(item.ItemID)
		}
		return HeadlessDeliveryResult{}
	}
}

// rebindGate re-derives the park a card was created for, for a card the
// creation-time bind left unbound.
//
// ⚠️ It applies the SAME two predicates the creation-time bind uses
// (`gateToolNameMatches`, `gateAskTimeMatches`), so a late bind cannot land an
// answer on a park the creation-time rule would have refused: the tool name must
// agree with the card's payload, and the park's registration time must sit inside
// `[asked − gateAskSkew, asked + gateAskLag]`. Everything else returns "" and the
// caller fails closed exactly as before.
//
// It is safe on a card whose park was answered and replaced: the replacement's
// `RequestedAt` is far outside this card's ask window, so it is refused.
func (d *headlessAnswerDelivery) rebindGate(
	ctx context.Context,
	item Item,
	sessionID string,
) string {
	if d.wrapper == nil || item.AskedAt == nil || sessionID == "" {
		return ""
	}
	state, session := d.wrapper.Probe(ctx, sessionID)
	if state != WrapperProbeOK || session == nil || session.Question == nil {
		return ""
	}
	question := session.Question
	if question.RequestID == "" {
		return ""
	}
	if item.QuestionID != "" && question.ToolUseID != "" &&
		item.QuestionID != question.ToolUseID {
		return ""
	}
	// ⚠️ The card's own kind and the park's kind must AGREE: a question card
	// must never bind to a permission park (the colon-less permission join
	// would accept it) and a permission card must never bind to a question park
	// (the empty-question-text branch would accept it).
	if isQuestionPark(question) != isQuestionCardItem(item) {
		return ""
	}
	// ⚠️ A question park's card payload carries the `AskUserQuestion: ` prefix the
	// permission-tier classifier reads, then the question text (cut at
	// eventIngestPayloadLimit), so the join must strip the prefix and be the
	// question-aware one the creation-time bind uses — the permission tool-name
	// guard would reject every question text containing ": " and bind the rest on
	// ask-time alone.
	if isQuestionPark(question) {
		detail, cut := questionCardDetail(string(item.Payload))
		if !gateQuestionDetailMatches(detail, question, cut) {
			return ""
		}
	} else if !gateToolNameMatches(string(item.Payload), question.ToolName) {
		return ""
	}
	if !gateAskTimeMatches(float64(item.AskedAt.Time().Unix()), question.RequestedAt) {
		return ""
	}
	return question.RequestID
}

// acceptedGate returns the request id an earlier cycle got accepted for this
// card, or "" when the answer has not been accepted yet.
//
// ⚠️ It reads the DURABLE record, never the in-process map: the map is empty
// after a restart, and the whole point of the acceptance is that the answer must
// not be posted twice across one.
func (d *headlessAnswerDelivery) acceptedGate(ctx context.Context, item Item) string {
	if d.store == nil {
		return ""
	}
	report, err := d.store.Delivery(ctx, item.ItemID)
	if err != nil || report == nil || report.Accepted == nil {
		return ""
	}
	return report.Accepted.RequestID
}

// expired reports whether the producer's own deadline has passed. An absent
// deadline never expires — the schema's default — so a card with no `expires_at`
// is retried for as long as the board holds it.
func (d *headlessAnswerDelivery) expired(item Item) bool {
	if item.ExpiresAt == nil || d.now == nil {
		return false
	}
	return !d.now.Now().Time().Before(item.ExpiresAt.Time())
}

// settle records the card's terminal outcome and stops further cycles.
func (d *headlessAnswerDelivery) settle(
	ctx context.Context,
	item Item,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) {
	d.mu.Lock()
	d.outcomes[item.ItemID] = outcome
	attempts := d.attempts[item.ItemID]
	d.mu.Unlock()
	glog.V(2).Infof(
		"job=attention-watcher action=headless item=%s verdict=%s attempts=%d reason=%q",
		item.ItemID,
		outcome,
		attempts,
		reason,
	)
	if _, err := d.store.RecordAttemptWithReason(
		ctx,
		item.ItemID,
		attentionWatcherCarrier,
		outcome,
		reason,
		targetSession,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=headless_attempt_error item=%s outcome=%s error=%v",
			item.ItemID,
			outcome,
			err,
		)
	}
	d.noteReason(ctx, item, reason)
	// Signal only for a delivered card, and only after the delivered outcome is
	// on record. Failed and held outcomes never signal.
	if outcome == DeliveredOutcome && d.signaller != nil {
		if sessionID, ok := deliverySessionID(ctx, item); ok {
			d.signaller.Signal(ctx, sessionID, item)
		}
	}
}

// retry logs a cycle that delivered nothing, records that this arm looked, and
// leaves the answer pending.
//
// ⚠️ The record is the durable half and the log line is the transient one. A
// retry used to write NOTHING, so a card an arm had tried and failed to carry
// closed reading `never_attempted` — *no arm ever looked* — and the lost-answer
// counter counted it. Measured 2026-11-18: four of the fourteen retry losses in
// the counter's 12.7 h window were this arm answering 409 for a pane-less
// session, one of them ~1800 times in an hour.
//
// ⚠️ The outcome is `retried`, not `failed`: a 409 or a busy composer has not
// failed yet, and the answer is still pending for the next cycle. The record is
// written once per card — see `retried` — because this loop has no backoff of its
// own.
func (d *headlessAnswerDelivery) retry(
	ctx context.Context,
	item Item,
	reason string,
	targetSession string,
) bool {
	d.mu.Lock()
	d.attempts[item.ItemID]++
	attempts := d.attempts[item.ItemID]
	record := !d.retried[item.ItemID]
	if record {
		d.retried[item.ItemID] = true
	}
	d.mu.Unlock()
	glog.V(2).Infof(
		"job=attention-watcher action=headless_retry item=%s session=%s attempts=%d reason=%q",
		item.ItemID,
		shortID(string(item.ProducerID)),
		attempts,
		reason,
	)
	// ⚠️ THE BOUND IS A TIME FLOOR, not a cycle count. Once the answer outlives
	// AttentionDeliveryBound the operator is TOLD (the undeliverable marker), but
	// the arm only STOPS when the session is PROVEN GONE (a resume 404/410). A
	// resumable session keeps retrying at the watcher's spacing and a live session
	// still gets the answer — the 2 s menu loop stops on the marker, not on a
	// permanent terminal.
	if item.AnsweredAt != nil &&
		!d.now.Now().Time().Before(item.AnsweredAt.Time().Add(AttentionDeliveryBound)) {
		if isSessionGoneReason(reason) {
			d.settleUndeliverable(ctx, item, reason, targetSession)
			return true
		}
		d.markLostOnce(ctx, item, reason, targetSession)
		return false
	}
	if !record {
		return false
	}
	if _, err := d.store.RecordAttempt(
		ctx,
		item.ItemID,
		attentionWatcherCarrier,
		RetriedOutcome,
		targetSession,
	); err != nil {
		// ⚠️ Cleared on failure so the next cycle writes it: a record that never
		// landed leaves the card reading `never_attempted`, which is the whole
		// defect this write exists to remove.
		d.mu.Lock()
		delete(d.retried, item.ItemID)
		d.mu.Unlock()
		glog.Warningf(
			"job=attention-watcher action=headless_retry_record_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
	d.noteReason(ctx, item, reason)
	return false
}

// settleUndeliverable records the answer as LOST under the undeliverable carrier
// and marks the card terminal for this arm.
//
// ⚠️ It is the attempt cap's terminal write: the one point where a retry that
// never resolves is given up on and the operator is told, with the arm's reason
// carried onto the record so the card says WHY rather than a bare marker.
func (d *headlessAnswerDelivery) settleUndeliverable(
	ctx context.Context,
	item Item,
	reason string,
	targetSession string,
) {
	// ⚠️ An ACCEPTED answer is not lost: the wrapper holds it and only the release
	// confirmation is outstanding. Never overwrite an acceptance with `failed`.
	if d.acceptedGate(ctx, item) != "" {
		return
	}
	d.mu.Lock()
	d.outcomes[item.ItemID] = FailedOutcome
	attempts := d.attempts[item.ItemID]
	d.mu.Unlock()
	glog.V(2).Infof(
		"job=attention-watcher action=headless_undeliverable item=%s attempts=%d reason=%q",
		item.ItemID,
		attempts,
		reason,
	)
	if _, err := d.store.RecordAttemptWithReason(
		ctx,
		item.ItemID,
		attentionWatcherUndeliverableCarrier,
		FailedOutcome,
		reason,
		targetSession,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=headless_undeliverable_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
	d.noteReason(ctx, item, reason)
}

// tierRefusalReason is what `AnswerViaWrapper` returns for the wrapper's 403: its
// permission-tier guard refusing a park this route may not settle.
const tierRefusalReason = "wrapper refused the answer (tier)"

// isTierRefusal reports whether the wrapper refused this answer on TIER rather
// than on anything this arm can fix.
//
// ⚠️ It matters because the two refusals need opposite outcomes. A tier refusal
// is permanent for THIS route and says the operator channel owns the park, so it
// is recorded `held` and the card stays open; every other refusal is a failure
// this arm reports.
func isTierRefusal(reason string) bool {
	return strings.Contains(reason, tierRefusalReason)
}

// isSessionGoneReason reports whether the arm's own reason PROVES the session is
// gone — a resume answered 404 (not found) or 410 (exited). Any other non-2xx
// (a 5xx, a spawn-cap refusal, a session mid-turn) is transient.
func isSessionGoneReason(reason string) bool {
	return strings.Contains(reason, "resume refused with 404") ||
		strings.Contains(reason, "resume refused with 410")
}

// markLostOnce writes the undeliverable marker ONCE per answer when the answer
// outlived the bound but the session is NOT proven gone. The operator sees the
// loss; the arm keeps retrying, so a live session still receives the answer.
func (d *headlessAnswerDelivery) markLostOnce(
	ctx context.Context,
	item Item,
	reason string,
	targetSession string,
) {
	d.mu.Lock()
	marked := d.marked[item.ItemID]
	d.marked[item.ItemID] = true
	d.mu.Unlock()
	if marked {
		return
	}
	if _, err := d.store.RecordAttemptWithReason(
		ctx,
		item.ItemID,
		attentionWatcherUndeliverableCarrier,
		FailedOutcome,
		reason,
		targetSession,
	); err != nil {
		// Cleared on failure so a later cycle writes it: a terminal state with no
		// marker on record would show the loss nowhere.
		d.mu.Lock()
		delete(d.marked, item.ItemID)
		d.mu.Unlock()
		glog.Warningf(
			"job=attention-watcher action=headless_undeliverable_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return
	}
	d.noteReason(ctx, item, reason)
}

// noteReason records the arm's own explanation on the attempt-count record,
// which the delivery report falls back to.
//
// ⚠️ It runs on EVERY retry, not once per card: the reason changes as the arm
// learns more (a busy composer, then a tier refusal), and the operator should
// read the latest one. It is a single small write, unlike the attempt record,
// which is why the reason lives here rather than there.
func (d *headlessAnswerDelivery) noteReason(ctx context.Context, item Item, reason string) {
	if reason == "" || d.store == nil {
		return
	}
	if err := d.store.NoteAttemptReason(ctx, item.ItemID, reason); err != nil {
		glog.Warningf(
			"job=attention-watcher action=reason_note_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
}

// attemptsOf renders the retry count for an expiry reason.
func (d *headlessAnswerDelivery) attemptsOf(item Item) string {
	d.mu.Lock()
	attempts := d.attempts[item.ItemID]
	d.mu.Unlock()
	return "after " + strconv.Itoa(attempts) + " attempts"
}

// deliverySessionID returns the id the wrapper is keyed by.
//
// ⚠️ LIVENESS FIRST, producer fallback — the same resolution as claude-wrapper's
// `subjectSessionID` (`pkg/board.go`), which is what `deliver` uses and what the
// delivery-attempt record names. The order is load-bearing, not stylistic: on a
// relayed card a manager posts for a worker, `producer_id` names the RELAYER and
// `liveness_ref` names the WORKER who asked, so a producer-first resolution
// delivers the answer into the relayer's conversation.
//
// ⚠️ This was producer-first, with the rationale that an `owner:` ref names an
// owner rather than the asking session. That rationale is superseded: `owner:` is
// a legal liveness marker precisely because it names a session, and the wrapper
// already resolves it first. Leaving this arm producer-first made the recorded
// target depend on which arm wrote the attempt — one card could carry two
// different `target_session` values, which makes a misroute reading
// uninterpretable (measured 2026-12-01 on item 02671ace…).
func deliverySessionID(ctx context.Context, item Item) (string, bool) {
	if sessionID, ok := itemSessionID(ctx, item); ok && isUUID(sessionID) {
		return sessionID, true
	}
	producer := strings.TrimPrefix(string(item.ProducerID), "session:")
	if isUUID(producer) {
		return producer, true
	}
	return "", false
}

// AnswerTurnText renders the turn that carries an operator's or a manager's answer into a
// pane-less session.
//
// The turn must stand on its own: the session has just ended a turn and has no
// memory of the card, so the question it answered is carried back with the
// answer. The closing command is appended only when the task name resolved —
// `/vault-cli:work-on-task ""` would name no task, and a resume with no prompt
// is a no-op, so the answer itself is what makes the turn non-empty.
func AnswerTurnText(ctx context.Context, item Item, answerContext AnswerContext) (string, bool) {
	answers := answerLines(item)
	if len(answers) == 0 {
		return "", false
	}
	var builder strings.Builder
	if IsManagerAnswered(item) {
		// A manager's answer opens in its own voice and never says the operator
		// answered: a worker treats an operator answer as an operator release.
		builder.WriteString(ManagerAnswerText(strings.Join(answers, "; ")))
		builder.WriteString(
			"\nA manager session answered your card on the attention board — not the operator.\n",
		)
	} else {
		builder.WriteString("The operator answered on the attention board.\n")
	}
	builder.WriteString("\nQuestion: ")
	builder.WriteString(strings.TrimSpace(string(item.Payload)))
	builder.WriteString("\n")
	if itemContext := strings.TrimSpace(string(item.Context)); itemContext != "" {
		builder.WriteString("\nContext: ")
		builder.WriteString(itemContext)
		builder.WriteString("\n")
	}
	if options := menuOptionLines(item); len(options) > 0 {
		builder.WriteString("\nOptions offered:\n")
		for _, option := range options {
			builder.WriteString(option)
			builder.WriteString("\n")
		}
	}
	builder.WriteString("\nAnswer:\n")
	for _, answer := range answers {
		builder.WriteString("- ")
		builder.WriteString(answer)
		builder.WriteString("\n")
	}
	if task := strings.TrimSpace(answerContext.TaskName); task != "" {
		builder.WriteString("\nThen continue the task: /vault-cli:work-on-task ")
		builder.WriteString(shellQuote(task))
		builder.WriteString("\n")
	}
	return builder.String(), true
}

// shellQuote wraps a value in single quotes for a shell, escaping each embedded
// single quote as the close-quote, escaped-quote, reopen-quote sequence.
//
// ⚠️ The task name comes from a vault page any worker can write, and vault task
// names routinely carry apostrophes. Unquoted, the shell ends the argument at the
// apostrophe and a quote in a name arrives as syntax. Single quotes also suppress
// every expansion, which is why the escaping is not the double-quoted form.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// answerLines renders the answer content the card carries, or an empty list
// when there is nothing to deliver.
func answerLines(item Item) []string {
	lines := make([]string, 0, len(item.Answers)+1)
	if item.Decision != "" {
		lines = append(lines, string(item.Decision))
	}
	if line, ok := answerLine(item.Answer); ok {
		lines = append(lines, line)
	}
	for _, answer := range item.Answers {
		line, ok := answerLine(&answer.Answer)
		if !ok {
			continue
		}
		if answer.Question != "" {
			line = answer.Question + ": " + line
		}
		lines = append(lines, line)
	}
	return lines
}

// questionParkMessage returns the `message` a question park's deny carries.
//
// ⚠️ The wrapper's answer route refuses a bare deny on a question park
// (QuestionSelectionRefusal), so the answer text must travel with the verdict.
// Every answer shape the item can hold is rendered — a text or option answer in
// `Answer` (including an option's `Values`), the per-question `Answers` of a
// multi-question card, and a `skip` — and a question card with no renderable
// message returns ok=false, so the caller fails closed instead of posting a
// bare deny. A permission card carries no answer text: its message is empty and
// the call shape is unchanged.
func questionParkMessage(item Item) (string, bool) {
	if !isQuestionCardItem(item) {
		return "", true
	}
	if message, ok := questionAnswerMessage(item); ok {
		return message, true
	}
	// A bare `deny` with no answer text is what the board's permission control
	// sends when the operator answers a question card there. The wrapper refuses
	// an empty deny on a question park, so carry the refusal as text instead of
	// dropping the operator's answer.
	if item.Decision == DenyDecision {
		return questionDenyFallbackMessage, true
	}
	return "", false
}

// questionDenyFallbackMessage is the deny message a question card carries when
// the answerer gave no label — the operator board's permission control.
const questionDenyFallbackMessage = "denied on the attention board"

// isQuestionCardItem reports whether the stored item is an AskUserQuestion card
// published as a permission card: the pick class plus the AskUserQuestion tool
// name on a permission item. A permission card that merely claims the tool name
// is not a question card and keeps its permission verdict path.
func isQuestionCardItem(item Item) bool {
	return item.AnswerMechanism == PermissionAnswerMechanism &&
		item.InterruptClass == PickInterruptClass &&
		item.AskTool == AskUserQuestionTool
}

// questionAnswerMessage renders the answer content a question park's deny
// carries as `message`, covering every answer shape the item can hold: a single
// Answer (text, option with Values, skip) and the per-question Answers of a
// multi-question card. False means there is nothing to send — a nil, hidden or
// empty answer — so the caller fails closed instead of posting a bare deny.
func questionAnswerMessage(item Item) (string, bool) {
	lines := make([]string, 0, len(item.Answers)+1)
	if line, ok := answerLine(item.Answer); ok {
		lines = append(lines, line)
	}
	for _, answer := range item.Answers {
		line, ok := answerLine(&answer.Answer)
		if !ok {
			continue
		}
		if answer.Question != "" {
			line = answer.Question + ": " + line
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "", false
	}
	return strings.Join(lines, "; "), true
}

// answerLine renders one answer, or false when it carries no content.
//
// A `hidden` answer renders nothing on purpose: it means the operator answered
// the question elsewhere and only wanted the card off the board, so delivering
// it would assert an answer nobody gave here.
func answerLine(answer *Answer) (string, bool) {
	if answer == nil {
		return "", false
	}
	switch answer.Kind {
	case SkipAnswerKind:
		return "skipped", true
	case OptionAnswerKind:
		if len(answer.Values) > 0 {
			return strings.Join(answer.Values, ", "), true
		}
	case HiddenAnswerKind:
		return "", false
	}
	if value := strings.TrimSpace(answer.Value); value != "" {
		return value, true
	}
	return "", false
}

// menuOptionLines renders each question unit's offered options, so the answer's
// label can be read against the choices it was picked from.
//
// ⚠️ It reads the item's own options, NOT MenuQuestionsOf. The menu-arm predicate
// answers "is a menu open in a pane", which is false for a closer card — but a
// closer's choices are still the choices the answer was picked from, and a
// headless worker reads them in the same message. Keying this on the arm
// predicate would silently drop the "Options offered" block for every closer.
func menuOptionLines(item Item) []string {
	units := item.Questions
	if len(units) == 0 {
		if len(item.Options) == 0 {
			return nil
		}
		units = Questions{{Options: item.Options}}
	}
	lines := make([]string, 0, len(units))
	for _, question := range units {
		if len(question.Options) == 0 {
			continue
		}
		lines = append(lines, "- "+questionName(question.Tab)+": "+
			strings.Join(optionLabels(question.Options), " / "))
	}
	return lines
}

// Compile-time guards.
var (
	_ HeadlessAnswerDeliverer = (*headlessAnswerDelivery)(nil)
	_ AnswerContextResolver   = (*provenanceAnswerContext)(nil)
)
