// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// AttentionWatcherDeliveryInterval is how often the delivery arm looks for an
// answered card to carry. Two seconds matches the Python watcher's poll, and it
// is the pace the board's "answered -> delivered" bar is measured at.
const AttentionWatcherDeliveryInterval = 2 * time.Second

// AttentionDeliveryRetryBackoff is how long a card whose delivery FAILED waits
// before this arm tries it again.
//
// ⚠️ Without it the arm re-attempted every failed card on every tick, forever:
// `failed` is not a terminal outcome, so a card that could not be carried stayed
// deliverable and was retried two seconds later, and again, for the life of the
// process. Measured 2026-11-16: ~40 answered cards whose session has no tty, so
// ~20 refusals a second — each one a delivery-attempt write with its own
// fdatasync (13.7% of the process's CPU) that also notified the board and woke a
// full 772-row render. Five minutes turns that into ~0.13 writes a second while
// still retrying often enough that a session which comes back with a tty gets
// its answer promptly.
const AttentionDeliveryRetryBackoff = 5 * time.Minute

// AttentionDeliveryBound is how long an answered card may sit in a RETRY loop —
// the pane's composer staying busy or unreadable — before this arm marks it
// undeliverable.
//
// ⚠️ It is anchored on the card's ANSWER time, never on the first retry: a card
// can enter the retry loop later than another arm would have, and starting the
// clock at the first retry would quietly widen the bound the operator was
// promised.
//
// ⚠️ It is a MARKER, not a stop for the retry loop. The arm keeps retrying past
// it, because an answer dropped while its gate stays open is worse than a late
// one (the 2026-10-04 age-gate lesson); the marker is what tells the operator to
// look instead of waiting blind. The Python watcher carried this bound on the
// booked arm only and never on the unbooked one — measured 2026-11-14, an
// unbooked answer retried 34 minutes unmarked. The port unified both arms into
// this one, so this constant now governs every retry.
//
// ⚠️ It is ALSO the hold's close bound: `closeOverdueHeld` closes a held
// (open + answered) card past this value, carrying the `failed` marker, so a card
// the retry loop never carried leaves the board instead of staying open forever.
// The retry loop still runs for a card that is being retried; the close is the
// terminal fallback once the bound is passed and no `delivered` attempt exists.
//
// It is defined from AttentionDeliveryRetryBackoff rather than repeating the
// literal, so the tree carries exactly ONE five-minute value and a spec can fail
// on a second one. The bound is one backoff window: an answer that has not been
// carried by the time a failed delivery would be retried has waited a full
// retry cycle. The value itself is pinned by a spec, so widening the backoff
// cannot silently widen the operator's promise.
const AttentionDeliveryBound = AttentionDeliveryRetryBackoff

// storeReadTimeout bounds the delivery arm's board read.
//
// ⚠️ The store is in-process bbolt, so there is no HTTP hop to bound and no
// outside-arm/delivery-arm split to preserve: ONE bound covers both reads this
// arm makes. The Python watcher's 10 s / 2 s split bounded a loopback round
// trip that does not exist here, which is why it is deliberately not ported.
//
// ⚠️ Without it a store call that never returns wedges the arm for good: the
// two-second ticker stops firing, ctx.Done() is unreachable while the call is
// in flight, and the whole delivery path is silently dead. The bound turns that
// into a log line instead.
//
// ⚠️ It cannot pre-empt a bbolt transaction that has already stopped honouring
// its context — bbolt checks the context as it starts, not mid-commit — so for
// that one case a log is all that can honestly be offered. Same contract as
// answeredSweepTimeout.
const storeReadTimeout = 2 * time.Second

// attentionWatcherCarrier names the arm in the delivery trail. It is the same
// value the Python watcher wrote, so a card's attempt history stays continuous
// across the port.
const attentionWatcherCarrier = "watcher:attention-watcher"

// attentionWatcherAnsweredBy is the `answered_by` the originate arm stamps on a
// record it settled. The delivery arm must recognise its own answer rather than
// try to carry it into a session that has already moved on.
const attentionWatcherAnsweredBy = "attention-watcher"

// attentionWatcherUndeliverableCarrier names the bound's own marker in the
// delivery trail. It is deliberately distinct from attentionWatcherCarrier.
//
// ⚠️ A `refuse` writes a FailedOutcome under the plain carrier BEFORE a retry
// loop begins, so an earlier attempt must never be mistaken for the marker.
// Measured 2026-11-17 on card f1b46ed9…: refused 0.4 s after its answer, then
// retried for 1216 s with no marker at all — the guard compared every retry
// against that refuse and suppressed all of them. Naming the marker makes
// "already marked" answerable from the trail itself, instead of inferring it
// from the presence of any attempt.
const attentionWatcherUndeliverableCarrier = attentionWatcherCarrier + ":undeliverable"

// AttentionWatcherUndeliverableCarrier is the exported spelling of the bound's
// marker carrier, so a spec can assert it without a hand-typed literal that a
// rename would leave silently green.
const AttentionWatcherUndeliverableCarrier = attentionWatcherUndeliverableCarrier

// AttentionWatcherCarrier is the exported spelling of the plain attempt carrier.
const AttentionWatcherCarrier = attentionWatcherCarrier

// attentionWatcherRetryCarrier names a retry in the delivery trail — the record
// that says an arm looked at this answer and could not reach the session yet.
//
// ⚠️ Distinct from attentionWatcherCarrier and from the undeliverable marker,
// because it answers a different question from both. The marker says *this
// answer has waited past the bound and the operator should look*; this says *an
// arm is on it right now*. Collapsing them would make the bound's own delay
// meaningless, and leaving the retry unnamed is the defect: a retry wrote no
// record at all, so the card closed reading `never_attempted` and the
// lost-answer counter counted an answer three arms were actively retrying.
// Measured 2026-11-18: 14 of 24 counted losses in 12.7 h were exactly that.
const attentionWatcherRetryCarrier = attentionWatcherCarrier + ":retrying"

// AttentionWatcherJob carries a board answer into the session that asked.
//
// ⚠️ It is the one arm that actually carries an answer INTO a session for a tab
// session, which no server holds: the supervisor's store-polling arms only
// settle a park they hold. It exists in-process because the service already owns
// the store, the pane listing and the attempt trail — the Python watcher was a
// second process reaching back across a loopback hop for all three.
//
// The two other duties the Python watcher carried — event-log ingest and the
// originate/menu/compact arms — are separate jobs; this one only delivers an
// answer that already exists.
type AttentionWatcherJob interface {
	// Run delivers answered cards until the context is cancelled. It returns
	// nil on cancellation and logs-and-continues on a failed cycle, because a
	// missed delivery costs one interval and loses nothing — taking the process
	// down for it would drop the board over something the board survives.
	Run(ctx context.Context) error

	// DeliverOnce runs one delivery cycle. It is a seam so a spec can drive a
	// cycle deterministically instead of racing a ticker.
	DeliverOnce(ctx context.Context) error
}

// AttentionWatcherOption customises the delivery arm at construction.
type AttentionWatcherOption func(*attentionWatcherJob)

// WithAttentionWatcherSignaller sets the helper that emits the ANSWERED signal
// after a card is delivered.
func WithAttentionWatcherSignaller(signaller AnsweredSignaller) AttentionWatcherOption {
	return func(job *attentionWatcherJob) {
		job.signaller = signaller
	}
}

// WithAttentionWatcherNotifier makes the delivery arm wake on store changes
// (an answer committed, a retry requested, a hold released) instead of waiting
// for the next ticker interval. The arm's own writes do not re-wake it: a
// notification whose generation is not newer than the last cycle's is ignored.
func WithAttentionWatcherNotifier(notifier AttentionChangeNotifier) AttentionWatcherOption {
	return func(job *attentionWatcherJob) {
		job.notifier = notifier
	}
}

// WithAttentionWatcherClaims sets the live-invocation store.
//
// ⚠️ It is an option rather than a constructor parameter so a spec that does not
// care about claims stays unchanged. A nil store reads as "no claim awareness":
// the held-card sweep then applies as it always did, which is the only safe
// reading when the process cannot tell whether a hook is still waiting.
func WithAttentionWatcherClaims(claims ClaimStore) AttentionWatcherOption {
	return func(job *attentionWatcherJob) {
		job.claims = claims
	}
}

// NewAttentionWatcherJob creates the delivery arm.
//
// The headless arm is a constructor parameter rather than an option because a
// card whose session has no pane has NO other carrier: omitting it is not a
// smaller configuration, it is the silent drop this arm now removes.
//
// currentDateTimeGetter is injected rather than reached for, because the retry
// backoff is a decision about elapsed time and a spec has to be able to move the
// clock instead of sleeping through it.
func NewAttentionWatcherJob(
	store AttentionStore,
	carrier PaneCarrier,
	headless HeadlessAnswerDeliverer,
	interval time.Duration,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
	options ...AttentionWatcherOption,
) AttentionWatcherJob {
	job := &attentionWatcherJob{
		store:                 store,
		carrier:               carrier,
		headless:              headless,
		interval:              interval,
		currentDateTimeGetter: currentDateTimeGetter,
		wake:                  make(chan struct{}, 1),
	}
	for _, option := range options {
		option(job)
	}
	return job
}

