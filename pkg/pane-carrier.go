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
	"syscall"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// DeliveryVerdict is what one delivery attempt concluded.
//
// ⚠️ `ok` and `retry` are NOT interchangeable and the difference is load
// bearing. The caller records `ok` as `delivered` and drops the entry, so a
// false `ok` means the answer is never retried while its gate stays open — and
// the card, already `answered` in the store, is swept closed 60 min later with
// the worker still waiting (measured 2026-10-14: 372 such lines).
type DeliveryVerdict string

const (
	// DeliveryOK means the answer reached the session.
	DeliveryOK DeliveryVerdict = "ok"
	// DeliveryRetry means nothing was delivered and nothing failed — try again.
	DeliveryRetry DeliveryVerdict = "retry"
	// DeliveryRefuse means the answer cannot be delivered.
	DeliveryRefuse DeliveryVerdict = "refuse"
	// DeliveryNoPane means the session is live but pane-less by construction,
	// so nothing was attempted and nothing failed.
	DeliveryNoPane DeliveryVerdict = "no-pane"
	// DeliveryResolved means the gate was already gone — nothing to deliver.
	DeliveryResolved DeliveryVerdict = "resolved"
	// DeliveryBusy means another delivery is typing into the session right now.
	// Nothing was typed and nothing about this delivery changed, so a caller
	// keeps the message, spends no allowance, and tries again.
	DeliveryBusy DeliveryVerdict = "busy"
)

// deliverPrefix opens a carried board answer. A session's own rule accepts a
// board delivery only when it names the card, which is why the store id travels
// WITH the answer.
const deliverPrefix = "Operator answer, via attention board:"

// noPaneReasonPrefix opens the reason the pane carrier writes when no pane's
// tty matches the session's. The watcher keys on it (recoverableBlocker and
// parkIsNoPaneBlocker), so producer and consumers share this one literal.
const noPaneReasonPrefix = "no pane on "

// transcriptLagBytes is how far the transcript must have moved past a typing's
// byte mark before an empty composer counts as proof the copy was SWALLOWED
// rather than merely not yet flushed.
//
// ⚠️ The harness appends asynchronously: measured 2026-10-19, a turn that
// started at 21:41:27Z was still absent from the file at the 21:42:36Z retry,
// and re-typing there delivered a duplicate 2m17s later.
const transcriptLagBytes = 65536

// Defaults for the submit loop. They are fields on the carrier rather than
// package constants so a spec can drive the loop without real sleeps.
const (
	defaultSubmitPollInterval = 250 * time.Millisecond
	defaultSubmitWaitPolls    = 12 // up to 3 s for the typed text to be drawn
	defaultSubmitAttempts     = 3
	// defaultEnterSettle is how long the carrier waits after an unconfirmed Enter
	// before it even considers pressing another.
	//
	// ⚠️ An accepted Enter can take longer than the draw poll to clear the
	// composer and to reach the transcript. Re-pressing on a stale read submits a
	// second time; waiting first turns that race into a no-op.
	defaultEnterSettle = 1 * time.Second
	// defaultStrandedEnterRetryWait is how long a stranded line waits after an
	// Enter before a retry may press one more — the Enter may have been swallowed.
	defaultStrandedEnterRetryWait = 5 * time.Second
	// maxStrandedEnters is the fixed upper limit of Enters for one stranded line
	// across retries; past it the carrier waits for the transcript.
	maxStrandedEnters = 3
)

// PaneDelivery is one answer being carried into a session's pane.
//
// ⚠️ It is mutated in place, never copied. `TypeIntoPane` records the pending
// line and its byte mark on the entry it is given; on a copy those markers are
// written and thrown away, and every retry re-types.
type PaneDelivery struct {
	// SessionID is the session the answer belongs to.
	SessionID string
	// Pane is the recorded pane id. ⚠️ It is a LEASE, not an identifier — it is
	// frozen at post time and WezTerm recycles ids, so ownership is re-proved at
	// delivery rather than trusted.
	Pane int
	// StoreItemID is the store id the answer must name.
	StoreItemID string
	// AnswerMechanism is the item's answer mechanism, carried so the no-pane
	// verdict can tell a permission gate (which resolves when its turn ends)
	// from a question (whose answer is genuinely undelivered).
	AnswerMechanism AnswerMechanism
	// InboxItemID is the session inbox's item for this delivery, or "".
	InboxItemID string
	// PendingLine is the exact line already typed into the pane, or "".
	PendingLine string
	// PendingAt is the transcript byte mark taken before that line was typed.
	PendingAt int64
	// HasPendingAt reports whether PendingAt is meaningful.
	HasPendingAt bool
	// PendingAtSessionID is the session whose transcript file PendingAt was read
	// from. A byte mark belongs to one file: when the session continued in a new
	// id after the mark, the mark stays on the old file and is never applied to
	// the new one.
	PendingAtSessionID string
	// PendingAtTime is when the byte mark was taken (the intent's RecordedAt when
	// restored from the durable store). It bounds the lag wait when the session
	// continued since the mark.
	PendingAtTime time.Time
	// PendingEnterSent records that an Enter was sent for PendingLine — across
	// every submit call, not only the current attempt loop. A marker restored
	// from the durable store takes the stored `enter_sent` flag: "typed" and
	// "Enter sent" are kept apart, so a line typed before a restart whose Enter
	// was never sent is still submitted.
	PendingEnterSent bool
	// PendingEnterCount is how many Enters were sent for PendingLine — the
	// bounded retry limit for a swallowed Enter.
	PendingEnterCount int
	// PendingEnterAt is when the last Enter was sent for PendingLine.
	PendingEnterAt time.Time
	// PendingEnterProven records that THIS process typed PendingLine and an Enter
	// guard then observed a live, readable composer that did NOT hold the line or
	// any prefix of it — so the line was provably never submitted, and the
	// pending marker may be cleared and the answer retried instead of ending as
	// sent_unrecorded.
	//
	// ⚠️ It stays false when an Enter was ever sent (PendingEnterSent), when the
	// composer was unreadable or stale (not drawn at the bottom), when the draw
	// wait timed out, or when a marker was restored from the durable store: there
	// the line may have been submitted, so clearing the marker could duplicate
	// the answer.
	PendingEnterProven bool
	// IgnoreSubmitIntent reports that the arm's reconciliation already recorded
	// this delivery's persisted submit intent as NOT DELIVERED, so the carrier
	// must not restore it as a pending marker: the resend proceeds even when
	// clearing the stored intent failed.
	IgnoreSubmitIntent bool
	// BoundText is the answer text the delivery clock was started for.
	BoundText string
	// Answerer is whose answer the text is. A manager's answer is typed in its
	// own voice — ManagerAnswerPrefix, never the operator's deliverPrefix — so
	// the worker is never told the operator answered when a manager did. Empty
	// renders as the operator's, as every delivery before this field did.
	Answerer Answerer
	// AnswerStamp is the card's own `answered_at`, rendered into the line.
	//
	// ⚠️ It is what makes a RE-DELIVERY distinguishable from a new answer at
	// the point it arrives. The stamp belongs to the ANSWER, not to the
	// delivery, so two arrivals of one answer carry an identical stamp while a
	// genuinely new answer carries a new one — a session can tell the repeat
	// from a fresh verdict without re-polling the card.
	//
	// Measured 2026-11-19 on card 982bdcf8…: one answer, answered at 16:19:12,
	// arrived three times (16:24:24, 16:34:31, 16:55:03) and nothing in the
	// text distinguished them.
	//
	// Empty renders no stamp, as every delivery before this field did.
	AnswerStamp string
	// AnswerID is the immutable identity of the answer generation this delivery
	// carries, so a transport or receipt can name the decision without relying
	// on the rendered timestamp. Empty for a pre-change answer.
	AnswerID AnswerID
	// PriorAttempt reports whether a durable delivery record says an arm already
	// looked at this answer (status retrying or failed — never
	// never_attempted / pre_trail_unknown, which mean no arm has looked).
	//
	// ⚠️ It widens the fresh-entry transcript search. When the in-process
	// PendingLine marker is gone — the controller restarted between the typing
	// and the retry — the copy the previous process typed may sit further back
	// than the reader's narrow tail, so a tail-only miss re-typed an answer that
	// had already landed (measured 2026-11-24: one answer, 07:14:52 and
	// 07:19:55, ~1.75 MB apart, the second on a fresh process). With it set the
	// guard scans the wide tail before deciding to type again. A card no arm has
	// touched leaves it false, so the common first-delivery check stays cheap.
	PriorAttempt bool
}

// PaneCarrier types an answer into a session's pane and proves it landed.
//
// ⚠️ It is the one arm that actually carries a board answer INTO a session for
// a tab session, which no server holds. The store-polling arms only settle a
// park they hold, so for the common case this is the only arm that ever
// delivers anything.
type PaneCarrier interface {
	// TypeIntoPane types the answer and submits it, returning the verdict and a
	// human-readable reason.
	//
	// bare=True sends `text` as the line itself — no prefix, no store id. The
	// compact trio needs it: a line beginning "Operator answer, …" does not
	// start with "/", so the session reads it as prose and never dispatches the
	// command inside it.
	TypeIntoPane(
		ctx context.Context,
		delivery *PaneDelivery,
		text string,
		bare bool,
	) (DeliveryVerdict, string)
}

