// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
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
	// It returns true when the card is TERMINAL for this arm — delivered, failed
	// for good, or expired — and false when the answer is still pending, which
	// is what makes the next watcher cycle retry it.
	DeliverHeadless(ctx context.Context, item Item) bool

	// CanResume reports whether the wrapper holds a record for this session AND
	// that record says the session ran headless.
	//
	// ⚠️ This is the ONLY question the pane carrier cannot answer for a reaped
	// session: the session registry's record is deleted on exit, so `Entrypoint`
	// is gone, while the wrapper keeps its record (which is why a delivery can
	// tell 404 from 410). A caller routing a gone session's answer must ask this
	// before handing it over, so a dead TAB session keeps its refusal.
	CanResume(ctx context.Context, sessionID string) bool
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

// NewHeadlessAnswerDelivery creates the headless delivery arm.
func NewHeadlessAnswerDelivery(
	store AttentionStore,
	wrapper WrapperMessageDeliverer,
	contexts AnswerContextResolver,
	now libtime.CurrentDateTimeGetter,
	options ...HeadlessAnswerDeliveryOption,
) HeadlessAnswerDeliverer {
	delivery := &headlessAnswerDelivery{
		store:     store,
		wrapper:   wrapper,
		contexts:  contexts,
		now:       now,
		delivered: map[ItemID]bool{},
		attempts:  map[ItemID]int{},
		inFlight:  map[ItemID]bool{},
		retried:   map[ItemID]bool{},
	}
	for _, option := range options {
		option(delivery)
	}
	return delivery
}

type headlessAnswerDelivery struct {
	store     AttentionStore
	wrapper   WrapperMessageDeliverer
	contexts  AnswerContextResolver
	now       libtime.CurrentDateTimeGetter
	signaller AnsweredSignaller
	// mu guards delivered, attempts and inFlight. ⚠️ ONE instance serves BOTH the
	// attention-watcher and the menu-answer job, which run concurrently on
	// `run.NewConcurrentRunner`; a concurrent map read/write is an unrecoverable
	// fatal error, so an unsynchronised map here crashes the controller.
	mu sync.Mutex
	// delivered is the at-most-once guard: the store's `delivered` attempt record
	// is the durable half, but a delivery whose record write failed would be
	// re-sent next cycle — a second instruction to a worker that already acted.
	delivered map[ItemID]bool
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
}

// begin reserves a card for this cycle: terminal=true when it is already
// settled, reserved=false when another cycle holds it — a non-terminal skip,
// because the owning cycle still reports the outcome.
func (d *headlessAnswerDelivery) begin(id ItemID) (terminal bool, reserved bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.delivered[id] {
		return true, false
	}
	if d.inFlight[id] {
		return false, false
	}
	d.inFlight[id] = true
	return false, true
}

// release clears the in-flight mark for a card this cycle reserved.
func (d *headlessAnswerDelivery) release(id ItemID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.inFlight, id)
}

// CanResume reports whether the wrapper holds this session and says it ran
// headless. An unreadable record reports false, so it refuses rather than
// resuming something it could not identify.
func (d *headlessAnswerDelivery) CanResume(ctx context.Context, sessionID string) bool {
	if d.wrapper == nil || sessionID == "" {
		return false
	}
	mode, ok := d.wrapper.SessionMode(ctx, sessionID)
	return ok && strings.EqualFold(strings.TrimSpace(mode), "headless")
}

// DeliverHeadless attempts one delivery, retrying until delivered once or the
// item's own deadline passes.
func (d *headlessAnswerDelivery) DeliverHeadless(ctx context.Context, item Item) bool {
	if ctx.Err() != nil {
		// The cycle was cancelled before it could act — a shutdown, or a runner
		// draining. The card stays pending: nothing was attempted, so nothing may
		// be recorded, and the next cycle owns it.
		return false
	}
	terminal, reserved := d.begin(item.ItemID)
	if terminal {
		return true
	}
	if !reserved {
		// A concurrent cycle owns this card. Not terminal — that cycle still has
		// to report the outcome — so this cycle reports "not done" and moves on.
		return false
	}
	defer d.release(item.ItemID)
	// Resolved once, before any settle: the target is the session the wrapper is
	// keyed by, and a record written after the attempt must name the session the
	// arm actually typed into rather than one re-derived later.
	targetSession, targetOK := deliverySessionID(ctx, item)
	if d.expired(item) {
		d.settle(ctx, item, FailedOutcome,
			"answer expired before it could be delivered ("+d.attemptsOf(item)+")", targetSession)
		return true
	}
	if d.wrapper == nil {
		// Nothing can deliver on this host. Left pending rather than failed: an
		// unconfigured wrapper is a configuration defect the item's deadline
		// bounds, and recording `failed` here would report a delivery attempt
		// that never happened.
		d.retry(ctx, item, "no wrapper configured", targetSession)
		return false
	}
	sessionID, ok := targetSession, targetOK
	if !ok {
		d.settle(ctx, item, FailedOutcome,
			"no wrapper-keyable session id for item "+string(item.ItemID), "")
		return true
	}
	answerContext := AnswerContext{}
	if d.contexts != nil {
		answerContext = d.contexts.AnswerContext(ctx, item)
	}
	text, ok := AnswerTurnText(ctx, item, answerContext)
	if !ok {
		d.settle(ctx, item, FailedOutcome, "the card carries no answer to deliver", sessionID)
		return true
	}
	verdict, reason := d.wrapper.DeliverMessage(ctx, sessionID, answerContext.Cwd, text)
	switch verdict {
	case DeliveryOK:
		d.settle(ctx, item, DeliveredOutcome, reason, sessionID)
		return true
	case DeliveryRefuse:
		d.settle(ctx, item, FailedOutcome, reason, sessionID)
		return true
	default:
		d.retry(ctx, item, reason, sessionID)
		return false
	}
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
	d.delivered[item.ItemID] = true
	attempts := d.attempts[item.ItemID]
	d.mu.Unlock()
	glog.V(2).Infof(
		"job=attention-watcher action=headless item=%s verdict=%s attempts=%d reason=%q",
		item.ItemID,
		outcome,
		attempts,
		reason,
	)
	if _, err := d.store.RecordAttempt(
		ctx,
		item.ItemID,
		attentionWatcherCarrier,
		outcome,
		targetSession,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=headless_attempt_error item=%s outcome=%s error=%v",
			item.ItemID,
			outcome,
			err,
		)
	}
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
) {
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
	if !record {
		return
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
	if options := menuOptionLines(ctx, item); len(options) > 0 {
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
func menuOptionLines(ctx context.Context, item Item) []string {
	questions, ok := MenuQuestionsOf(ctx, item)
	if !ok {
		return nil
	}
	lines := make([]string, 0, len(questions))
	for _, question := range questions {
		if len(question.Labels) == 0 {
			continue
		}
		lines = append(lines, "- "+questionName(question.Tab)+": "+
			strings.Join(question.Labels, " / "))
	}
	return lines
}

// Compile-time guards.
var (
	_ HeadlessAnswerDeliverer = (*headlessAnswerDelivery)(nil)
	_ AnswerContextResolver   = (*provenanceAnswerContext)(nil)
)