type attentionWatcherJob struct {
	store                 AttentionStore
	carrier               PaneCarrier
	headless              HeadlessAnswerDeliverer
	interval              time.Duration
	currentDateTimeGetter libtime.CurrentDateTimeGetter
	signaller             AnsweredSignaller
	// claims is the live-invocation store, or nil when the process has no claim
	// awareness. It is consulted by the held-card sweep only: a permission card
	// whose hook is still waiting is not overdue, whatever its answer's age.
	claims ClaimStore
	// transcripts reconciles a persisted submit intent that has no recorded
	// outcome before any resend (see WithAttentionWatcherTranscripts). Nil
	// disables reconciliation.
	transcripts TranscriptReader
	// wake is the event-driven wakeup channel: a blocker's state change (or a
	// retry request) asks the arm to run a cycle now.
	wake chan struct{}
	// notifier, when set, wakes the arm on every store change. lastGen is the
	// notifier generation after the last cycle, so the arm's own writes do not
	// re-wake it.
	notifier AttentionChangeNotifier
	lastGen  uint64

	// snapshot caches the last successful store reading for the notifier
	// generation it was taken at, so a tick where the store did not change
	// re-reads nothing. It is nil until the first read and is only used when a
	// notifier is wired: without one there is no change signal to key on.
	snapshot *deliverySnapshot

	mu sync.Mutex
	// pending keeps each card's in-flight delivery across cycles.
	//
	// ⚠️ Without it the arm re-types the same answer every backoff. The
	// carrier's at-most-once proof is `PaneDelivery.PendingLine` plus the byte
	// mark taken before the line went in, and `retypeGuard` relies on that
	// marker to answer "the composer is empty and the transcript has not caught
	// up yet — wait, do not type a second copy". A job that builds a fresh
	// struct every cycle throws the marker away, leaving only a transcript
	// containment check against the file's TAIL window; once a busy session has
	// written past that window the delivered line is unreachable, the check
	// fails, and the line is typed again.
	//
	// Measured 2026-11-19 on card 982bdcf8…: answered 16:19:12, typed at
	// 16:24:21 and 16:34:27 with verdict `retry` ("still unsubmitted after 3
	// Enters"), delivered again at 16:55:04 — three arrivals of one answer,
	// ~5 min apart, the exact AttentionDeliveryRetryBackoff cadence.
	pending map[ItemID]*PaneDelivery
}

// Wake asks the delivery arm to run a cycle now. It is the event-driven wakeup
// for a blocker's state change and for an operator retry; it never blocks.
func (j *attentionWatcherJob) Wake() {
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

// Run delivers answered cards until the context is cancelled.
//
// The ticker is the durable recovery sweep; the wake channel and the store
// notifier are the event-driven wakeups that accelerate delivery on a state
// change (answer committed, session idle, resume/register, dtach attach, hold
// release, retry, wrapper recovery).
func (j *attentionWatcherJob) Run(ctx context.Context) error {
	if j.interval <= 0 {
		return errors.Errorf(ctx, "attention watcher interval must be positive")
	}
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	var notifierCh <-chan struct{}
	if j.notifier != nil {
		ch, unsub := j.notifier.Subscribe()
		defer unsub()
		notifierCh = ch
		j.lastGen = j.notifier.Generation()
	}
	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("attention watcher delivery stopped")
			return nil
		case <-ticker.C:
			j.runCycle(ctx, false)
		case <-j.wake:
			j.runCycle(ctx, true)
		case <-notifierCh:
			if j.notifier != nil && j.notifier.Generation() <= j.lastGen {
				continue
			}
			// A store change wakes the arm without bypassing the waiting backoff
			// gate: the arm's own pending writes also notify, and a forced cycle
			// per write would defeat the bounded backoff.
			j.runCycle(ctx, false)
		}
	}
}

// runCycle runs one delivery cycle and logs-and-continues on failure: one failed
// cycle costs one interval.
func (j *attentionWatcherJob) runCycle(ctx context.Context, force bool) {
	if err := j.deliverOnce(ctx, force); err != nil {
		glog.Warningf("job=attention-watcher action=cycle_error error=%v", err)
	}
	if j.notifier != nil {
		j.lastGen = j.notifier.Generation()
	}
}

// DeliverOnce delivers every answered card that has not yet been delivered.
func (j *attentionWatcherJob) DeliverOnce(ctx context.Context) error {
	return j.deliverOnce(ctx, false)
}

// deliverOnce is DeliverOnce with the wake flag: force skips the waiting
// backoff gate, because an event-driven wake means the blocker's state changed.
func (j *attentionWatcherJob) deliverOnce(ctx context.Context, force bool) error {
	// ⚠️ Fail CLOSED: if the expiry sweep fails, this cycle delivers nothing —
	// an expired time-sensitive answer must never be sent because the sweep
	// could not mark it expired.
	if _, err := j.store.ExpirePendingDeliveries(ctx); err != nil {
		return errors.Wrap(ctx, err, "expire pending deliveries failed")
	}
	snap, err := j.storeSnapshot(ctx)
	if err != nil {
		return err
	}
	now := j.currentDateTimeGetter.Now()
	for _, item := range snap.items {
		if err := ctx.Err(); err != nil {
			return nil
		}
		pending := snap.pending[item.ItemID]
		if pendingBlocksDelivery(pending, now, force) {
			continue
		}
		if !j.deliverable(ctx, item, snap.reports) {
			continue
		}
		if !j.eligible(ctx, item, snap.counts, snap.parks) {
			continue
		}
		j.deliver(ctx, item, snap.reports[item.ItemID], snap.counts[item.ItemID].Count)
	}
	// ⚠️ The snapshot's reports are only current while the notifier generation
	// has not moved. A delivery in the loop above writes the store, so an overdue
	// held card delivered THIS cycle must not be judged by the pre-cycle report —
	// it would read as undelivered and be marked undeliverable and reopened,
	// clearing the delivered answer. Hand the nil map (the per-card Delivery
	// read) whenever the cycle wrote anything, and always when no notifier is
	// wired — without one there is no way to tell whether this cycle wrote.
	var overdueReports map[ItemID]*DeliveryReport
	if j.notifier != nil && j.notifier.Generation() == snap.generation {
		overdueReports = snap.reports
	}
	j.closeOverdueHeld(ctx, snap.items, overdueReports)
	j.prunePending(snap.items)
	return nil
}

// deliverySnapshot is one cycle's store reading: the board items and their
// delivery reports, attempt counts, parks and pending entries. It is cached
// across cycles against the notifier generation, so a tick where the store did
// not change re-reads nothing.
type deliverySnapshot struct {
	generation uint64
	items      Items
	reports    map[ItemID]*DeliveryReport
	counts     map[ItemID]DeliveryAttemptCount
	parks      map[ItemID]DeliveryPark
	pending    map[ItemID]*PendingDelivery
}

// storeSnapshot returns the cycle's store reading, reusing the cached one when
// the notifier generation has not moved since it was taken.
//
// ⚠️ The generation is read BEFORE the reads, never after: a write that lands
// while the reads are in flight bumps the generation past the recorded value,
// so the next cycle re-reads instead of trusting a snapshot that may straddle
// the write. Recording the post-read generation would cache a torn read.
func (j *attentionWatcherJob) storeSnapshot(ctx context.Context) (*deliverySnapshot, error) {
	if j.notifier == nil {
		return j.readSnapshot(ctx, 0)
	}
	generation := j.notifier.Generation()
	if j.snapshot != nil && j.snapshot.generation == generation {
		return j.snapshot, nil
	}
	snap, err := j.readSnapshot(ctx, generation)
	if err != nil {
		return nil, err
	}
	j.snapshot = snap
	return snap, nil
}

// readSnapshot reads the whole per-cycle store state: attempt counts, parks,
// the board with its delivery reports, and the pending entries for those items.
func (j *attentionWatcherJob) readSnapshot(
	ctx context.Context,
	generation uint64,
) (*deliverySnapshot, error) {
	counts, err := j.store.DeliveryAttemptCounts(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read delivery attempt counts failed")
	}
	parks, err := j.store.DeliveryParks(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read delivery parks failed")
	}
	items, reports, err := j.readBoard(ctx)
	if err != nil {
		return nil, err
	}
	// ⚠️ One bulk read for the whole board, not one read transaction per row.
	// ⚠️ Fail CLOSED: a failed pending read is not "no pending entry" — it must
	// not bypass the delivery deadline or the waiting backoff gate.
	pendingByItem, err := j.store.PendingDeliveriesFor(ctx, items)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read pending deliveries failed")
	}
	return &deliverySnapshot{
		generation: generation,
		items:      items,
		reports:    reports,
		counts:     counts,
		parks:      parks,
		pending:    pendingByItem,
	}, nil
}

// pendingBlocksDelivery reports whether the pending-delivery entry stops this
// cycle from delivering the item: expired, past its delivery deadline, or still
// inside its waiting backoff (a forced wake skips only the backoff gate).
func pendingBlocksDelivery(
	pending *PendingDelivery,
	now libtime.DateTime,
	force bool,
) bool {
	if pending == nil {
		return false
	}
	if pending.Status == PendingExpiredBeforeDelivery {
		return true
	}
	if pending.Status != PendingWaiting {
		return false
	}
	// A deadline that passed after the sweep (or without it) also stops the
	// send: never deliver a time-sensitive answer past its validity deadline.
	if pending.ExpiresAt != nil && !now.Time().Before(pending.ExpiresAt.Time()) {
		return true
	}
	return !force && pending.NextAttemptAt != nil &&
		now.Time().Before(pending.NextAttemptAt.Time())
}

// prunePending drops entries for cards the board no longer carries.
//
// ⚠️ It prunes on BOARD MEMBERSHIP, never on this cycle's eligibility. An entry
// whose card is on the board but not eligible right now — `retryDue` withholding
// it, or a park — is the one the next cycle needs the marker for; dropping it
// there would re-type the answer, which is the defect `pending` exists to
// prevent. A card that has left the board can never be delivered again, so its
// entry is the only safe thing to drop, and dropping it is what keeps the map
// from growing for the life of the process.
func (j *attentionWatcherJob) prunePending(items Items) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.pending) == 0 {
		return
	}
	onBoard := make(map[ItemID]struct{}, len(items))
	for _, item := range items {
		onBoard[item.ItemID] = struct{}{}
	}
	for id := range j.pending {
		if _, ok := onBoard[id]; !ok {
			delete(j.pending, id)
		}
	}
}