// DeliveryAnswerGuard re-reads the card directly before a keystroke, so an
// answer that no longer waits for delivery — already delivered (by the typed
// route, the Stop-hook pointer poll, or another arm), withdrawn, or superseded
// by a newer answer — is never pressed into the session.
//
// ⚠️ It is an optional interface: a carrier without one keeps its old path.
//
//counterfeiter:generate -o ../mocks/delivery-answer-guard.go --fake-name DeliveryAnswerGuard . DeliveryAnswerGuard
type DeliveryAnswerGuard interface {
	// DeliveryAnswerStillWaiting reports whether the delivery's answer
	// generation is still the card's waiting answer. A read failure answers
	// false (fail closed).
	DeliveryAnswerStillWaiting(ctx context.Context, delivery *PaneDelivery) bool
}

// PaneComposerObserver reads a delivery's target composer without typing.
//
// ⚠️ It is an optional interface on the carrier: the submit-intent reconcile
// uses it as the second proof once its transcript-lag wait has expired — an
// idle session writes no transcript, so the lag window never closes on its own.
// A carrier that does not implement it leaves the composer unprovable and the
// reconcile ends the attempt with a visible reason instead of waiting.
type PaneComposerObserver interface {
	ObserveDeliveryComposer(
		ctx context.Context,
		delivery *PaneDelivery,
	) (ComposerObservation, bool)
}

// PaneLocator resolves the pane a delivery must go to.
//
// It is a separate interface because two arms need the resolution and only one
// of them types prose: the menu arm sends keystrokes, so it cannot go through
// TypeIntoPane, but it must still share the lease re-proof rather than guess at
// which pane a recycled id now names.
type PaneLocator interface {
	// Locate returns the verdict, the resolved pane id, and a reason.
	Locate(ctx context.Context, delivery *PaneDelivery) (DeliveryVerdict, int, string)
	// AcquireTyping takes the session's typing turn, shared with TypeIntoPane.
	// It reports false while another delivery holds it. A caller that writes keys
	// itself holds the turn until its last key is sent.
	AcquireTyping(ctx context.Context, sessionID string) (release func(), ok bool)
}

// ObserveDeliveryComposer resolves the delivery's target and reads its composer
// without typing: the pane route first, then the dtach socket route. It reports
// ok=false when neither the pane nor a dtach screen could be read, so the caller
// treats the composer as unprovable rather than guessing.
func (c *paneCarrier) ObserveDeliveryComposer(
	ctx context.Context,
	delivery *PaneDelivery,
) (ComposerObservation, bool) {
	verdict, pane, why := c.resolveDeliveryPane(ctx, delivery)
	if verdict == DeliveryOK {
		obs := c.writer.ObserveComposer(ctx, pane)
		// ⚠️ An unreadable/unknown composer is NOT ok: returning ok=true would
		// hand the caller Live=false, which reads as a running turn and waits
		// silently instead of ending with a visible reason.
		return obs, obs.State != ComposerUnknown
	}
	if socket, ok, failed := c.dtachFallbackSocket(
		ctx, verdict, why, delivery.SessionID,
	); ok && !failed {
		return c.dtachComposer(ctx, delivery.SessionID, socket)
	}
	return ComposerObservation{State: ComposerUnknown}, false
}

// Locate exposes the carrier's pane resolution to arms that type keys rather
// than prose.
func (c *paneCarrier) Locate(
	ctx context.Context,
	delivery *PaneDelivery,
) (DeliveryVerdict, int, string) {
	return c.resolveDeliveryPane(ctx, delivery)
}

// SessionPane reports which pane holds a session's terminal, through the same
// wrapper session→pane resolver delivery uses for dtach-wrapped sessions. The
// delivery arm's park release check reads it to tell a live-but-detached dtach
// session from one whose pane resolves again.
func (c *paneCarrier) SessionPane(
	ctx context.Context,
	sessionID string,
) SessionPaneResult {
	return c.writer.SessionPane(ctx, sessionID)
}

// AcquireTyping implements PaneLocator over the carrier's own typing turns.
//
// ⚠️ The turn is keyed on the newest session id of the asker's continuation
// chain: the old id and the new id of a continued session type into the same
// pane, so they must share one turn. A chain that could not be followed
// unambiguously keeps the session's own id — an unclear chain never merges two
// conversations into one turn.
func (c *paneCarrier) AcquireTyping(_ context.Context, sessionID string) (func(), bool) {
	return c.typing.tryAcquire(c.typingKey(sessionID))
}

// typingKey is the session id the per-session typing turn is keyed on: the
// newest id of the asker's continuation chain on a clear chain, the session's
// own id otherwise.
func (c *paneCarrier) typingKey(sessionID string) string {
	key, _ := c.continuationLockKey(sessionID)
	return key
}

// Continuation follows a session that was continued under new ids. ids is the whole
// chain, sessionID first. current is the id the conversation goes on under: a session
// that was used again after its continuation is current itself. clear is false when
// the chain could not be read completely.
func (c *paneCarrier) Continuation(sessionID string) (ids []string, current string, clear bool) {
	chains, ok := c.transcripts.(continuationChainReader)
	ends, endsOK := c.transcripts.(continuationEndReader)
	if !ok || !endsOK {
		return []string{sessionID}, sessionID, true
	}
	chain := chains.ContinuationChain(sessionID)
	current = sessionID
	for _, segment := range chain.Segments {
		if len(ids) > 0 && current == ids[len(ids)-1] &&
			ends.ContinuationEndsAt(current, segment.SessionID) {
			current = segment.SessionID
		}
		ids = append(ids, segment.SessionID)
	}
	return ids, current, chain.Clear
}

// continuationLockKey resolves the session id the typing turn and the parked
// redirect share: the newest id of the session's continuation chain on a clear
// chain, the session's own id otherwise. clear is false when the chain could
// not be followed unambiguously — the parked redirect then refuses, and the
// typing turn keeps the session's own id, so nothing is typed.
func (c *paneCarrier) continuationLockKey(sessionID string) (key string, clear bool) {
	reader, ok := c.transcripts.(continuationChainReader)
	if !ok {
		return sessionID, false
	}
	chain := reader.ContinuationChain(sessionID)
	if !chain.Clear || len(chain.Segments) == 0 {
		return sessionID, false
	}
	return chain.Segments[len(chain.Segments)-1].SessionID, true
}

// PaneCarrierAndLocator is what NewPaneCarrier returns: the prose carrier plus
// the pane resolution the menu arm needs.
//
// ⚠️ The combined type exists so a caller wiring both arms can pass the same
// value to NewPaneCarrier's consumer and to NewMenuAnswerJob's locator. Without
// it the locator would only be reachable by a type assertion on the unexported
// concrete type.
type PaneCarrierAndLocator interface {
	PaneCarrier
	PaneLocator
}

// NewPaneCarrier creates the carrier the delivery arm uses.
//
// intents persists the line+offset a delivery typed, BEFORE the Enter, so a
// restart reads it instead of losing the in-process pending marker to a crash.
// Nil is tolerated: a carrier without it behaves exactly as before this field
// existed (no durable submit-intent), which is only correct for tests.
func NewPaneCarrier(
	writer PaneTextWriter,
	transcripts TranscriptReader,
	intents SubmitIntentStore,
	typedLines PaneTypedLineStore,
) TabCarrier {
	return &paneCarrier{
		writer:             writer,
		transcripts:        transcripts,
		intents:            intents,
		typedLines:         typedLines,
		submitPollInterval: defaultSubmitPollInterval,
		submitWaitPolls:    defaultSubmitWaitPolls,
		submitAttempts:     defaultSubmitAttempts,
		enterSettle:        defaultEnterSettle,
		ttyLookupSyncWait:  defaultTTYLookupSyncWait,
		ttyLookupBound:     ttyLookupBound,
	}
}

type paneCarrier struct {
	writer      PaneTextWriter
	transcripts TranscriptReader
	// intents is the durable submit-intent store. Nil disables the durable marker
	// (tests only); production always sets it.
	intents SubmitIntentStore
	// The submit loop is field-driven so a spec can set every interval to zero.
	submitPollInterval time.Duration
	submitWaitPolls    int
	submitAttempts     int
	// enterSettle is the pause before a repeat Enter; see defaultEnterSettle.
	enterSettle time.Duration
	// typed is the last line the carrier typed into each pane; see typedLine.
	typedMu sync.Mutex
	typed   map[int]typedLine
	// typedLines persists that map so a restart recognises a stranded draft as
	// its own. Nil is tolerated (tests only): the carrier then behaves exactly
	// as before this field existed.
	typedLines PaneTypedLineStore
	// typing admits one delivery at a time per session.
	typing sessionTypingLocks
	// typedRestored reports that the durable records have been loaded once.
	typedRestored bool
	// ttyLookupMu guards the retry lookup state below.
	ttyLookupMu sync.Mutex
	// ttyResults holds a result a background lookup proved until the next
	// delivery attempt consumes it, so a caller that missed the run's first
	// answer still gets it. Consumed once, so a stale tty is never reused past
	// the attempt that earned it.
	ttyResults map[string]ttyLookupResult
	// ttyRuns tracks the single-flight background lookup per session.
	ttyRuns map[string]*ttyLookupRun
	// ttyLookupSyncWait is how long a delivery attempt waits for the first
	// lookup attempt before returning a retry verdict. Zero means unset and
	// falls back to defaultTTYLookupSyncWait; a negative value waits no time.
	ttyLookupSyncWait time.Duration
	// ttyLookupBound bounds the whole retry loop (3 attempts, 2 s each).
	ttyLookupBound time.Duration
	// answerGuard re-reads the card right before an Enter; nil keeps the old path.
	answerGuard DeliveryAnswerGuard
	// now is the carrier's clock seam; nil uses time.Now.
	now func() time.Time
	// strandedEnterRetryWait is how long after an Enter a retry waits before it
	// may press one more; zero uses defaultStrandedEnterRetryWait.
	strandedEnterRetryWait time.Duration
}