// closeOverdueHeld is the hold's bounded fallback: an open, answered card whose
// delivery never succeeded must stop being carried past AttentionDeliveryBound.
//
// ⚠️ AMENDED 2026-12-03 — it REOPENS the card, it does not settle or close it.
// Where this used to settle an undelivered held card to `answered` (leaving the
// open set with a dimmed failed marker), it now returns the card to `open` with
// its failure reason on the row, so the operator can see the answer did not
// arrive and answer again. The settle survives only for the delivered-but-still-
// open case, where the answer DID land and the card only needs to leave the open
// set. See [[Attention Item Schema]] § Delivery attempts → The reopen contract.
func (j *attentionWatcherJob) closeOverdueHeld(
	ctx context.Context,
	items Items,
	reports map[ItemID]*DeliveryReport,
) {
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return
		}
		if item.State != OpenState || item.AnsweredAt == nil {
			continue
		}
		if j.heldCardHandledEarly(ctx, item) {
			continue
		}
		if j.currentDateTimeGetter.Now().Time().Before(
			item.AnsweredAt.Time().Add(AttentionDeliveryBound),
		) {
			continue
		}
		j.resolveOverdueHeld(ctx, item, reports[item.ItemID])
	}
}

// resolveOverdueHeld settles, marks or reopens ONE overdue held card: it applies
// the bound's outcome to the card's delivery report.
//
// The report comes from the cycle's already-read DeliveryReports map; only a
// card the map does not carry (a federated row) falls back to the per-card
// Delivery read, which re-opened a store transaction per overdue card per tick.
//
// Extracted from closeOverdueHeld to keep that function inside the gocognit
// ceiling; the decision logic is unchanged.
func (j *attentionWatcherJob) resolveOverdueHeld(
	ctx context.Context,
	item Item,
	report *DeliveryReport,
) {
	if report == nil {
		var err error
		report, err = j.store.Delivery(ctx, item.ItemID)
		if err != nil {
			glog.Warningf(
				"job=attention-watcher action=bound_read_error item=%s error=%v",
				item.ItemID,
				err,
			)
			return
		}
	}
	// ⚠️ A CONFIRMED delivery settles the card before the pending guard: a card
	// whose delivered record exists but whose settle was missed (crash, or a
	// failed SettleAnswer) must not stay open forever behind a waiting entry.
	// settleAnswer marks the pending record delivered too.
	if j.settleDeliveredHeld(ctx, item, report) {
		return
	}
	// The durable pending-delivery entry owns this answer: a waiting answer
	// stays pending for its session, and an expired time-sensitive decision
	// stays preserved for audit — neither is reopened and cleared at the bound.
	pending, pendingErr := j.store.PendingDeliveryFor(ctx, item.ItemID)
	if pendingErr != nil {
		// ⚠️ Fail CLOSED: an unreadable pending record is not "no pending
		// record". Falling through would let the legacy reopen/close path clear
		// an answer that may be waiting.
		glog.Warningf(
			"job=attention-watcher action=bound_pending_read_error item=%s error=%v",
			item.ItemID,
			pendingErr,
		)
		return
	}
	if pending != nil &&
		(pending.Status == PendingWaiting || pending.Status == PendingExpiredBeforeDelivery) {
		return
	}
	// ⚠️ A `sent_unrecorded` card is AMBIGUOUS, not failed: the answer may have
	// arrived. Never mark it undeliverable and never reopen it before
	// reconciliation — that is SC2's contract. Without this the bound reopens
	// a card the marker deliberately left answerable-but-ambiguous.
	if item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return
	}
	// Mark first, but ONLY for a report the reopen predicate accepts: the
	// marker rewrites the carrier, so marking a refuse or a hold would make the
	// next tick misread it. #395's rule keeps an overdue card visible; the
	// reopen below is the extra step for a genuine non-delivery.
	j.markUndeliverableIfOverdue(ctx, item, report, "delivery bound exceeded")
	// ⚠️ NOT settled. Settling here records the card as answered after the
	// bound expires, which is exactly the harm this goal exists to remove: the
	// operator's verdict left the board while the worker was never released,
	// and nothing re-asks. Only a CONFIRMED delivery settles (the branch above);
	// an overdue card is marked undeliverable and stays visible.
	//
	// ⚠️ A RECOVERABLE BLOCKER keeps the answer ACTIVE past the bound: the
	// session exists and may come back, so reopening would clear the answer
	// the returning session still needs. See recoverableBlocker.
	if reopenableReport(report) && !recoverableBlocker(report) {
		j.reopenAfterFailedDelivery(ctx, item, "delivery bound exceeded")
	}
}

// heldCardHandledEarly reports whether a held card is owned elsewhere and so
// must not reach the bound's mark-undeliverable/reopen path:
//   - a live hook invocation owns a permission card's delivery (the bound
//     measures THIS arm's attempts, and this arm never attempts a permission
//     card — age alone is not evidence that the answer went nowhere);
//   - a command-approval card's answer is consumed by the approve-run helper or
//     its executor, never delivered by an arm, so "no attempt = failed delivery"
//     does not apply — handleCommandApprovalHeld settles it when terminal and
//     leaves an approved answer held for the executor;
//   - a card with no deliverable session (a producer label) is settled at once.
func (j *attentionWatcherJob) heldCardHandledEarly(ctx context.Context, item Item) bool {
	if j.claimHeld(ctx, item) {
		return true
	}
	if j.handleCommandApprovalHeld(ctx, item) {
		return true
	}
	return j.settleNonDeliverableHeld(ctx, item)
}

// settleDeliveredHeld settles a held card whose delivery report says delivered
// but which is still OPEN: the arm recorded delivery and died before settling.
func (j *attentionWatcherJob) settleDeliveredHeld(
	ctx context.Context, item Item, report *DeliveryReport,
) bool {
	if report == nil || report.Status != DeliveredStatus {
		return false
	}
	j.settleAnswer(ctx, item)
	return true
}

// handleCommandApprovalHeld owns the held-card sweep for a command-approval
// card and reports whether it handled the card (so the bound's
// mark-undeliverable/reopen path must not run for it).
//
// ⚠️ The answer to a command-approval card is consumed by the approve-run
// helper or its resident executor — it runs the command the card carries —
// never typed into a pane, so `deliverable` skips it and no delivery arm ever
// records an attempt. Without this branch the hold's bound reads that silence
// as a failed delivery and reopens the card, clearing the operator's answer:
// a declined/hidden/skipped answer, which no consumer runs, would reopen
// forever, and an approved answer not yet picked up by the executor would lose
// the operator's `run it`.
//
// Settling rules:
//   - a terminal report settles the card: the helper recorded delivery, or the
//     executor recorded completed / failed / expired (the answer reached its
//     consumer and the command's outcome is known);
//   - an answer that is not the approve label (declined, hidden, skipped)
//     settles at once: nothing will ever run, so the answer is terminal;
//   - an approved answer no consumer has recorded yet stays HELD — the answer
//     is stored on the board for the helper or executor to pick up later, and
//     is never marked undeliverable and never reopened.
func (j *attentionWatcherJob) handleCommandApprovalHeld(ctx context.Context, item Item) bool {
	if !IsCommandApprovalCard(item) {
		return false
	}
	report, err := j.store.Delivery(ctx, item.ItemID)
	if err != nil {
		glog.Warningf(
			"job=attention-watcher action=command_approval_read_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return true
	}
	if commandApprovalTerminal(report) {
		j.settleAnswer(ctx, item)
		return true
	}
	if !commandApprovalAnswerApproved(item) {
		// Declined / hidden / skipped: nothing runs. Record the declined outcome
		// BEFORE settling so the card does not read never_attempted (no arm ever
		// looked) and the lost-answer metric does not count a deliberately
		// declined answer as lost.
		if _, err := j.store.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			CommandApprovalWatcherCarrier,
			DeclinedOutcome,
			"operator answered something other than run it; the command does not run",
			strings.TrimSpace(item.ProducerID.String()),
		); err != nil {
			glog.Warningf(
				"job=attention-watcher action=command_approval_declined_record_error item=%s error=%v",
				item.ItemID,
				err,
			)
			return true
		}
		j.settleAnswer(ctx, item)
	}
	return true
}

// commandApprovalTerminal reports whether the delivery report shows the
// command-approval card's answer reached its consumer and reached an end: the
// helper's delivered record, or the executor's completed / failed / expired
// outcome.
//
// ⚠️ Scoped to the CONSUMER's own carrier and its EFFECTIVE OUTCOME, never the
// derived Status. Status can be overridden from the item's shape (a
// `not_deliverable` card reads not_deliverable whatever its outcome), so a
// status read would settle an approved card on the executor's first `approved`
// attempt — clearing it out of the open set the executor reads before the
// command ever runs. An unscoped read would also settle on an attempt no
// consumer wrote (a legacy watcher-arm `failed` record from the old pane
// delivery). approved, accepted and executing are in-flight: the card stays
// held while the executor advances it.
func commandApprovalTerminal(report *DeliveryReport) bool {
	if report == nil {
		return false
	}
	switch report.Carrier {
	case CommandApprovalHelperCarrier:
		return report.Outcome == DeliveredOutcome
	case CommandApprovalExecutorCarrier:
		switch report.Outcome {
		case CompletedOutcome, FailedOutcome, ExpiredOutcome:
			return true
		}
	case CommandApprovalWatcherCarrier:
		return report.Outcome == DeclinedOutcome
	}
	return false
}