// currentTime returns the carrier's clock (the wall clock unless a spec injected
// one).
func (c *paneCarrier) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	clock := libtime.NewCurrentDateTime()
	return clock.Now().Time()
}

// strandedEnterWait returns how long after an Enter a retry waits before it may
// press one more.
func (c *paneCarrier) strandedEnterWait() time.Duration {
	if c.strandedEnterRetryWait > 0 {
		return c.strandedEnterRetryWait
	}
	return defaultStrandedEnterRetryWait
}

// SetAnswerGuard installs the guard the carrier re-reads right before every
// Enter. Wired by the delivery arm, which holds the store.
func (c *paneCarrier) SetAnswerGuard(guard DeliveryAnswerGuard) {
	c.answerGuard = guard
}

// deliveryAnswerStillWaiting re-reads the card through the optional guard. A
// carrier with no guard (tests, a host without the store) keeps the old path.
func (c *paneCarrier) deliveryAnswerStillWaiting(
	ctx context.Context,
	delivery *PaneDelivery,
) bool {
	if c.answerGuard == nil {
		return true
	}
	return c.answerGuard.DeliveryAnswerStillWaiting(ctx, delivery)
}

// submitAnswerStillWaiting is the answer guard's gate for one Enter: a BARE
// line is not an answer (a manager wake for one item, a compact-trio command, a
// gate record) even when it names an item id, so it is always allowed.
func (c *paneCarrier) submitAnswerStillWaiting(
	ctx context.Context,
	delivery *PaneDelivery,
	bare bool,
) bool {
	return bare || c.deliveryAnswerStillWaiting(ctx, delivery)
}

// ttyLookupResult is one completed terminal lookup.
type ttyLookupResult struct {
	tty   string
	state SessionTTYState
}

// ttyLookupRun is one single-flight background lookup. first receives attempt
// one's outcome so the delivery attempt can use a fast answer without waiting
// for the whole retry loop.
type ttyLookupRun struct {
	first chan ttyLookupResult
}

const (
	// ttyLookupAttempts is how many times a failed terminal lookup is retried.
	ttyLookupAttempts = 3
	// ttyLookupBound bounds the whole retry loop: 3 attempts at the 2 s `ps`
	// timeout each.
	ttyLookupBound = 6 * time.Second
	// defaultTTYLookupSyncWait is how long a delivery attempt waits for the
	// first lookup attempt before yielding a retry verdict. A normal `ps` takes
	// milliseconds; a slow one must not hold up other cards.
	defaultTTYLookupSyncWait = 250 * time.Millisecond
)

// TypeIntoPane types the answer and submits it.
//
// ⚠️ Text and Enter go in SEPARATE sends, and Enter only once the text is drawn.
// Sent as one burst the TUI swallowed the `\r` and left the answer sitting
// unsubmitted in the composer (measured 2026-09-29, pane 88) — and a recheck on
// a fixed sleep read the composer before the text had rendered, saw it empty,
// and never retried.
//
// ⚠️ AT MOST ONE COPY of `line` per card, ever. This function is re-invoked on
// every poll for an entry the caller kept as `retry`, and the composer cannot
// tell a submitted turn from a swallowed one — so a retry that re-typed was
// delivered twice (measured 2026-10-18: card `b175095e`, two turns 24 min
// apart). `PendingLine` is the persisted proof that this exact line already
// went into this pane.
func (c *paneCarrier) TypeIntoPane(
	ctx context.Context,
	delivery *PaneDelivery,
	text string,
	bare bool,
) (DeliveryVerdict, string) {
	// ⚠️ Taken before anything reads or changes the delivery: a busy session
	// leaves the caller's entry exactly as it was. The turn is keyed on the
	// newest id of the asker's continuation chain, so the old id and the new id
	// of a continued session share it.
	release, ok := c.AcquireTyping(ctx, delivery.SessionID)
	if !ok {
		glog.V(2).Infof(
			"carrier=type-into-pane item=%s session=%s verdict=%s",
			delivery.StoreItemID, shortID(delivery.SessionID), DeliveryBusy,
		)
		return DeliveryBusy, "another delivery is typing into session " +
			shortID(delivery.SessionID) + " — no keystroke sent"
	}
	defer release()
	// Load the durable per-pane records once, so a restart recognises a draft an
	// earlier process typed into this pane. A failure is logged and retried on
	// the next turn; it never blocks the delivery.
	c.ensureTypedRestored(ctx)
	verdict, reason := c.typeIntoPane(ctx, delivery, text, bare)
	// ⚠️ A confirmed delivery clears the durable intent: the line landed, so a
	// later answer must not inherit it. Only on `ok` — a retry/uncertain keeps the
	// intent, which is exactly what stops the next attempt re-typing.
	if verdict == DeliveryOK {
		c.clearSubmitIntent(ctx, delivery)
	}
	// ⚠️ Instrumentation for the residual-permission-timeout attribution: a
	// non-ok attempt records the session's entrypoint and tty, so the
	// `undeliverable` shape — a pane-path retry on a session whose registry
	// record names a headless `sdk-cli` entrypoint but whose pid still resolves
	// to a tty (a stale/recycled pid) — is visible in the log rather than
	// inferred after the fact from a store whose session record is deleted on
	// exit. Logged only on a non-ok verdict: a delivered answer needs no
	// diagnosis, and reading the tty costs a `ps` exec.
	if verdict != DeliveryOK && glog.V(2) {
		entry, _ := c.writer.SessionEntry(ctx, delivery.SessionID)
		dtach, terminal := c.DeliveryTarget(ctx, delivery.SessionID, verdict)
		glog.V(2).Infof(
			"carrier=type-into-pane item=%s session=%s entrypoint=%q tty=%q dtach=%t terminal=%q verdict=%s reason=%q",
			delivery.StoreItemID, shortID(delivery.SessionID), entry.Entrypoint,
			c.writer.SessionTTY(ctx, delivery.SessionID), dtach, terminal, verdict, reason,
		)
	}
	return verdict, reason
}

// typeIntoPane is the un-instrumented delivery attempt TypeIntoPane wraps.
func (c *paneCarrier) typeIntoPane(
	ctx context.Context,
	delivery *PaneDelivery,
	text string,
	bare bool,
) (DeliveryVerdict, string) {
	// A bare send is one command of the compact trio, not the card's answer:
	// resetting on it would restart the clock every time the trio advanced.
	if !bare {
		c.resetBoundForAnswer(delivery, text)
	}
	// ⚠️ Restore the DURABLE submit-intent before anything reads PendingLine. A
	// restart dropped the in-process marker; without this the carrier re-types a
	// line the previous process may already have submitted (SC11).
	c.restoreSubmitIntent(ctx, delivery)
	verdict, pane, why := c.resolveDeliveryPane(ctx, delivery)
	if verdict != DeliveryOK {
		socket, ok, lookupFailed := c.dtachFallbackSocket(
			ctx, verdict, why, delivery.SessionID,
		)
		if lookupFailed {
			return DeliveryRetry, "dtach socket lookup failed for session " +
				shortID(delivery.SessionID) + " — retrying"
		}
		if ok {
			return c.typeIntoDtach(ctx, delivery, socket, text, bare)
		}
		return verdict, why
	}
	line := c.renderLine(delivery, text, bare)
	c.restoreTypedMarker(delivery, pane, line)
	// ⚠️ The composer already holds this delivery's line: SUBMIT it, never retype.
	//
	// Two provenances are accepted:
	//   - the in-process pending marker matches this line (works for bare sends
	//     too — the wake job restores it);
	//   - the marker was LOST to a restart, and the draft is byte-exactly the
	//     card's rendered line, which carries the item id and stamp. That
	//     provenance is card-specific, so it is accepted for a board answer only:
	//     a BARE line has no card id, and a bare line with no marker is never
	//     submitted;
	//   - the carrier's own per-pane record says it typed exactly this line into
	//     this pane for this session (a wake line builds a fresh delivery every
	//     pass, so it has no marker to match).
	if c.holdsLine(delivery, line, delivery.since()) {
		delivery.clearPending()
		return DeliveryOK, "already delivered to pane " + strconv.Itoa(pane) + " (transcript)"
	}
	obs := c.writer.ObserveComposer(ctx, pane)
	if obs, verdict, why = c.paneRecoverEarlier(ctx, delivery, pane, line, obs); verdict != "" {
		return verdict, why
	}
	if obs.State == ComposerBusy && obs.Live && composerHoldsLine(obs, line) {
		byMarker := delivery.PendingLine == line
		if byMarker || !bare || c.typedHere(pane, delivery.SessionID, line) {
			// Keep the marker set: a later attempt must never type this line again.
			delivery.PendingLine = line
			if !delivery.HasPendingAt {
				mark := c.transcriptMark(delivery.SessionID)
				delivery.PendingAt = 0
				delivery.HasPendingAt = true
				delivery.PendingAtSessionID = mark.SessionID
				delivery.PendingAtTime = c.currentTime()
			}
			return c.submit(ctx, delivery, pane, line, bare)
		}
	}
	if verdict, why := c.retypeGuard(ctx, delivery, pane, line, bare); verdict != "" {
		return verdict, why
	}
	return c.send(ctx, delivery, pane, line, bare)
}

// resetBoundForAnswer starts a fresh delivery bound when the card's answer text
// changed, so a DIFFERENT answer never inherits the old answer's expired clock.
func (c *paneCarrier) resetBoundForAnswer(delivery *PaneDelivery, text string) {
	if delivery.BoundText == text {
		return
	}
	delivery.BoundText = text
}

// renderLine builds the exact line to type.
func (c *paneCarrier) renderLine(delivery *PaneDelivery, text string, bare bool) string {
	return renderBoardAnswerLine(delivery, text, bare)
}