// settleNonDeliverableHeld settles a held card that no delivery arm can ever
// settle: a producer label (`stalled-tab:<slug>`, `keeper-census`) is not a
// session id, so no pane or headless worker can receive the answer. Settling it
// at once lets the producer's poll read ANSWERED — these are the legacy held
// cards from before `holdsAnswer` exempted them (measured 2026-12-16: 135
// cards, 85 of them stalled-tab restart cards).
//
// ⚠️ Extracted from closeOverdueHeld to keep that function inside the
// gocognit ceiling; the decision is one predicate, `itemHasNoDeliverableSession`.
func (j *attentionWatcherJob) settleNonDeliverableHeld(ctx context.Context, item Item) bool {
	if !itemHasNoDeliverableSession(item) {
		return false
	}
	j.settleAnswer(ctx, item)
	return true
}

// eligible reports whether an item may be attempted NOW, applying the backoff
// and the park.
//
// ⚠️ The park is a LIVENESS gate, never a verdict class. `refuse` and `no-pane`
// both describe a session whose process may come back — a reaped headless worker
// is `no-pane` and resumable, and an exited tab session is `refuse` — so the
// re-open turns on SessionLivenessChecker, not on which verdict parked the item.
// Gating on the verdict instead would abandon exactly the population the
// headless arm exists to serve.
func (j *attentionWatcherJob) eligible(
	ctx context.Context,
	item Item,
	counts map[ItemID]DeliveryAttemptCount,
	parks map[ItemID]DeliveryPark,
) bool {
	park, parked := parks[item.ItemID]
	if parked {
		sessionID, ok := itemSessionID(ctx, item)
		if !ok || !j.parkReleased(ctx, park, sessionID) {
			return false
		}
		// Live again: the park is over. Clearing it also forgets the attempts
		// that earned it, so the item starts a fresh backoff cycle instead of
		// re-parking on the old count the next time round.
		if err := j.store.ClearDeliveryPark(ctx, item.ItemID); err != nil {
			glog.Warningf(
				"job=attention-watcher action=reopen_error item=%s error=%v",
				item.ItemID,
				err,
			)
			return false
		}
		glog.V(2).Infof(
			"job=attention-watcher action=reopen item=%s attempts=%d verdict=%s reason=%q",
			item.ItemID,
			park.Attempts,
			park.Verdict,
			park.Reason,
		)
		return true
	}
	count, ok := counts[item.ItemID]
	if !ok || count.Count == 0 {
		return true
	}
	if count.Count >= DeliveryAttemptParkThreshold {
		// The threshold was reached but no park record exists — the process died
		// between the attempt and the park write. Park now rather than attempt a
		// ninth time.
		j.park(ctx, item, count)
		return false
	}
	return !j.currentDateTimeGetter.Now().Time().Before(
		count.LastAttemptedAt.Time().Add(DeliveryAttemptBackoff),
	)
}

// sessionPaneResolver is the carrier's wrapper session→pane lookup. The park
// release check uses it to tell a live-but-detached dtach session — process
// alive, no attached pane — from one whose pane resolves again. Scripted test
// carriers may omit it; a no-pane park then stays parked rather than release on
// liveness alone.
type sessionPaneResolver interface {
	SessionPane(ctx context.Context, sessionID string) SessionPaneResult
}

// parkReleased reports whether a parked item's blocker has cleared.
//
// ⚠️ The release keys on the BLOCKER, not on session liveness alone. A
// live-but-detached dtach session is live by every registry check, so a liveness
// gate released its park every tick, the carrier refused it again with `no pane
// on …`, and the count climbed back to the threshold — a loop whose park never
// reflected the missing pane.
//
//   - `no pane on …`: release only when the wrapper resolves the session's pane
//     again (`SessionPane` returns Found). A dead session stays parked, as it
//     did before.
//   - exited (`has no live process with a tty`, `ended its turn and its process
//     exited`, `is pane-less and its process exited`), a busy/retry park, and any
//     other blocker: today's rule — release when the session is live.
func (j *attentionWatcherJob) parkReleased(
	ctx context.Context,
	park DeliveryPark,
	sessionID string,
) bool {
	if !j.store.IsSessionLive(ctx, sessionID) {
		return false
	}
	if !parkIsNoPaneBlocker(park.Reason) {
		return true
	}
	resolver, ok := j.carrier.(sessionPaneResolver)
	if !ok {
		return false
	}
	return resolver.SessionPane(ctx, sessionID).Found
}

// parkIsNoPaneBlocker reports whether the park's reason names a missing pane —
// the detached-dtach / pane-gone blocker — rather than an exited process or a
// busy composer.
func parkIsNoPaneBlocker(reason string) bool {
	return strings.Contains(strings.ToLower(reason), noPaneReasonPrefix)
}

// readBoard reads the board and its delivery reports under storeReadTimeout.
//
// ⚠️ The bound is scoped to the READS, not to the whole cycle: the delivery loop
// below types into panes, which has its own per-call bound, and wrapping that in
// a shared two-second deadline would cut a legitimate delivery.
//
// ⚠️ On a bound the read fails into a log line rather than wedging the arm: the
// error returns to DeliverOnce's caller, whose Run loop logs it and continues on
// the next tick.
func (j *attentionWatcherJob) readBoard(
	ctx context.Context,
) (Items, map[ItemID]*DeliveryReport, error) {
	readCtx, cancel := context.WithTimeout(ctx, storeReadTimeout)
	defer cancel()
	items, err := j.store.ReadBoard(readCtx)
	if err != nil {
		return nil, nil, errors.Wrap(ctx, err, "read board failed")
	}
	// ⚠️ The reports for THESE items, not DeliveryAttempts. That read scans the
	// whole attempts bucket, which has no delete path and so grows with every card
	// the store has ever held — an unbounded scan on a two-second tick. Measured
	// 2026-11-16 after the other arms were fixed: it was the largest single CPU
	// consumer left in the process, 24 % of a 25 s profile.
	reports, err := j.store.DeliveryReports(readCtx, items)
	if err != nil {
		return nil, nil, errors.Wrap(ctx, err, "read delivery reports failed")
	}
	return items, reports, nil
}

// deliverable reports whether the item is an answered card this arm should carry.
func (j *attentionWatcherJob) deliverable(
	ctx context.Context,
	item Item,
	reports map[ItemID]*DeliveryReport,
) bool {
	if (item.State != AnsweredState && item.State != OpenState) || item.AnsweredAt == nil {
		// ⚠️ The HOLD: an answered card stays OPEN until an arm observes delivery,
		// so this arm must carry an OpenState item that carries an answer. An
		// OpenState item with no answer is still not ours.
		return false
	}
	// ⚠️ A `sent_unrecorded` answer may already be inside the session: nothing
	// resends it before reconciliation, whatever the pending backoff says.
	if item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return false
	}
	// ⚠️ A command-approval card's answer is consumed by the approve-run helper
	// or its executor — it runs the command the card carries — and is never
	// typed into a pane as prose. Carrying it here would race the executor and
	// write failed attempts against a session that is waiting on the helper.
	// handleCommandApprovalHeld owns its settling and hold bound.
	if IsCommandApprovalCard(item) {
		return false
	}
	// ⚠️ A card with no deliverable session has nothing for an arm to type into:
	// its target is a producer label (`stalled-tab:<slug>`, `keeper-census`), not
	// a session id. Leaving it in the delivery path only records `failed` attempts
	// against a target no arm can resolve; the producer drains the answer by poll.
	if itemHasNoDeliverableSession(item) {
		return false
	}
	// An approved compact card is the TRIO's answer, not prose. This arm would
	// type the picked label as a message ("Operator answer, … Compact now [id]"),
	// which starts with "Operator" rather than "/", so the session would read it
	// as a message and dispatch nothing while the trio compacted underneath it.
	// A DECLINED compact card is not owned here and still delivers as prose.
	if compactTrioOwns(item) {
		return false
	}
	// The originate arm settled this one; the session has already moved on.
	if item.AnsweredBy == attentionWatcherAnsweredBy {
		return false
	}
	if report, ok := reports[item.ItemID]; ok && report != nil {
		if report.Status == DeliveredStatus {
			return false
		}
		// ⚠️ A RETRYING record is this arm's own footprint, not a failed delivery,
		// so it does not space the next attempt. Gating on it would turn a
		// composer busy for a few seconds into a five-minute delay, and the loop
		// it would be bounding is already bounded by the undeliverable marker,
		// which writes a `failed` record at AttentionDeliveryBound and does space
		// every attempt after that.
		// ⚠️ The submit-intent reconcile's own unproven wait marker is not a
		// failed delivery either: it keeps the reconciliation running every
		// cycle so the answer is decided as soon as the session state changes.
		if report.Status != RetryingStatus && !isSubmitIntentUnproven(report) &&
			!j.retryDue(item, report.AttemptedAt) {
			return false
		}
		// ⚠️ A failure of THIS answer is retried, but not on the next tick. See
		// AttentionDeliveryRetryBackoff: without this gate a card that can never
		// be carried is re-attempted every two seconds for the life of the
		// process, and each attempt is a durable write that wakes the board.
		// `retryDue` ignores any record written before the item was answered, so
		// another arm's earlier judgement never delays the operator's answer.
	}
	if _, ok := itemSessionID(ctx, item); !ok {
		return false
	}
	// A hook menu card is answered by KEYSTROKES into its open menu, not by a
	// prose line — typing text there would submit it into whatever prompt the
	// session is showing. The menu arm owns those; this arm must not race it.
	if _, ok := MenuQuestionsOf(ctx, item); ok {
		return false
	}
	// ⚠️ The Stop-hook pointer route owns an answer it has claimed or consumed:
	// the session reads it through `attention-ask poll`, so the idle typed route
	// must not type the same answer as well (at most once across routes). Checked
	// LAST — the store reads behind it cost a View per item, so only items that
	// would otherwise be delivered pay for them.
	if j.pointerRouteOwns(ctx, item) {
		return false
	}
	_, ok := deliveryText(item)
	return ok
}