// renderBoardAnswerLine builds the exact line a carrier types for a delivery.
// It is a package function so the store's question-ended close can check the
// transcript for the same rendered line without a carrier.
func renderBoardAnswerLine(delivery *PaneDelivery, text string, bare bool) string {
	if bare {
		return strings.NewReplacer("\r", " ", "\n", " ").Replace(text)
	}
	line := deliverPrefix + " " + text + " " + delivery.marker()
	if delivery.Answerer == ManagerAnswerer {
		line = ManagerAnswerText(text) + " " + delivery.marker()
	}
	return strings.NewReplacer("\r", " ", "\n", " / ").Replace(line)
}

// marker renders the trailing `[<item-id> @ <answered-at>]` the line carries.
//
// The item id is load-bearing on its own — a session's own rule accepts a board
// delivery only when it names the card — and the stamp is additive, so a card
// whose answer carries no timestamp still renders the id exactly as before.
func (d *PaneDelivery) marker() string {
	if d.AnswerStamp == "" {
		return "[" + d.StoreItemID + "]"
	}
	return "[" + d.StoreItemID + " @ " + d.AnswerStamp + "]"
}

// retypeGuard is the at-most-once check. It returns a non-empty verdict when the
// caller must NOT type again, and "" when typing is safe.
func (c *paneCarrier) retypeGuard(
	ctx context.Context,
	delivery *PaneDelivery,
	pane int,
	line string,
	bare bool,
) (DeliveryVerdict, string) {
	pending := delivery.PendingLine
	if pending != "" && pending != line {
		// A DIFFERENT answer for the same card wins over the stale marker.
		pending = ""
		delivery.PendingLine = ""
		delivery.HasPendingAt = false
	}
	if pending == "" {
		// ⚠️ Check the transcript BEFORE typing even with no marker. A delivery
		// arm that rebuilds its entry every cycle (the in-process job does) has
		// no persisted `PendingLine`, so a lost attempt record would otherwise
		// re-type a copy the session already received. The rendered line carries
		// the card's store id, so a match is card-specific. Bare trio commands
		// are exempt: re-sending one is legitimate and the trio owns its own
		// ordering.
		//
		// ⚠️ With a prior attempt (a restart dropped the in-process marker) the
		// search is the WIDE tail, not the narrow one: the copy may sit further
		// back than the narrow tail on a busy transcript. Without it a restart
		// re-typed a delivery that had already landed (measured 2026-11-24).
		var since *int64
		if delivery.PriorAttempt {
			zero := int64(0)
			since = &zero
		}
		if !bare && c.holdsLine(delivery, line, since) {
			return DeliveryOK, "already delivered to pane " + strconv.Itoa(pane) + " (transcript)"
		}
		state := c.writer.ObserveComposer(ctx, pane)
		if verdict, why := composerGuard(pane, state, ""); verdict != "" {
			return verdict, why
		}
		return "", ""
	}
	if c.holdsLine(delivery, pending, delivery.since()) {
		delivery.clearPending()
		return DeliveryOK, "already delivered to pane " + strconv.Itoa(pane) + " (transcript)"
	}
	state := c.writer.ObserveComposer(ctx, pane)
	if verdict, why := composerGuard(pane, state, pending); verdict != "" {
		return verdict, why
	}
	// The composer no longer holds the line and the transcript does not show it.
	//
	// ⚠️ For a board answer this is UNCERTAIN, never a licence to type again. The
	// Enter may have been accepted with the transcript still flushing, and
	// PendingLine is the only record of what was typed — a second copy is worse
	// than a late confirmation. Bare sends (manager wakes, the compact trio) keep
	// the retype path: their delivery has no transcript proof at all.
	if !bare {
		// ⚠️ A line this process typed and never sent an Enter for was never
		// submitted: its absence from the transcript proves non-delivery, so the
		// marker is cleared and the next attempt types it again instead of the
		// answer ending as sent_unrecorded.
		if delivery.PendingEnterProven && !delivery.PendingEnterSent {
			delivery.clearPending()
			// ⚠️ The line was typed once: before typing it again, the next
			// attempt must search the WHOLE transcript (PriorAttempt → wide tail),
			// not only the narrow tail, because a lagging transcript could still
			// reveal the line and a retype would duplicate it.
			delivery.PriorAttempt = true
			c.clearSubmitIntent(ctx, delivery)
			c.forgetTyped(ctx, pane, line)
			return DeliveryRetry, "pane " + strconv.Itoa(pane) +
				" no longer holds the typed line and the transcript does not show it — " +
				"no Enter sent"
		}
		return DeliveryRetry, "pane " + strconv.Itoa(pane) +
			" no longer holds the typed line and the transcript does not show it — " +
			"delivery uncertain"
	}
	if c.transcriptBehind(delivery) {
		return DeliveryRetry, "pane " + strconv.Itoa(pane) +
			" composer empty; transcript still behind — waiting"
	}
	if c.markMoved(delivery) {
		// Past the bound: the session continued after the typed line and the
		// continued transcript does not show it. Drop the per-pane record so the
		// next answer goes through; the marker stays, so this line is never typed
		// again.
		c.forgetTyped(ctx, pane, line)
		return DeliveryRetry, "pane " + strconv.Itoa(pane) +
			" the session continued after the typed line and the continued transcript " +
			"does not show it — delivery uncertain"
	}
	delivery.clearPending()
	return "", ""
}

// composerGuard decides whether a keystroke may be sent into the pane, given the
// observation taken immediately before it.
//
// ownLine is the line this delivery already typed, or "" when nothing has been
// typed yet. A composer holding exactly ownLine is the carrier's own leftover; any
// other text belongs to a human and is never typed over or submitted.
func composerGuard(
	pane int,
	obs ComposerObservation,
	ownLine string,
) (DeliveryVerdict, string) {
	n := strconv.Itoa(pane)
	switch obs.State {
	case ComposerUnknown:
		return DeliveryRetry, "pane " + n + " composer is unreadable"
	case ComposerDialog:
		return DeliveryRetry, "pane " + n + " shows a dialog — no keystroke sent"
	}
	// ⚠️ A keystroke goes only into a composer drawn at the bottom. The state scan
	// reaches 40 rows, which is most of the viewport, so an ECHO of the carrier's
	// own line higher up would otherwise authorise an Enter after the live input
	// stopped being drawn.
	if !obs.Live {
		return DeliveryRetry, "pane " + n +
			" composer is not drawn at the bottom of the pane — no keystroke sent"
	}
	switch obs.State {
	case ComposerEmpty:
		return "", ""
	case ComposerBusy:
		if ownLine != "" && composerHoldsLine(obs, ownLine) {
			return DeliveryRetry, "pane " + n +
				" holds this answer unsubmitted — delivery uncertain, no keystroke sent"
		}
		return DeliveryRetry, "pane " + n +
			" composer holds text this delivery did not type — no keystroke sent"
	}
	return DeliveryRetry, "pane " + n + " composer is " + string(obs.State)
}

// composerHoldsLine reports whether the composer's rows are exactly the line
// this delivery typed.
//
// ⚠️ Byte-exact, except at a wrap point and at the line's trailing spaces: the
// terminal drops the single space it wrapped at, so one space may be skipped
// between rows, and composerRows trims trailing spaces from each drawn row, so
// a wanted line ending in spaces is drawn without them. It is deliberately NOT
// whitespace-insensitive — collapsing all spaces equated "do not run" with
// "donotrun" — and a shorter draft that merely shares the tail can never match,
// because every row must be the next slice of the line.
func composerHoldsLine(obs ComposerObservation, want string) bool {
	consumed, ok := composerPrefixLen(obs, want)
	return ok && consumed == len(want)
}

// composerPrefixLen reports how many bytes of want the composer's rows
// reproduce, and whether they are a prefix of want (the whole line included).
//
// ⚠️ A prefix is not a match: the TUI can draw a long line short, and Enter on
// the short draft would submit a truncated line. The caller sends the remainder
// before submitting. The byte-exact rule and the wrap-space skip are the same as
// composerHoldsLine's — this is that comparison, stopped early.
func composerPrefixLen(obs ComposerObservation, want string) (int, bool) {
	// ⚠️ A composer whose text starts on the continuation row below an empty
	// prompt row (observed 2026-12-28 after a pane close: `❯` alone, then the
	// draft indented below) carries leading empty rows. They are layout, not
	// draft text: drop them before comparing so the exact line in the composer
	// matches. An empty row anywhere after the first still refuses — a blank row
	// inside a draft is not the line.
	rows := obs.Rows
	for len(rows) > 0 && rows[0] == "" {
		rows = rows[1:]
	}
	if len(rows) == 0 {
		return 0, false
	}
	i := 0
	for r, row := range rows {
		if row == "" || !strings.HasPrefix(want[i:], row) {
			return 0, false
		}
		i += len(row)
		if r < len(rows)-1 && i < len(want) && want[i] == ' ' {
			i++
		}
	}
	// ⚠️ composerRows trims trailing spaces from every drawn row, so a wanted
	// line ending in spaces is drawn without them. That terminal run is the
	// line, not a short draft: count it consumed so the Enter guard submits and
	// recovery does not resend a space the parser strips again.
	if strings.TrimRight(want[i:], " ") == "" {
		return len(want), true
	}
	return i, true
}

// describeComposer names what the composer holds, for a reason string.
//
// ⚠️ The live bound is named FIRST and separately. Every guard that reads this
// reason also refuses on `!obs.Live`, and a busy composer that merely sat too
// high used to report `composer holds other text` — so a bound refusal read in
// the log as a text mismatch, and the 2026-12-08 investigation had to re-derive
// the real cause from the code.
func describeComposer(obs ComposerObservation) string {
	if !obs.Live {
		return "composer is not drawn at the bottom of the pane"
	}
	if obs.State == ComposerBusy {
		return "composer holds other text"
	}
	return "composer is " + string(obs.State)
}