// deliverPermissionHeadless is the only carrier this arm gives a permission
// card: the headless deliverer, which writes the verdict to the wrapper's stdin.
//
// A tab session's prompt is released by its own hook, so this arm has nothing to
// do for it — and must do nothing, because typing the verdict into the pane is
// the defect this split removes. A card the headless arm cannot carry keeps its
// hold and is settled by the held-card sweep once the hook's claim is gone.
func (j *attentionWatcherJob) deliverPermissionHeadless(ctx context.Context, item Item) {
	if j.headless == nil || !j.headless.DeliverHeadless(ctx, item).Delivered() {
		return
	}
	// ⚠️ Settle on a successful headless delivery: the hold keeps a permission
	// card open until delivery, and this arm is the one that reached the worker.
	j.settleAnswer(ctx, item)
}

// claimHeld reports whether a live hook invocation is still waiting on the card.
//
// A nil claim store answers false — the process cannot tell, so the sweep
// behaves as it always did. A failed read answers TRUE (held): reading it as
// "not held" would settle a card a live hook is about to deliver and mark it
// undeliverable, so the failure must leave the card to the next sweep.
func (j *attentionWatcherJob) claimHeld(ctx context.Context, item Item) bool {
	if j.claims == nil || item.AnswerMechanism != PermissionAnswerMechanism {
		return false
	}
	claim, err := j.claims.LiveClaim(ctx, item.ItemID)
	if err != nil {
		return true
	}
	return claim != nil
}

// deliver carries one answer and records what it observed.
// deliveryFor returns this card's live delivery entry, creating it once.
//
// ⚠️ The entry MUST outlive the cycle. `TypeIntoPane` records the pending line
// and the transcript byte mark on the entry it is given, and both are the
// at-most-once proof the next cycle needs — on a fresh struct they are written
// and thrown away, and every backoff re-types the answer. See the `pending`
// field's note for the measurement.
//
// Pane 0 makes the carrier resolve the pane from the session's own tty, which is
// the correct path for a card whose recorded pane was never ours.
//
// ⚠️ PriorAttempt is set from the DURABLE report, not from the in-process map:
// the map is empty after a restart, so it cannot answer "did a previous process
// already type this answer?". The report can — retrying/failed mean an arm
// looked, never_attempted/pre_trail_unknown mean none did — and the carrier uses
// it to widen the fresh-entry transcript search. See PaneDelivery.PriorAttempt.
func (j *attentionWatcherJob) deliveryFor(
	item Item,
	sessionID string,
	report *DeliveryReport,
) *PaneDelivery {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pending == nil {
		j.pending = make(map[ItemID]*PaneDelivery, 1)
	}
	delivery, ok := j.pending[item.ItemID]
	if !ok {
		delivery = &PaneDelivery{}
		j.pending[item.ItemID] = delivery
	}
	delivery.SessionID = sessionID
	delivery.StoreItemID = string(item.ItemID)
	delivery.AnswerMechanism = item.AnswerMechanism
	delivery.Answerer = ""
	if IsManagerAnswered(item) {
		delivery.Answerer = ManagerAnswerer
	}
	delivery.AnswerStamp = ""
	if item.AnsweredAt != nil {
		delivery.AnswerStamp = item.AnsweredAt.Time().UTC().Format(time.RFC3339)
	}
	delivery.AnswerID = item.AnswerID
	delivery.PriorAttempt = report != nil && report.Status != "" &&
		report.Status != NeverAttemptedStatus && report.Status != PreTrailUnknownStatus
	return delivery
}

// logDelivery logs one delivery attempt's verdict and, on a refusal, whether the
// session runs under dtach and which terminal holds its attach client, so the
// share a socket fix covers can be read from the log without a later trace.
func (j *attentionWatcherJob) logDelivery(
	ctx context.Context,
	item Item,
	sessionID string,
	verdict DeliveryVerdict,
	reason string,
) {
	if !glog.V(2) {
		return
	}
	dtach, terminal := false, ""
	if describer, ok := j.carrier.(DeliveryTargetDescriber); ok {
		dtach, terminal = describer.DeliveryTarget(ctx, sessionID, verdict)
	}
	glog.V(2).Infof(
		"job=attention-watcher action=deliver item=%s verdict=%s reason=%q dtach=%t terminal=%q",
		item.ItemID,
		verdict,
		reason,
		dtach,
		terminal,
	)
}

// forget drops a card's delivery entry once nothing more can be carried.
//
// It is called on the two terminal verdicts only. A `retry` and a `no-pane`
// keep their entry — that is the whole point — and a `refuse` keeps it too,
// because the answer is still pending and a resumed session may yet receive it.
func (j *attentionWatcherJob) forget(itemID ItemID) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.pending, itemID)
}

func (j *attentionWatcherJob) deliver(
	ctx context.Context,
	item Item,
	report *DeliveryReport,
	existingCount int,
) {
	// ⚠️ A `permission` card's answer is released through the asking session's
	// own hook — the claim, then the store read — and NEVER typed into a pane.
	// A permission prompt is not answered by a prose line, and a line typed into
	// a prompt that has since been replaced submits the wrong verdict. The
	// headless arm is the only path that may still carry it, because it writes to
	// the wrapper's stdin rather than to a pane.
	if item.AnswerMechanism == PermissionAnswerMechanism {
		j.deliverPermissionHeadless(ctx, item)
		return
	}
	sessionID, ok := itemSessionID(ctx, item)
	if !ok {
		return
	}
	text, ok := deliveryText(item)
	if !ok {
		return
	}
	delivery := j.deliveryFor(item, sessionID, report)
	// ⚠️ The session may already have READ this answer through the Stop-hook
	// pointer's `attention-ask poll <id>`: settle on the transcript's poll
	// ANSWERED result and type nothing (see settlePointerPoll).
	if j.settlePointerPoll(ctx, item, sessionID) {
		return
	}
	// ⚠️ A persisted submit intent with NO recorded outcome is reconciled BEFORE
	// any resend: the transcript decides delivered (settle, no keystroke) or not
	// delivered (recorded first, then the resend proceeds). See SC6.
	if j.reconcileSubmitIntent(ctx, item, sessionID, report, delivery) {
		return
	}
	verdict, reason := j.carrier.TypeIntoPane(ctx, delivery, text, false)
	j.logDelivery(ctx, item, sessionID, verdict, reason)
	// Another delivery holds the session: the answer stays pending as it was, and
	// the attempt spends no budget and starts no overdue handling.
	if verdict == DeliveryBusy {
		j.setPendingWaiting(ctx, item, PendingReasonForVerdict(verdict, reason), reason)
		return
	}
	// Zero-send conditions: an ambiguous or reused TTY, or an unreadable hold
	// state, sends nothing and records no attempt — the decision is preserved
	// with its named reason code.
	if code, zeroSend := zeroSendReasonCode(reason); zeroSend {
		j.setPendingWaiting(ctx, item, code, reason)
		return
	}
	// ⚠️ A waiting state does not spend the failure-attempt budget: the attempt
	// counter is not incremented while the blocker holds.
	waiting := isWaitingVerdict(verdict, reason)
	count := existingCount
	if !waiting {
		// ⚠️ Counted BEFORE the verdict switch, and for EVERY non-waiting verdict.
		// The `no-pane` and `retry` arms write no attempt record — they are the
		// population that loops forever, because no carrier can reach them — so a
		// counter that incremented only on an observed outcome would read ~1 per
		// window while the loop it exists to bound ran untouched.
		count = j.recordAttemptCount(ctx, item, verdict, reason)
	}
	switch verdict {
	case DeliveryOK:
		j.recordAttempt(ctx, item, DeliveredOutcome, "", sessionID)
		// ⚠️ Settle AFTER the delivered record is durable: the record is the
		// evidence the card left the open set only once delivery was observed.
		j.settleAnswer(ctx, item)
		// Signal only after the delivered outcome is on record: the durable
		// DeliveryReport is the dedupe state the next tick reads.
		if j.signaller != nil {
			j.signaller.Signal(ctx, sessionID, item)
		}
		// Delivered: any park is over, and the count it took is moot.
		j.clearPark(ctx, item)
		// Delivered: the entry's marker has done its job and must not be reused
		// by a later answer for the same card.
		j.forget(item.ItemID)
	case DeliveryRefuse:
		j.refuse(ctx, item, sessionID, count, reason)
		if waiting {
			j.setPendingWaiting(ctx, item, PendingReasonForVerdict(verdict, reason), reason)
		} else if err := j.store.MarkPendingDeliveryCancelled(ctx, item.ItemID); err != nil {
			glog.Warningf(
				"job=attention-watcher action=pending_cancel_error item=%s error=%v",
				item.ItemID,
				err,
			)
		}
	case DeliveryNoPane:
		// ⚠️ A pane-less session is not a failing carrier — it is the normal
		// shape for every headless `sdk-cli` worker, which has no pane by
		// construction. Recording nothing here is what dropped the operator's
		// answer; the wrapper owns that child's stdin, so the turn goes there.
		if j.headless != nil && j.headless.DeliverHeadless(ctx, item).Delivered() {
			// ⚠️ Settle on a successful headless delivery too: the hold keeps a
			// permission card open until delivery, and the headless arm is the one
			// that reaches a pane-less worker. Without this the held card would stay
			// open forever after the wrapper delivered it.
			j.settleAnswer(ctx, item)
		} else {
			j.setPendingWaiting(ctx, item, PendingReasonForVerdict(verdict, reason), reason)
		}
	case DeliveryRetry:
		j.handleDeliveryRetry(ctx, item, report, reason, waiting, count)
	default:
		// `resolved`: the gate was already gone — nothing left to deliver. It is
		// still counted and still parked at the threshold, because a verdict that
		// never resolves is the same hot loop under another name.
		//
		// ⚠️ It is also RECORDED, because the arm DID look. Without a record the
		// card closed carrying nothing but the close's own `watcher:gate-resolved`
		// backfill, and `countLostAnswer` read that as an answer no arm ever picked
		// up — so a cleared gate was counted as a lost answer. `held` is the honest
		// outcome (nothing went wrong; there was nothing left to deliver) and it is
		// the outcome the menu arm writes for this same verdict, so the two arms do
		// not disagree about what `resolved` means. Measured 2026-11-19: two live
		// closes, 3a5a4ab9… and f3a96f81….
		j.recordAttempt(ctx, item, HeldOutcome, "", sessionID)
		j.maybePark(ctx, item, count, verdict, reason)
		if err := j.store.MarkPendingDeliveryCancelled(ctx, item.ItemID); err != nil {
			glog.Warningf(
				"job=attention-watcher action=pending_cancel_error item=%s error=%v",
				item.ItemID,
				err,
			)
		}
		// The gate is gone: there is nothing left for this entry to guard.
		j.forget(item.ItemID)
	}
}