// send types the line, waits for it to be drawn, then submits it.
//
// ⚠️ EVERY mutation is preceded by its own read (SC9). A check taken at the start
// of the attempt authorises nothing later in it: between the read and the key the
// operator can type into the composer or open a dialog, and Enter into a dialog
// selects an option nobody chose.
func (c *paneCarrier) send(
	ctx context.Context,
	delivery *PaneDelivery,
	pane int,
	line string,
	bare bool,
) (DeliveryVerdict, string) {
	mark := c.transcriptMark(delivery.SessionID)
	markAt, markOK := mark.Offset, mark.HasOffset
	// Record the intent BEFORE the text goes in. A crash, a restart, or a submit
	// that lands before the composer is ever polled otherwise leaves the next
	// attempt with no marker AND no byte mark to bound its transcript scan.
	delivery.PendingLine = line
	delivery.PendingAt = markAt
	delivery.HasPendingAt = markOK
	delivery.PendingAtSessionID = mark.SessionID
	delivery.PendingAtTime = c.currentTime()
	delivery.PendingEnterSent = false
	delivery.PendingEnterCount = 0
	delivery.PendingEnterAt = time.Time{}
	delivery.PendingEnterProven = false
	// ⚠️ Persist the intent BEFORE any keystroke, so a crash cannot lose it. The
	// in-memory fields above die with the process; this is the durable copy a
	// restart restores.
	// Guard the typed line: the composer must still be empty at THIS read.
	if verdict, why := composerGuard(
		pane,
		c.writer.ObserveComposer(ctx, pane),
		"",
	); verdict != "" {
		delivery.clearPending()
		return verdict, why
	}
	// ⚠️ Persist the intent only AFTER the guard passes, immediately before the
	// first keystroke. A guard refusal sends nothing, so recording the intent
	// would make the next attempt misread it as an ambiguous delivery and never
	// type the answer (review finding, 2026-12-08).
	//
	// ⚠️ FAIL CLOSED: a keystroke without a durable intent loses the evidence of
	// whether Enter was sent if the process dies, so the keystroke is not sent.
	// Nothing was typed, so the in-process marker is cleared and the next attempt
	// may type the line cleanly.
	if err := c.recordBeforeTyping(ctx, pane, typedLine{
		sessionID: delivery.SessionID, line: line, bare: bare, at: markAt, hasAt: markOK,
		atSessionID: mark.SessionID, atTime: c.currentTime(),
		storeItemID: delivery.StoreItemID, answerID: delivery.AnswerID,
	}); err != nil {
		delivery.clearPending()
		return DeliveryRetry, "pane " + strconv.Itoa(pane) +
			" submit intent could not be recorded — no keystroke sent"
	}
	if err := c.writer.SendText(ctx, pane, line); err != nil {
		// ⚠️ Keep the marker. A subprocess error does not prove nothing reached
		// WezTerm, and a later retype would then deliver a second copy.
		return DeliveryRetry, "send-text into pane " + strconv.Itoa(pane) +
			" failed — delivery uncertain"
	}
	if !c.waitForDrawn(ctx, pane, line) {
		// Never retype HERE: the text may yet land, and a second copy is worse.
		// But this is not a delivery, so it must not report `ok` — the caller
		// would record `delivered` and drop the entry, losing the answer while
		// its gate stays open.
		return DeliveryRetry, "typed into pane " + strconv.Itoa(pane) +
			", but the text never showed in the composer (" +
			describeComposer(c.writer.ObserveComposer(ctx, pane)) +
			") — submit not sent, delivery uncertain"
	}
	verdict, why := c.submit(ctx, delivery, pane, line, bare)
	if verdict != DeliveryOK {
		c.rememberTypedEnter(ctx, pane, line, delivery)
	}
	return verdict, why
}

// restoreSubmitIntent loads the durable intent into the delivery when the
// in-process marker is gone (a restart). It never overwrites a marker already set.
//
// ⚠️ With the intent restored, `retypeGuard`'s `pending != ""` branch runs: the
// transcript is checked from the recorded offset, and when it does not hold the
// line the carrier reports "delivery uncertain" instead of typing a second copy.
func (c *paneCarrier) restoreSubmitIntent(ctx context.Context, delivery *PaneDelivery) {
	if c.intents == nil || delivery.StoreItemID == "" || delivery.PendingLine != "" ||
		delivery.IgnoreSubmitIntent {
		return
	}
	intent, err := c.intents.SubmitIntent(ctx, ItemID(delivery.StoreItemID))
	if err != nil {
		glog.V(2).Infof(
			"carrier=restore-submit-intent item=%s error=%v", delivery.StoreItemID, err,
		)
		return
	}
	if intent == nil || intent.Line == "" {
		return
	}
	delivery.PendingLine = intent.Line
	delivery.PendingAt = intent.Offset
	delivery.HasPendingAt = intent.HasOffset
	delivery.PendingAtSessionID = intent.OffsetSessionID
	delivery.PendingAtTime = intent.RecordedAt.Time()
	// ⚠️ "Typed" and "Enter sent" are kept apart in the durable record: the
	// intent's existence means the line was typed, `enter_sent` means an Enter
	// was sent for it. A marker restored with no Enter sent stays submittable.
	delivery.PendingEnterSent = intent.EnterSent
	delivery.PendingEnterCount = intent.EntersSent
	delivery.PendingEnterAt = time.Time{}
	if intent.LastEnterAt != nil {
		delivery.PendingEnterAt = intent.LastEnterAt.Time()
	}
	delivery.PendingEnterProven = false
}

// recordSubmitIntent writes the durable intent before a keystroke.
//
// ⚠️ A failure is FATAL to the attempt: the caller sends no keystroke. A
// keystroke without a durable intent loses the evidence of whether Enter was
// sent if the process dies, and the next attempt then cannot reconcile it. A
// nil store is tolerated for tests only.
func (c *paneCarrier) recordSubmitIntent(
	ctx context.Context,
	delivery *PaneDelivery,
	line string,
	offset int64,
	hasOffset bool,
	offsetSessionID string,
) error {
	if c.intents == nil {
		return nil
	}
	// Record the byte mark WITH the session whose transcript file it was read
	// from, so a restart never applies it to a different file.
	if err := c.intents.RecordSubmitIntent(
		ctx, ItemID(delivery.StoreItemID), line, offset, hasOffset, offsetSessionID,
	); err != nil {
		glog.V(2).Infof(
			"carrier=record-submit-intent item=%s error=%v", delivery.StoreItemID, err,
		)
		return errors.Wrap(ctx, err, "record submit intent failed")
	}
	return nil
}

// recordSubmitIntentEnter marks the durable intent as having sent an Enter for
// its line, keeping "typed" and "Enter sent" apart across a restart.
//
// ⚠️ Fail closed: when the store cannot record the Enter, the caller sends no
// Enter — a keystroke without a durable record loses the evidence of whether an
// Enter was sent if the process dies. A nil store is tolerated for tests only.
//
// A line without a card has no intent to mark. Its typed-line record was stored
// before the typing (recordBeforeTyping), and the transcript or the composer
// decides whether it landed.
func (c *paneCarrier) recordSubmitIntentEnter(
	ctx context.Context,
	delivery *PaneDelivery,
	line string,
) error {
	if c.intents == nil || delivery.StoreItemID == "" {
		return nil
	}
	if err := c.intents.RecordSubmitIntentEnter(
		ctx, ItemID(delivery.StoreItemID), line, delivery.PendingAt, delivery.HasPendingAt,
		delivery.PendingAtSessionID,
	); err != nil {
		glog.V(2).Infof(
			"carrier=record-submit-intent-enter item=%s error=%v", delivery.StoreItemID, err,
		)
		return errors.Wrap(ctx, err, "record submit intent enter failed")
	}
	return nil
}

// clearSubmitIntent drops the durable intent once the delivery is confirmed.
func (c *paneCarrier) clearSubmitIntent(ctx context.Context, delivery *PaneDelivery) {
	if c.intents == nil || delivery.StoreItemID == "" {
		return
	}
	if err := c.intents.ClearSubmitIntent(ctx, ItemID(delivery.StoreItemID)); err != nil {
		glog.V(2).Infof(
			"carrier=clear-submit-intent item=%s error=%v", delivery.StoreItemID, err,
		)
	}
}

// guardRefusalSuffix ends the reason of an answer-guard refusal.
//
// ⚠️ "no Enter sent" is a safe-non-delivery marker, so it may stand only while no
// Enter was ever sent for the line. After an earlier Enter the reason says so,
// but not "delivery uncertain": the guard also refuses because the card holds a
// NEWER answer, and that one must not be recorded as possibly sent.
func guardRefusalSuffix(delivery *PaneDelivery) string {
	if delivery.PendingEnterSent {
		return "an earlier Enter was already sent"
	}
	return "no Enter sent"
}

// unrecordedEnterSuffix ends the reason of an Enter that could not be recorded.
// The card still waits for this answer, so after an earlier Enter the delivery is
// uncertain.
func unrecordedEnterSuffix(delivery *PaneDelivery) string {
	if delivery.PendingEnterSent {
		return "an earlier Enter was already sent, delivery uncertain"
	}
	return "no Enter sent"
}

// submitComposerRefusal decides whether the observed composer allows an Enter
// and, when not, records the non-delivery proof and returns the refusal.
func submitComposerRefusal(
	pane int,
	attempt int,
	obs ComposerObservation,
	delivery *PaneDelivery,
	line string,
) (DeliveryVerdict, string) {
	if obs.State == ComposerBusy && obs.Live && composerHoldsLine(obs, line) {
		return "", ""
	}
	// The rows read are logged, never put in the reason: the reason can
	// reach the board, and the rows may be a human's draft. Without them
	// a refusal could not be told from a half-drawn line (2026-12-08).
	glog.V(2).Infof(
		"carrier=enter-guard pane=%d attempt=%d state=%s live=%t want_len=%d rows=%q",
		pane, attempt, obs.State, obs.Live, len(line), obs.Rows,
	)
	// ⚠️ Only a live, readable composer that holds NOT EVEN A PREFIX of the
	// line on the FIRST attempt proves the line was never submitted (no
	// Enter was sent yet; a short draft is the line still drawing). After
	// an Enter was sent (attempt 2+) the answer may already be in the
	// session: leave PendingEnterProven false. An unreadable or stale
	// composer proves nothing either.
	_, prefix := composerPrefixLen(obs, line)
	delivery.PendingEnterProven = attempt == 1 && !delivery.PendingEnterSent &&
		obs.State != ComposerUnknown && obs.Live && !prefix &&
		!composerHoldsLine(obs, line)
	if attempt == 1 && !delivery.PendingEnterSent {
		return DeliveryRetry, "pane " + strconv.Itoa(pane) + " changed before Enter " +
			strconv.Itoa(attempt) + " (" + describeComposer(obs) +
			") — no Enter sent, delivery uncertain"
	}
	// ⚠️ An Enter was already sent: the answer may have been submitted, so
	// the reason must NOT carry a safe-non-delivery marker.
	return DeliveryRetry, "pane " + strconv.Itoa(pane) + " changed before Enter " +
		strconv.Itoa(attempt) + " (" + describeComposer(obs) +
		") — delivery uncertain"
}

// submit presses Enter until the transcript proves the line landed.
//
// ⚠️ It is separate from send so a line an earlier attempt already typed can be
// SUBMITTED without being retyped. Measured 2026-12-04 on build `03f7aabf`:
// attempt 1 typed the answer and its Enter was swallowed, attempt 2 recognised
// its own text and refused — so the answer sat in the composer forever while the
// card retried. Recognising its own line must lead to a submit, not a refusal.
func (c *paneCarrier) submit(
	ctx context.Context,
	delivery *PaneDelivery,
	pane int,
	line string,
	bare bool,
) (DeliveryVerdict, string) {
	for attempt := 1; attempt <= c.submitAttempts; attempt++ {
		obs := c.writer.ObserveComposer(ctx, pane)
		if verdict, why := submitComposerRefusal(pane, attempt, obs, delivery, line); verdict != "" {
			return verdict, why
		}
		// ⚠️ Before a REPEAT Enter, prove the previous one was not consumed: the
		// transcript must still lack the line after the settle. Without this a
		// lagging screen re-submits an answer that already landed.
		if attempt > 1 && c.delivered(ctx, delivery, pane, line, bare) {
			delivery.clearPending()
			c.forgetTyped(ctx, pane, line)
			return DeliveryOK, "typed into pane " + strconv.Itoa(pane) +
				" and submitted (Enter attempt " + strconv.Itoa(attempt-1) + ")"
		}
		// ⚠️ The fixed Enter limit holds inside the loop too, and a retry after
		// an Enter already sent waits the bounded window first — the pane twin of
		// dtachSubmitOwnLine's wait.
		if verdict, why := c.paneEnterWaitVerdict(delivery, pane, line, attempt); verdict != "" {
			return verdict, why
		}
		// ⚠️ Re-read the card directly before the Enter: the Stop-hook pointer
		// poll (or another arm) can take the answer between the start of the
		// attempt and this keystroke, and the store settles it only on a later
		// tick. An answer that no longer waits for delivery must never be pressed
		// into the session.
		//
		// ⚠️ A BARE line is not an answer (a manager wake for one item, a
		// compact-trio command, a gate record): it may name an item id, but its
		// card has no answer waiting to be re-read, so the answer guard does not
		// apply.
		if !c.submitAnswerStillWaiting(ctx, delivery, bare) {
			return DeliveryRetry, "pane " + strconv.Itoa(pane) +
				" answer no longer waits for delivery — " + guardRefusalSuffix(delivery)
		}
		if err := c.recordSubmitIntentEnter(ctx, delivery, line); err != nil {
			return DeliveryRetry, "pane " + strconv.Itoa(pane) +
				" submit intent could not be recorded — " + unrecordedEnterSuffix(delivery)
		}
		delivery.PendingEnterSent = true
		delivery.PendingEnterCount++
		delivery.PendingEnterAt = c.currentTime()
		delivery.PendingEnterProven = false
		if err := c.writer.SendText(ctx, pane, "\r"); err != nil {
			glog.V(2).Infof("send Enter into pane %d failed: %v", pane, err)
		}
		time.Sleep(c.submitPollInterval * 2)
		if c.delivered(ctx, delivery, pane, line, bare) {
			delivery.clearPending()
			c.forgetTyped(ctx, pane, line)
			return DeliveryOK, "typed into pane " + strconv.Itoa(pane) +
				" and submitted (Enter attempt " + strconv.Itoa(attempt) + ")"
		}
		// ⚠️ Settle before the next Enter. The loop's next observation then sees a
		// composer the accepted Enter has cleared, and stops — instead of pressing
		// Enter again into a draft that already submitted.
		if attempt < c.submitAttempts {
			time.Sleep(c.enterSettle)
		}
	}
	// Every Enter is spent and there is still no proof of a submit. `ok` here
	// was the 2026-10-14 defect. The reason says the delivery is UNCERTAIN rather
	// than "still unsubmitted": the carrier cannot prove the answer did not
	// arrive, and the composer may hold the text. `PendingLine` stays set, so the
	// next attempt submits the same line instead of typing a second copy.
	obs := c.writer.ObserveComposer(ctx, pane)
	if obs.State == ComposerBusy && obs.Live && composerHoldsLine(obs, line) {
		return DeliveryRetry, "typed into pane " + strconv.Itoa(pane) +
			", but the answer did not submit after " + strconv.Itoa(c.submitAttempts) +
			" Enters — delivery uncertain"
	}
	return DeliveryRetry, "typed into pane " + strconv.Itoa(pane) +
		", but the composer changed after " + strconv.Itoa(c.submitAttempts) +
		" Enters (" + describeComposer(obs) + ") — delivery uncertain"
}

// paneEnterWaitVerdict refuses a submit that would press Enter past the fixed
// limit or inside the bounded wait after an Enter already sent for this line.
// The wait applies on the FIRST attempt of a call only: later attempts in the
// same call are separated by enterSettle and re-read the composer each time.
func (c *paneCarrier) paneEnterWaitVerdict(
	delivery *PaneDelivery,
	pane int,
	line string,
	attempt int,
) (DeliveryVerdict, string) {
	if delivery.PendingEnterCount >= maxStrandedEnters {
		return DeliveryRetry, "pane " + strconv.Itoa(pane) + " holds this answer after " +
			strconv.Itoa(delivery.PendingEnterCount) + " Enters — waiting for the transcript"
	}
	if attempt == 1 && delivery.PendingLine == line && delivery.PendingEnterSent &&
		c.currentTime().Sub(delivery.PendingEnterAt) < c.strandedEnterWait() {
		return DeliveryRetry, "pane " + strconv.Itoa(pane) +
			" holds this answer and an Enter was already sent — waiting for the transcript"
	}
	return "", ""
}

// waitForDrawn polls until the composer holds the WHOLE typed line.
//
// ⚠️ It used to return on the first busy read — any text, not the whole line. A
// long line the TUI was still drawing then reached the Enter guard half-drawn,
// was refused as "changed before Enter 1", and stayed typed in the composer
// (2026-12-08, pane 3, a 214-character wake line).
//
// It reports false only when the composer never turned busy. A composer that is
// busy with other text at the end of the bound reports true, so the Enter guard
// takes its own read and names the change with its existing reason.
func (c *paneCarrier) waitForDrawn(ctx context.Context, pane int, line string) bool {
	busy := false
	for i := 0; i < c.submitWaitPolls; i++ {
		if ctx.Err() != nil {
			break
		}
		obs := c.writer.ObserveComposer(ctx, pane)
		busy = obs.State == ComposerBusy
		if busy && composerHoldsLine(obs, line) {
			return true
		}
		time.Sleep(c.submitPollInterval)
	}
	return busy
}

// delivered is the submit proof.
//
// ⚠️ The TRANSCRIPT is the proof for an answer delivery: an empty composer is
// also what a swallowed message looks like, and `!= busy` additionally accepts
// an unreadable pane, which is evidence of nothing. The trio keeps the composer
// check because its commands are dispatched from the input line rather than
// recorded as ordinary user turns.
func (c *paneCarrier) delivered(
	ctx context.Context,
	delivery *PaneDelivery,
	pane int,
	line string,
	bare bool,
) bool {
	if bare {
		return c.writer.ComposerState(ctx, pane) == ComposerEmpty
	}
	return c.holdsLine(delivery, line, delivery.since())
}