// isWaitingVerdict reports whether a delivery verdict names a waiting state: a
// recoverable blocker the session can come back from. A waiting state does not
// spend the failure-attempt budget and keeps the active answer pending.
func isWaitingVerdict(verdict DeliveryVerdict, reason string) bool {
	if isUncertainDelivery(reason) {
		return false
	}
	switch verdict {
	case DeliveryRetry, DeliveryNoPane:
		return true
	case DeliveryRefuse:
		return IsWaitingReason(reason)
	default:
		return false
	}
}

// pendingBackoff returns the bounded exponential backoff with jitter for a
// waiting answer: base 2 s, doubled per consecutive failure up to a 5-minute
// cap, with jitter in [0, base/2]. now is the injected clock's instant, never
// time.Now — the jitter is derived from it so a spec can move the clock.
func pendingBackoff(consecutive int, now time.Time) time.Duration {
	const base = 2 * time.Second
	backoff := base
	for i := 0; i < consecutive && backoff < AttentionDeliveryRetryBackoff; i++ {
		backoff *= 2
	}
	if backoff > AttentionDeliveryRetryBackoff {
		backoff = AttentionDeliveryRetryBackoff
	}
	jitter := time.Duration(now.UnixNano() % int64(backoff/2+1))
	return backoff + jitter
}