// resolveDeliveryPane returns the pane to deliver into.
//
// ⚠️ The RECORDED pane is tried first, and that ordering is load-bearing.
// Resolving unconditionally would turn a healthy delivery into an ambiguity
// refusal whenever the recorded pane is one of two panes sharing the session's
// tty. Only a pane that does NOT carry the session's tty needs re-resolving.
func (c *paneCarrier) resolveDeliveryPane(
	ctx context.Context,
	delivery *PaneDelivery,
) (DeliveryVerdict, int, string) {
	// ⚠️ An `owner:` liveness ref carries any producer id — a cron label such as
	// `keeper-census`, or a bare 8-char prefix — and the arms read it as the
	// session to deliver to. Such a target has no tty by construction, so it used
	// to fail as "has no live process with a tty", which describes a DEAD session
	// and sent the failure to the wrong fix (2026-12-07: keeper-census,
	// drive-escalate, aaf410bf). Name the malformed target instead.
	if !isUUID(delivery.SessionID) {
		return DeliveryRefuse, 0, "target " + strconv.Quote(delivery.SessionID) +
			" is not a session id — no pane to deliver to"
	}
	want, ttyState := c.lookupSessionTTY(ctx, delivery.SessionID)
	switch ttyState {
	case SessionTTYLookupFailed:
		// ⚠️ A failed lookup is a failed READ, not a tty-less session. Refusing
		// here is the loss the terminal-lookup fix removes: retry on the next
		// cycle instead, and never refuse as "no live process with a tty".
		return DeliveryRetry, 0, "terminal lookup failed for session " +
			shortID(delivery.SessionID) + " — retrying"
	case SessionTTYNoTerminal:
		if verdict, pane, why, ok := c.parkedDeliveryPane(ctx, delivery); ok {
			return verdict, pane, why
		}
		return c.noPaneVerdict(ctx, delivery.SessionID, delivery.AnswerMechanism,
			"session "+shortID(delivery.SessionID)+" has no live process with a tty")
	}
	// A recorded Pane of 0 is ambiguous — WezTerm's first pane, or "no pane
	// recorded" (PaneDelivery's zero value) — so it skips the fast path and is
	// resolved from the tty below, which finds pane 0 when it is the real one.
	if delivery.Pane > 0 && c.writer.PaneTTY(ctx, delivery.Pane) == want {
		return DeliveryOK, delivery.Pane, "ok"
	}
	// The wrapper's own session→pane resolver follows a dtach-wrapped session
	// through its dtach attach client (pane tty = client tty ≠ claude tty).
	if res := c.writer.SessionPane(ctx, delivery.SessionID); res.Found {
		delivery.Pane = res.PaneID
		return DeliveryOK, res.PaneID, "resolved pane " + strconv.Itoa(res.PaneID) +
			" for session " + shortID(delivery.SessionID) + " via the wrapper session pane"
	}
	pane, found, reason := c.paneForSession(ctx, delivery.SessionID, want)
	if !found {
		if isTransientPaneReason(reason) {
			return DeliveryRetry, 0, reason
		}
		if verdict, pane, why, ok := c.parkedDeliveryPane(ctx, delivery); ok {
			return verdict, pane, why
		}
		return DeliveryRefuse, 0, reason
	}
	delivery.Pane = pane
	return DeliveryOK, pane, reason
}

// parkedSessionFor returns the interactive session parked on sessionID when
// the registry and the transcript both prove it: the writer's lookup proves
// exactly one parked record for sessionID's background job (its jobId resolved
// from the session's registry record, or a short parkedJobId prefix of
// sessionID), an alive process and a matching start time; the parked session's
// transcript chain is clear and ends at sessionID with a `continued-in` and no
// later events.
func (c *paneCarrier) parkedSessionFor(
	ctx context.Context,
	sessionID string,
) (string, ParkedSessionState) {
	lookup, ok := c.writer.(ParkedSessionLookup)
	if !ok {
		return "", ParkedSessionNotFound
	}
	entry, state := lookup.ParkedSessionFor(ctx, sessionID)
	if state != ParkedSessionFound {
		return "", state
	}
	if entry.SessionID == "" {
		return "", ParkedSessionNotFound
	}
	// ⚠️ The chain must be clear and end at this session — the same resolution
	// the typing turn uses (continuationLockKey). Otherwise the parked redirect
	// and the typing turn could disagree on an unclear chain, and two
	// deliveries could type at once.
	key, clear := c.continuationLockKey(entry.SessionID)
	if !clear || key != sessionID {
		return "", ParkedSessionNotFound
	}
	endReader, ok := c.transcripts.(continuationEndReader)
	if !ok || !endReader.ContinuationEndsAt(entry.SessionID, sessionID) {
		return "", ParkedSessionNotFound
	}
	return entry.SessionID, ParkedSessionFound
}

// parkedDeliveryPane resolves a continued session's delivery target when its
// own tty has no pane: the pane of the interactive session parked on it — the
// only terminal that reaches the continued session.
//
// ⚠️ The turn state is read from the LIVE session's transcript (delivery
// SessionID), never the parked session's frozen one: a mid-turn live session
// is not typed into even when the old pane looks idle.
func (c *paneCarrier) parkedDeliveryPane(
	ctx context.Context,
	delivery *PaneDelivery,
) (DeliveryVerdict, int, string, bool) {
	parked, state := c.parkedSessionFor(ctx, delivery.SessionID)
	if state == ParkedSessionLookupFailed {
		return DeliveryRetry, 0,
			"parked-session lookup failed for session " + shortID(
				delivery.SessionID,
			) + " — retrying", true
	}
	if state != ParkedSessionFound {
		return "", 0, "", false
	}
	if !atPromptAcrossContinuation(c.transcripts, delivery.SessionID) {
		return DeliveryRetry, 0,
			"session " + shortID(delivery.SessionID) +
				" is mid-turn (the live transcript has no turn end after its last activity) — no keystroke sent", true
	}
	want, ttyState := c.lookupSessionTTY(ctx, parked)
	switch ttyState {
	case SessionTTYLookupFailed:
		// ⚠️ A failed lookup is a failed READ, not a tty-less session: retry on
		// the next cycle instead of refusing the answer.
		return DeliveryRetry, 0,
			"terminal lookup failed for session " + shortID(parked) + " — retrying", true
	case SessionTTYNoTerminal:
		return "", 0, "", false
	}
	if want == "" {
		return "", 0, "", false
	}
	if res := c.writer.SessionPane(ctx, parked); res.Found {
		delivery.Pane = res.PaneID
		return DeliveryOK, res.PaneID, "resolved pane " + strconv.Itoa(res.PaneID) +
			" for session " + shortID(delivery.SessionID) + " via the parked session " +
			shortID(parked), true
	}
	pane, found, reason := c.paneForSession(ctx, parked, want)
	if !found {
		return "", 0, "", false
	}
	delivery.Pane = pane
	return DeliveryOK, pane, reason, true
}

// lookupSessionTTY returns the session's tty and lookup state, retrying a
// failed lookup in the background within a bounded loop.
//
// ⚠️ The retry must not hold up the delivery of other cards: the delivery loop
// is sequential, so waiting 3 × 2 s inline would stall every card behind this
// one. The first attempt is awaited only up to `ttyLookupSyncWait` — a normal
// `ps` answers in milliseconds — and a slow or failing one continues in a
// single-flight background loop that retries up to `ttyLookupAttempts` within
// `ttyLookupBound`, caching the result for the next delivery attempt.
func (c *paneCarrier) lookupSessionTTY(
	ctx context.Context,
	sessionID string,
) (string, SessionTTYState) {
	c.ttyLookupMu.Lock()
	if result, ok := c.ttyResults[sessionID]; ok {
		delete(c.ttyResults, sessionID)
		c.ttyLookupMu.Unlock()
		return result.tty, result.state
	}
	lookupRun, ok := c.ttyRuns[sessionID]
	if !ok {
		if c.ttyRuns == nil {
			c.ttyRuns = make(map[string]*ttyLookupRun)
		}
		lookupRun = &ttyLookupRun{first: make(chan ttyLookupResult, 1)}
		c.ttyRuns[sessionID] = lookupRun
		// run.BackgroundRunner rather than a raw goroutine: a raw goroutine
		// outside a main entry point is barred by go-concurrency/no-raw-go-func.
		// A fresh runner per lookup keeps its parallel-skipper scoped to this
		// one session, so a slow lookup never suppresses another session's.
		// The runner gets a non-cancelling context: the retry must outlive the
		// delivery attempt that started it, and runTTYLookup bounds it itself.
		runner := run.NewBackgroundRunner(context.WithoutCancel(ctx))
		if err := runner.Run(func(context.Context) error {
			c.runTTYLookup(ctx, sessionID, lookupRun)
			return nil
		}); err != nil {
			glog.V(2).Infof(
				"carrier=tty-lookup-run session=%s error=%v", shortID(sessionID), err,
			)
		}
	}
	c.ttyLookupMu.Unlock()
	wait := c.ttyLookupSyncWait
	if wait == 0 {
		// Zero means "unset" for a carrier built as a struct literal; the
		// constructor sets the default explicitly.
		wait = defaultTTYLookupSyncWait
	}
	if wait < 0 {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case result := <-lookupRun.first:
		// A proved result is also stored in ttyResults by the goroutine, so a
		// caller that arrived late can still consume it; prefer the stored
		// copy and consume it exactly once.
		c.ttyLookupMu.Lock()
		if stored, ok := c.ttyResults[sessionID]; ok {
			delete(c.ttyResults, sessionID)
			c.ttyLookupMu.Unlock()
			return stored.tty, stored.state
		}
		c.ttyLookupMu.Unlock()
		return result.tty, result.state
	case <-timer.C:
		return "", SessionTTYLookupFailed
	case <-ctx.Done():
		return "", SessionTTYLookupFailed
	}
}

// runTTYLookup runs up to ttyLookupAttempts terminal lookups within
// ttyLookupBound, reporting attempt one on run.first and caching a proved
// result for the next delivery attempt.
func (c *paneCarrier) runTTYLookup(
	ctx context.Context,
	sessionID string,
	run *ttyLookupRun,
) {
	bound := c.ttyLookupBound
	if bound <= 0 {
		bound = ttyLookupBound
	}
	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bound)
	defer cancel()
	for attempt := 1; attempt <= ttyLookupAttempts; attempt++ {
		if bgCtx.Err() != nil {
			break
		}
		tty, state := c.writer.SessionTTYLookup(bgCtx, sessionID)
		result := ttyLookupResult{tty: tty, state: state}
		if state != SessionTTYLookupFailed {
			c.ttyLookupMu.Lock()
			if c.ttyResults == nil {
				c.ttyResults = make(map[string]ttyLookupResult)
			}
			c.ttyResults[sessionID] = result
			c.ttyLookupMu.Unlock()
		}
		if attempt == 1 {
			select {
			case run.first <- result:
			default:
			}
		}
		if state != SessionTTYLookupFailed {
			break
		}
	}
	c.ttyLookupMu.Lock()
	delete(c.ttyRuns, sessionID)
	c.ttyLookupMu.Unlock()
}

// noPaneVerdict classifies a session whose pane could not be resolved.
//
// ⚠️ `no-pane` is not `refuse`. A pane-less live session attempted nothing and
// failed at nothing; minting a delivery-failure card for it is noise, not news.
//
// ⚠️ Nor is a REAPED headless worker a refusal. `processAlive` used to gate the
// whole no-pane route, so a headless `sdk-cli` worker whose process had exited —
// the idle-reaper's normal outcome, and the population this route exists to
// serve — fell through to `DeliveryRefuse` and its answered card settled as
// `failed`. The headless arm, which knows how to resume an exited session, was
// never reached. Measured 2026-11-16 on a real reap: item
// `769012965d59bf26d9f72f414b95368a`, session `46e673cf`, answered at 08:23:56Z
// and logged `verdict=failed reason="session 46e673cf has no live process with
// a tty"` with no `action=headless` line at all.
func (c *paneCarrier) noPaneVerdict(
	ctx context.Context,
	sessionID string,
	mechanism AnswerMechanism,
	reason string,
) (DeliveryVerdict, int, string) {
	entry, ok := c.writer.SessionEntry(ctx, sessionID)
	if ok && strings.EqualFold(strings.TrimSpace(entry.Entrypoint), "sdk-cli") {
		if processAlive(entry.PID) {
			return DeliveryNoPane, 0,
				"session " + shortID(sessionID) + " is pane-less — no pane by construction"
		}
		// Exited but still resumable: the answer goes to the headless arm, which
		// resumes the session before writing the turn.
		return DeliveryNoPane, 0,
			"session " + shortID(sessionID) + " is pane-less and its process exited — resumable"
	}
	// ⚠️ The turn-end check must NOT require the registry record. The record is
	// deleted on exit, so a normally-exited session arrives here with ok=false —
	// exactly the population a turn-end record exists to classify. Requiring ok
	// left the check unreachable for that population and fell through to the
	// false "has no live process with a tty" card. A missing record counts as
	// dead, as it did in the Python watcher.
	dead := !ok || !processAlive(entry.PID)
	if dead && c.transcripts.TurnEnded(sessionID) {
		// A permission gate holds its turn open, so a turn-end after it proves
		// the gate closed inside the turn: there is nothing left to answer, and
		// the card this used to mint said the session was dead. A question is
		// different — its answer really was not delivered — so it keeps a card.
		if mechanism == PermissionAnswerMechanism {
			return DeliveryResolved, 0,
				"session " + shortID(sessionID) +
					" ended its turn — its permission gate closed inside the turn"
		}
		return DeliveryRefuse, 0,
			"session " + shortID(
				sessionID,
			) + " ended its turn and its process exited — answer not delivered"
	}
	return DeliveryRefuse, 0, reason
}

// paneForSession finds the unique pane carrying the session's tty.
//
// ⚠️ found, not the id, says whether a pane was resolved: WezTerm numbers its
// first pane 0, so a zero id is a real target. Reading `pane <= 0` as "not
// found" refused every answer to a session in pane 0 and stored this
// function's success text as the refusal reason (2026-12-07, session 1e9dfc74).
func (c *paneCarrier) paneForSession(
	ctx context.Context,
	sessionID string,
	want string,
) (int, bool, string) {
	panes, err := c.writer.ListPanes(ctx)
	if err != nil {
		return 0, false, "panes could not be listed"
	}
	matches := make([]int, 0, 1)
	for id, pane := range panes {
		if pane.TTYName == want {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 0:
		return 0, false, noPaneReasonPrefix + want + " for session " + shortID(sessionID)
	case 1:
		return matches[0], true, "resolved pane " + strconv.Itoa(
			matches[0],
		) + " for session " + shortID(
			sessionID,
		)
	default:
		return 0, false, strconv.Itoa(len(matches)) + " panes on " + want + " — ambiguous"
	}
}

// isTransientPaneReason reports whether a resolution reason describes a FAILED
// READ rather than an absent pane. Those must be retried rather than allowed to
// destroy the entry.
func isTransientPaneReason(reason string) bool {
	return reason == "panes could not be listed" || reason == "pane list was not JSON"
}

// processAlive reports whether pid names a live process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := findProcess(pid)
	if err != nil {
		return false
	}
	return process.Signal(syscall.Signal(0)) == nil
}

// findProcess is a seam over os.FindProcess so a spec can drive the liveness
// branch without a real process.
var findProcess = os.FindProcess

// since returns the pending byte mark as the optional form the transcript
// reader takes.
func (d *PaneDelivery) since() *int64 {
	if !d.HasPendingAt {
		return nil
	}
	value := d.PendingAt
	return &value
}

// clearPending forgets the pending marker once the line is proven delivered.
func (d *PaneDelivery) clearPending() {
	d.PendingLine = ""
	d.PendingAt = 0
	d.HasPendingAt = false
	d.PendingAtSessionID = ""
	d.PendingAtTime = time.Time{}
	d.PendingEnterSent = false
	d.PendingEnterCount = 0
	d.PendingEnterAt = time.Time{}
	d.PendingEnterProven = false
}

// notBefore returns the answer time the transcript proof must never read before.
// Zero when the card carries no stamp (a pre-change answer).
func (d *PaneDelivery) notBefore() time.Time {
	if d.AnswerStamp == "" {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339, d.AnswerStamp)
	if err != nil {
		return time.Time{}
	}
	return at
}

// holdsLine proves the delivery's line against the transcript, following the
// asker's `continued-in` chain to the live session. The byte mark applies only
// to the file it was read from (PendingAtSessionID), and a continued transcript
// is read only from its continuation time onward and never before the answer.
func (c *paneCarrier) holdsLine(delivery *PaneDelivery, line string, since *int64) bool {
	if reader, ok := c.transcripts.(continuationProofReader); ok {
		return reader.HoldsLineAcrossContinuation(
			delivery.SessionID, line, since, delivery.PendingAtSessionID, delivery.notBefore(),
		)
	}
	return c.transcripts.HoldsLine(delivery.SessionID, line, since)
}

// transcriptMark returns the transcript byte mark taken before typing, with the
// session id whose file it was read from (the newest session in the chain).
func (c *paneCarrier) transcriptMark(sessionID string) transcriptProofMark {
	return transcriptMarkFor(c.transcripts, sessionID)
}

// transcriptBehind reports whether the transcript is still within the lag
// window past the pending mark, where the line's absence proves nothing.
// ⚠️ A byte offset belongs to one file: the mark is compared only with the file
// it was read from. When the session continued in a new id since the mark, the
// old offset is never applied to the new file: the lag stays behind until
// AttentionDeliveryBound has elapsed since the mark was taken — the same time
// limit the watcher's submit-intent reconcile uses — and is elapsed past it.
func (c *paneCarrier) transcriptBehind(delivery *PaneDelivery) bool {
	if !delivery.HasPendingAt {
		return false
	}
	markSession := delivery.PendingAtSessionID
	if markSession == "" {
		// A pre-change mark carries no session id: it was read from the asker's
		// own transcript.
		markSession = delivery.SessionID
	}
	mark := c.transcriptMark(delivery.SessionID)
	if !mark.HasOffset {
		return false
	}
	if mark.SessionID != markSession {
		if delivery.PendingAtTime.IsZero() {
			// A pre-change record carries no time: never wait without end — read
			// as past the bound, so the answer is uncertain, never typed again.
			return false
		}
		return c.currentTime().Sub(delivery.PendingAtTime) < AttentionDeliveryBound
	}
	return mark.Offset-delivery.PendingAt < transcriptLagBytes
}

// markMoved reports whether the pending mark was read from a different
// session's transcript than the asker's current one (the session continued
// since the mark).
//
// ⚠️ A delivery that never had a byte mark (a bare wake, gate or compact line)
// has no file the mark belongs to: nothing moved, so it is never called
// uncertain for a continuation.
func (c *paneCarrier) markMoved(delivery *PaneDelivery) bool {
	if !delivery.HasPendingAt {
		return false
	}
	markSession := delivery.PendingAtSessionID
	if markSession == "" {
		markSession = delivery.SessionID
	}
	mark := c.transcriptMark(delivery.SessionID)
	if !mark.HasOffset {
		return false
	}
	return mark.SessionID != markSession
}

// Compile-time guard: the carrier must satisfy its own interface, and the
// combined one its constructor advertises.
var (
	_ PaneCarrier           = (*paneCarrier)(nil)
	_ PaneLocator           = (*paneCarrier)(nil)
	_ PaneComposerObserver  = (*paneCarrier)(nil)
	_ PaneCarrierAndLocator = (*paneCarrier)(nil)
)