// setPendingWaiting records that the item's answer is still waiting on the
// named blocker, with the next attempt time.
//
// ⚠️ The backoff exponent is the pending entry's own WaitingCount, NOT the
// failure-attempt counter: a waiting verdict deliberately does not increment
// the attempt counter, so reading it here left the backoff frozen at its 2 s
// base forever.
func (j *attentionWatcherJob) setPendingWaiting(
	ctx context.Context,
	item Item,
	code PendingReasonCode,
	reason string,
) {
	consecutive := 0
	if pending, err := j.store.PendingDeliveryFor(ctx, item.ItemID); err == nil && pending != nil {
		consecutive = pending.WaitingCount
	}
	now := j.currentDateTimeGetter.Now().Time()
	next := libtime.DateTime(now.Add(pendingBackoff(consecutive, now)))
	if err := j.store.SetPendingDeliveryWaiting(ctx, item.ItemID, code, reason, &next); err != nil {
		glog.Warningf(
			"job=attention-watcher action=pending_waiting_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
}

// refuse handles a pane refusal.
//
// ⚠️ A refusal is not always undeliverable. When the session is gone the pane
// carrier reports "no live process with a tty" and the answer used to be
// refused for good, although the wrapper can resume an exited session by id.
// The resume verdict comes from the spawn ledger and the transcript's last
// entrypoint (see CanResume); a session that cannot be resumed keeps its
// refusal, and the reason names the missing record so the operator sees why on
// the first attempt.
//
// The retry bound is unchanged: the attempt was counted before this call, so a
// card that stays undeliverable backs off and parks like any other refusal.
func (j *attentionWatcherJob) refuse(
	ctx context.Context,
	item Item,
	sessionID string,
	count int,
	reason string,
) {
	headlessRefusal := "the headless resume arm is not configured"
	if j.headless != nil {
		check := j.headless.CanResume(ctx, sessionID)
		switch {
		case check.OK:
			if j.headless.DeliverHeadless(ctx, item).Delivered() {
				// Settle on a successful resume-delivery, for the same reason the
				// DeliveryNoPane branch does: a held permission card must leave the open
				// set once the headless arm carried it.
				j.settleAnswer(ctx, item)
				return
			}
			// Still pending: the headless arm logged why. The attempt is already
			// counted, so the park bound applies here too.
			j.maybePark(ctx, item, count, DeliveryRetry, "headless resume pending: "+reason)
			return
		case check.Retry:
			// The evidence could not be read — unknown, not missing. Retry within
			// the item's bound rather than refusing the answer for good.
			j.maybePark(ctx, item, count, DeliveryRetry, "headless resume pending: "+check.Reason)
			return
		default:
			headlessRefusal = check.Reason
		}
	}
	reason += " — and the session cannot be resumed through the headless path: " + headlessRefusal
	glog.V(2).Infof(
		"job=attention-watcher action=refuse_unresumable item=%s reason=%q",
		item.ItemID,
		reason,
	)
	j.recordAttempt(ctx, item, FailedOutcome, reason, sessionID)
	j.maybePark(ctx, item, count, DeliveryRefuse, reason)
}

// recordAttemptCount bumps how many times this item's answer has been tried and
// returns the new total.
//
// ⚠️ Logged rather than returned, for the same reason recordAttempt is: the
// attempt has already happened, and a missing counter must not be reported as a
// failed delivery. A failed write returns 0, which never reaches the park
// threshold — the item is retried rather than parked on an unrecorded attempt.
func (j *attentionWatcherJob) recordAttemptCount(
	ctx context.Context,
	item Item,
	verdict DeliveryVerdict,
	reason string,
) int {
	count, err := j.store.RecordAttemptCount(ctx, item.ItemID, verdict, reason)
	if err != nil {
		glog.Warningf(
			"job=attention-watcher action=attempt_count_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return 0
	}
	return count
}

// maybePark parks an item that has exhausted its attempts.
func (j *attentionWatcherJob) maybePark(
	ctx context.Context,
	item Item,
	count int,
	verdict DeliveryVerdict,
	reason string,
) {
	if count < DeliveryAttemptParkThreshold {
		return
	}
	j.park(ctx, item, DeliveryAttemptCount{
		ItemID:      item.ItemID,
		Count:       count,
		LastVerdict: verdict,
		LastReason:  reason,
	})
}

// park writes the park record, logging rather than failing: the attempt has
// already happened, and a missing park only costs one more cycle.
func (j *attentionWatcherJob) park(
	ctx context.Context,
	item Item,
	count DeliveryAttemptCount,
) {
	verdict := count.LastVerdict
	if verdict == "" {
		verdict = DeliveryRetry
	}
	reason := count.LastReason
	if reason == "" {
		// Only reachable from the crash-recovery branch on a count record whose
		// reason was never written. A park must still name why it stopped, and an
		// empty reason would fail Validate and leave the item attempted-never,
		// parked-never.
		reason = "attempt threshold reached without a recorded verdict"
	}
	park := DeliveryPark{
		ItemID:   item.ItemID,
		Verdict:  verdict,
		Reason:   reason,
		Attempts: count.Count,
		ParkedAt: j.currentDateTimeGetter.Now(),
	}
	if err := j.store.ParkDelivery(ctx, park); err != nil {
		glog.Warningf(
			"job=attention-watcher action=park_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return
	}
	glog.V(2).Infof(
		"job=attention-watcher action=park item=%s verdict=%s attempts=%d reason=%q",
		item.ItemID,
		park.Verdict,
		park.Attempts,
		park.Reason,
	)
}

// clearPark ends a park on a delivered item, logging rather than failing.
func (j *attentionWatcherJob) clearPark(ctx context.Context, item Item) {
	if err := j.store.ClearDeliveryPark(ctx, item.ItemID); err != nil {
		glog.Warningf(
			"job=attention-watcher action=clear_park_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
}

// settleAnswer moves a held card from open to answered once delivery was
// observed, logging rather than failing: the answer has already reached the
// session, and a failed settle only leaves the card on the board one more tick.
func (j *attentionWatcherJob) settleAnswer(ctx context.Context, item Item) {
	if item.State == OpenState {
		if _, err := j.store.SettleAnswer(ctx, item.ItemID); err != nil {
			glog.Warningf(
				"job=attention-watcher action=settle_error item=%s error=%v",
				item.ItemID,
				err,
			)
			return
		}
	}
	if err := j.store.MarkPendingDeliveryDelivered(ctx, item.ItemID); err != nil {
		glog.Warningf(
			"job=attention-watcher action=pending_delivered_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
	glog.V(2).Infof("job=attention-watcher action=settled item=%s", item.ItemID)
}

// recordRetry writes the trail entry for an answer this arm looked at and could
// not carry yet, so the card is never closeable as `never_attempted`.
//
// ⚠️ This is the fix for the defect the lost-answer counter was reading as a
// delivery-arm failure. The counter counts an answered+closed card with NO
// attempt record, and a retry wrote no record at all — so a busy composer, an
// undrawn menu or a wrapper mid-turn produced a card that closed reading *no arm
// ever looked at this answer*. Measured 2026-11-18: 14 of 24 counted losses in
// 12.7 h, every one of them a card an arm was actively retrying.
//
// ⚠️ Exactly ONE retry record per answer. The guard's question is *has any arm
// other than the close recorded a look at THIS answer?* — and the close's own
// backfill (`watcher:gate-resolved`) does not count as an arm, because it is
// written precisely BECAUSE no arm had. So the record is written when the trail
// is empty or carries only that backfill, and skipped once this arm's own retry,
// the undeliverable marker, or another arm's record is there:
//
//   - skipping the marker matters most — it is the LATER record, and overwriting
//     it with a retry would demote a card past the bound back to "still trying",
//     un-space the backoff and start the write loop this guard exists to prevent;
//   - skipping another arm's `failed`/`held` record matters for the same reason:
//     that record already proves an arm looked, which is the whole fact this
//     write exists to establish.
//
// The write-amplification half is not theoretical: the retry loop runs every
// AttentionWatcherDeliveryInterval for as long as the card lives, and one durable
// write per cycle is the hot loop AttentionDeliveryRetryBackoff was introduced to
// stop (measured 2026-11-16: ~20 attempt-writes a second across ~40 stuck cards,
// 13.7 % of the process's CPU). The undeliverable marker takes the record over at
// AttentionDeliveryBound, after which the backoff spaces every attempt.
//
// ⚠️ A record written BEFORE the item was answered says nothing about this
// answer — it is another arm's earlier judgement about a gate that was still
// open — so the guard compares against AnsweredAt, exactly as retryDue does.
func (j *attentionWatcherJob) recordRetry(
	ctx context.Context,
	item Item,
	report *DeliveryReport,
	reason string,
) {
	if report != nil && report.AttemptedAt != nil &&
		(item.AnsweredAt == nil ||
			!report.AttemptedAt.Time().Before(item.AnsweredAt.Time())) &&
		report.Carrier != attentionCloseCarrier &&
		report.Carrier != "" {
		return
	}
	glog.V(2).Infof(
		"job=attention-watcher action=retry_recorded item=%s",
		item.ItemID,
	)
	retryTarget, _ := itemSessionID(ctx, item)
	j.recordAttemptAs(
		ctx, item, attentionWatcherRetryCarrier, RetriedOutcome, reason, retryTarget,
	)
	j.noteAttemptReason(ctx, item, reason)
}

// reopenableReport reports whether a delivery report describes a genuine
// non-delivery, which is the only shape that may be reopened.
//
// ⚠️ Three shapes reopen, and each exclusion is a real case:
//   - `never_attempted` — no arm ever looked, post-epoch. Provable.
//   - `retrying` whose attempt the wrapper did NOT accept — a genuine pane retry
//     (busy/unreadable composer). ⚠️ A retrying answer the wrapper ACCEPTED is
//     inside the wrapper; reopening re-posts it and hits the already-answered
//     guard (409). #395's accepted phase is what makes this decidable.
//   - `failed` under the watcher's own undeliverable carrier — the bound's
//     marker for a genuine non-delivery. ⚠️ A `failed` a `DeliveryRefuse` wrote
//     is a verdict on the answer (the wrapper refuses it again), so the carrier,
//     not the status, separates them.
//
// `held` (a deliberate hold or the carrier's `resolved` verdict), `delivered`,
// `accepted` and `pre_trail_unknown` never reopen. A nil report (the read
// failed) is not evidence of a non-delivery either.
func reopenableReport(report *DeliveryReport) bool {
	if report == nil {
		return false
	}
	switch report.Status {
	case NeverAttemptedStatus:
		return true
	case RetryingStatus:
		// A store-derived `retrying` report never carries an acceptance: an
		// accepted attempt reads `accepted` (see deriveDeliveryReport), so a
		// retrying card is a genuine pane retry. No `Accepted == nil` check is
		// reachable here.
		return true
	case FailedStatus:
		// ⚠️ A `failed` the watcher's BOUND wrote is a genuine non-delivery and
		// may reopen. A `failed` a REFUSE wrote is a verdict on the answer — the
		// wrapper will refuse it again — so it must not re-ask forever. The
		// carrier is what tells them apart.
		return report.Carrier == attentionWatcherUndeliverableCarrier
	default:
		// held, delivered, accepted, pre_trail_unknown: never reopen.
		return false
	}
}

// recoverableBlocker reports whether a delivery report describes a blocker the
// session can recover from — the session exists and may come back — so the
// answer must stay the ACTIVE answer past AttentionDeliveryBound instead of
// being reopened and cleared.
//
// A busy or unreadable composer (`retrying`) is recoverable, as is a `failed`
// report whose reason names a session that can return: a detached dtach session
// with no attached pane (`no pane on `), an exited process, or a resumable
// pane-less headless worker. The checks are case-insensitive substrings because
// the reasons are the carriers' own words.
func recoverableBlocker(report *DeliveryReport) bool {
	if report == nil {
		return false
	}
	if report.Status == RetryingStatus || report.Status == HeldStatus {
		// busy / wrapper unreachable (retrying) and operator-held (held).
		return true
	}
	if report.Status != FailedStatus {
		return false
	}
	return IsWaitingReason(report.Reason)
}

// markUndeliverableIfOverdue records the terminal `failed` marker for an answer
// that has sat in a retry loop past AttentionDeliveryBound.
//
// ⚠️ It MARKS, it does not stop and it does not settle. This is the marker half
// of the bound, kept exactly as #395 landed it: an overdue card is marked failed
// and left visible. The REOPEN half (return the card to `open`) is the next
// step and belongs to the reopen contract, not to this marker.
func (j *attentionWatcherJob) markUndeliverableIfOverdue(
	ctx context.Context,
	item Item,
	report *DeliveryReport,
	reason string,
) {
	if item.AnsweredAt == nil {
		return
	}
	// ⚠️ Never overwrite a `sent_unrecorded` marker with a failure: the answer may
	// have arrived, and the marker is SC2's ambiguous state, not a failure.
	if item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return
	}
	// ⚠️ A RECOVERABLE BLOCKER is not a genuine non-delivery: the session exists
	// and may come back, so the answer must stay ACTIVE past the bound. Marking
	// would rewrite the carrier to `undeliverable`, replace the blocker's own
	// reason, and make the next tick read `failed`+undeliverable and reopen the
	// card. Leave the report (and its reason) exactly as the arm recorded it.
	if recoverableBlocker(report) {
		return
	}
	// The marker is written because the bound ran out, so the bound is its cause
	// when the arm's last verdict carried no words of its own — a failed record
	// with no reason is refused by the store.
	if strings.TrimSpace(reason) == "" {
		reason = "delivery bound " + AttentionDeliveryBound.String() + " exceeded"
	}
	// ⚠️ THE MARKER MUST NOT OVERWRITE A VERDICT IT CANNOT REPRESENT. The carrier
	// is the reopen predicate's discriminator, and this marker rewrites the
	// carrier to `undeliverable`. If it marked a REFUSE (`failed` under the plain
	// carrier), a `held` card or a `pre_trail_unknown` one, the NEXT tick would
	// read `failed` + undeliverable and reopen a verdict that must never be
	// re-asked — measured by the local review on #399 (refuse reopened one tick
	// after the bound). So the marker is scoped to exactly the reports the reopen
	// predicate accepts; everything else is left as the arm recorded it.
	if !reopenableReport(report) {
		return
	}
	answeredAt := item.AnsweredAt.Time()
	if j.currentDateTimeGetter.Now().Time().Before(answeredAt.Add(AttentionDeliveryBound)) {
		return
	}
	// ⚠️ An OPERATOR dismissal is "already marked" too. Without it, a stale held
	// snapshot lets this marker overwrite the operator's `operator:board:dismissed`
	// with the watcher's carrier on a card the operator already closed.
	if report != nil &&
		(report.Carrier == attentionWatcherUndeliverableCarrier ||
			report.Carrier == operatorDismissedCarrier) &&
		report.AttemptedAt != nil &&
		!report.AttemptedAt.Time().Before(answeredAt) {
		return
	}
	glog.V(2).Infof(
		"job=attention-watcher action=undeliverable item=%s bound=%s reason=%q",
		item.ItemID,
		AttentionDeliveryBound,
		reason,
	)
	undeliverableTarget, _ := itemSessionID(ctx, item)
	j.recordAttemptAs(
		ctx,
		item,
		attentionWatcherUndeliverableCarrier,
		FailedOutcome,
		reason,
		undeliverableTarget,
	)
	j.noteAttemptReason(ctx, item, reason)
}

// reopenIfOverdue marks a still-undelivered answer past the bound and then
// returns its card to the answerable set, and reports whether it did.
//
// ⚠️ The order is #395's rule plus the reopen contract: MARK first (the failed
// attempt is recorded), then REOPEN (the card becomes answerable again). Never
// settle — settling records the card as answered while the worker was never
// released, which is the harm the goal exists to remove.
//
// ⚠️ It is self-limiting: the reopen clears `answered_at`, so the next cycle
// sees a plain open card and does not re-trigger.
func (j *attentionWatcherJob) reopenIfOverdue(
	ctx context.Context,
	item Item,
	report *DeliveryReport,
	reason string,
) bool {
	if item.AnsweredAt == nil {
		return false
	}
	// ⚠️ A `sent_unrecorded` card is ambiguous, not failed — never reopen it.
	if item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return false
	}
	answeredAt := item.AnsweredAt.Time()
	if j.currentDateTimeGetter.Now().Time().Before(answeredAt.Add(AttentionDeliveryBound)) {
		return false
	}
	// ⚠️ A recoverable blocker keeps the answer ACTIVE past the bound: the
	// session exists and may come back, so the reopen would clear an answer it
	// still needs.
	if !reopenableReport(report) || recoverableBlocker(report) {
		return false
	}
	// ⚠️ The durable pending-delivery entry is the authority on whether the
	// answer is waiting: never reopen and clear an answer whose entry is waiting
	// or expired, and fail closed when the entry cannot be read.
	pending, pendingErr := j.store.PendingDeliveryFor(ctx, item.ItemID)
	if pendingErr != nil {
		glog.Warningf(
			"job=attention-watcher action=reopen_pending_read_error item=%s error=%v",
			item.ItemID,
			pendingErr,
		)
		return false
	}
	if pending != nil &&
		(pending.Status == PendingWaiting || pending.Status == PendingExpiredBeforeDelivery) {
		return false
	}
	j.markUndeliverableIfOverdue(ctx, item, report, reason)
	j.reopenAfterFailedDelivery(ctx, item, reason)
	return true
}

// reopenAfterFailedDelivery returns a held card to the answerable set when its
// delivery ended undelivered while the question is still open.
//
// ⚠️ Order matters: the store reconciles and reopens in one write, then the
// in-process `pending` entry is forgotten. `forget` alone is NOT the quiesce —
// it drops only the marker and cannot stop an attempt already running — so it
// runs AFTER the reopen, never instead of it.
//
// ⚠️ The answered_at observed on this snapshot is passed as a compare-and-set:
// if a second answer arrived since the snapshot was taken, the reopen is a
// no-op and the fresher answer survives.
func (j *attentionWatcherJob) reopenAfterFailedDelivery(
	ctx context.Context,
	item Item,
	reason string,
) {
	// ⚠️ The attempt id is empty: the store's attempt record carries no id yet
	// (see the task's attempt-identity work). It is recorded as absent, never
	// invented.
	if _, err := j.store.ReopenAfterFailedDelivery(
		ctx, item.ItemID, "", reason, item.AnsweredAt,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=reopen_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return
	}
	j.forget(item.ItemID)
	glog.V(2).Infof(
		"job=attention-watcher action=reopened item=%s reason=%q",
		item.ItemID,
		reason,
	)
}

// recordAttempt writes the trail entry, logging rather than failing: the
// delivery has already happened, and a missing trail entry must not be reported
// as a failed delivery.
func (j *attentionWatcherJob) recordAttempt(
	ctx context.Context,
	item Item,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) {
	j.recordAttemptAs(ctx, item, attentionWatcherCarrier, outcome, reason, targetSession)
}

// recordAttemptAs writes the trail entry under a named carrier, logging rather
// than failing for the same reason recordAttempt does.
//
// The carrier is a parameter because the undeliverable marker must be
// distinguishable from an ordinary attempt: see
// attentionWatcherUndeliverableCarrier. The reason is the arm's own words, so a
// card that reads `undeliverable` can say why.
func (j *attentionWatcherJob) recordAttemptAs(
	ctx context.Context,
	item Item,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) {
	if _, err := j.store.RecordAttemptWithReason(
		ctx, item.ItemID, carrier, outcome, reason, targetSession,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=attempt_error item=%s outcome=%s error=%v",
			item.ItemID,
			outcome,
			err,
		)
	}
}

// noteAttemptReason annotates the attempt-count record with the reason the arm
// discovered, without incrementing the count.
//
// ⚠️ The attempt record is written by the verdict path and cannot carry a text
// the arm only learns afterwards; the count record can, and the delivery report
// falls back to it. A failed annotation is logged, never fatal: it changes what
// a card explains, not whether the answer was delivered.
func (j *attentionWatcherJob) noteAttemptReason(ctx context.Context, item Item, reason string) {
	if reason == "" {
		return
	}
	if err := j.store.NoteAttemptReason(ctx, item.ItemID, reason); err != nil {
		glog.Warningf(
			"job=attention-watcher action=reason_note_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
}

// retryDue reports whether enough time has passed since this item's last attempt
// for another one to be worth making.
//
// ⚠️ An attempt recorded BEFORE the item was answered says nothing about whether
// THIS answer can be carried — it is some arm's earlier judgement about a gate
// that was still open. Gating on it withheld real answers: the routine-gate
// settle arm records a HeldOutcome (and, when its wrapper answer fails, a
// FailedOutcome under this very carrier) while the gate is OPEN, so once the
// operator answered, the delivery arm found a recent non-delivered record and
// sat on the answer for up to the whole backoff. Only a failure of THIS answer
// justifies withholding it, so the comparison is against AnsweredAt, not against
// the carrier name — which the settle arm shares.
func (j *attentionWatcherJob) retryDue(item Item, attemptedAt *libtime.DateTime) bool {
	if attemptedAt == nil {
		return true
	}
	last := attemptedAt.Time()
	if item.AnsweredAt != nil && last.Before(item.AnsweredAt.Time()) {
		return true
	}
	return !j.currentDateTimeGetter.Now().Time().Before(last.Add(AttentionDeliveryRetryBackoff))
}

// itemSessionID returns the session the item belongs to, from its liveness ref.
func itemSessionID(ctx context.Context, item Item) (string, bool) {
	model, value, err := item.LivenessRef.Parse(ctx)
	if err != nil || value == "" {
		return "", false
	}
	if model != SessionLivenessModel && model != OwnerLivenessModel {
		return "", false
	}
	return value, true
}

// declineText is what the board's ✕ Dismiss delivers into a pane.
//
// ⚠️ A `skip` answer is a DECLINE, not a missing answer. `answer-kind.go` names
// the kind "a declined answer", the headless arm already renders it as prose, and
// the menu arm cancels the menu on it — but this pane arm read it as no content
// and dropped it in silence: the card read `answered`, the asking session was
// told nothing, and no attempt or refusal was recorded. Measured on the Python
// watcher 2026-10-17 — three compact cards, each logged `answered with no
// content — refused` — after the operator believed they had declined.
//
// It goes through the ordinary prose path so the asking session reads it as the
// operator's own words, labelled and naming the card. It is deliberately not the
// empty string: on a compact card the empty string IS the approve signal, and a
// decline must never run the trio.
const declineText = "declined (no answer given)"

// answerText returns the operator's answer in the form the session receives.
//
// A `permission` item carries Decision; a `message` item carries Answer.Value; a
// `skip` carries neither and is delivered as declineText. A `hidden` close also
// carries neither and renders nothing on purpose: it means the operator answered
// the question elsewhere and only wanted the card off the board, so delivering a
// decline would assert the reverse of what happened.
func answerText(item Item) (string, bool) {
	if item.Decision != "" {
		return string(item.Decision), true
	}
	if item.Answer != nil {
		switch item.Answer.Kind {
		case SkipAnswerKind:
			return declineText, true
		case HiddenAnswerKind:
			return "", false
		}
		if len(item.Answer.Values) > 0 {
			return strings.Join(item.Answer.Values, ", "), true
		}
		if item.Answer.Value != "" {
			return item.Answer.Value, true
		}
	}
	return "", false
}

// deliveryText returns the prose this arm carries for the item's answer.
//
// ⚠️ answerText reads Decision and Answer only, and a question-bearing item
// carries its content in Answers — mutually exclusive with Answer. An item
// deliverable only through Answers therefore read as having nothing to carry:
// deliverable() never selected it and deliver() returned before the carrier
// ran, leaving the card held open forever (measured 2026-12-14 on CI run
// 49338866624: six question-bearing specs timed out with the answer stored,
// `open != answered`, and no `deliver` line logged). answerLines already
// renders Answers for the headless arm, so this falls back to it.
func deliveryText(item Item) (string, bool) {
	if text, ok := answerText(item); ok {
		return text, true
	}
	lines := answerLines(item)
	if len(lines) == 0 {
		return "", false
	}
	return strings.Join(lines, "\n"), true
}

// Compile-time guard: the job must satisfy its own interface.
var _ AttentionWatcherJob = (*attentionWatcherJob)(nil)

// zeroSendReasonCode returns the pending-delivery reason code for a delivery
// reason that must send nothing, or ok=false for an ordinary verdict.
func zeroSendReasonCode(reason string) (PendingReasonCode, bool) {
	if IsAmbiguousTTYReason(reason) {
		return PendingReasonTTYAmbiguous, true
	}
	if IsUnverifiableHoldReason(reason) {
		return PendingReasonHoldUnverifiable, true
	}
	return "", false
}

// handleDeliveryRetry applies the DeliveryRetry verdict: an uncertain delivery
// is marked sent_unrecorded, a recoverable (waiting) blocker keeps the pending
// entry without spending the attempt budget, and a non-recoverable failure
// follows the existing reopen contract.
func (j *attentionWatcherJob) handleDeliveryRetry(
	ctx context.Context,
	item Item,
	report *DeliveryReport,
	reason string,
	waiting bool,
	count int,
) {
	// A busy or unreadable composer has not failed yet, so it is not marked
	// as a failure — but it must not retry UNRECORDED either.
	j.recordRetry(ctx, item, report, reason)
	// ⚠️ An UNCERTAIN delivery (typed, may have submitted, no proof) is
	// ambiguous, not failed: mark it `sent_unrecorded` and never reopen it as
	// failed. The answer may have arrived, so nothing resends it before
	// reconciliation. See isUncertainDelivery.
	if isUncertainDelivery(reason) {
		j.markSentUnrecorded(ctx, item, reason)
		j.setPendingWaiting(ctx, item, PendingReasonSubmissionUncertain, reason)
		if !waiting {
			j.maybePark(ctx, item, count, DeliveryRetry, reason)
		}
		return
	}
	if j.reopenIfOverdue(ctx, item, report, reason) {
		return
	}
	j.markUndeliverableIfOverdue(ctx, item, report, reason)
	if waiting {
		j.setPendingWaiting(ctx, item, PendingReasonForVerdict(DeliveryRetry, reason), reason)
		return
	}
	j.maybePark(ctx, item, count, DeliveryRetry, reason)
}
