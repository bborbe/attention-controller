// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// CompactTrioCommands is the ordered sequence an approved compact card runs.
//
// ⚠️ Three commands, three separate submitted messages — never one message
// carrying three lines. Claude Code dispatches one submitted message as one
// command, so a message holding all three runs `prepare-compact` with the other
// two as its ARGUMENTS and neither later command executes. The operator ruled
// this verbatim on 2026-10-17: "we should send these three commands, each a
// separate message, so the compact is done … it's important that there's three
// separated messages."
var CompactTrioCommands = []string{
	"/vault-cli:prepare-compact",
	"/compact",
	"/vault-cli:post-compact",
}

// compactApprovalDedupPrefix is the dedup-key prefix a session-raised compact
// card carries (`attention-push.py compact-approval`).
//
// ⚠️ It is the PREFIX and not the answer shape that selects a trio item. The
// same recommended-option shape is used by every ordinary `message` card, and
// matching on it would compact a session because the operator picked the
// highlighted option on an unrelated question.
const compactApprovalDedupPrefix = "compact-approval:"

// compactTrioCarrier is the attempt-record carrier the trio writes.
//
// ⚠️ It is what makes "never compact twice" DURABLE. The in-memory `finished`
// map dies with the process, while an answered compact card stays on the board
// for up to an hour — so a restart inside that window would find the card
// again, create a fresh progress record and re-run the whole trio, compacting a
// session that was already compacted. The attempt record outlives the process,
// so a restarted job reads it and stops.
const compactTrioCarrier = "attention-watcher:compact-trio"

// Defaults for the trio. They are constants beside the job rather than config
// knobs: each is a measured or ruled value, and a deployment that could re-tune
// them would make the sequence's own safety a property of the host.
const (
	// CompactTrioInterval is how often a trio advances one step.
	CompactTrioInterval = 2 * time.Second

	// CompactTrioQuiet is how long a session's transcript must go unwritten
	// before the session counts as idle enough to type into.
	//
	// ⚠️ 90 s is the reference watcher's own value, and the signal is the
	// transcript's MTIME rather than the registry's `status`: the registry reads
	// `busy` for a running turn AND for a session merely holding a background
	// shell, so a shell-holder could never be compacted — the measured 2026-10-18
	// defect. A running turn writes the transcript continuously; a background
	// shell writes nothing at all.
	CompactTrioQuiet = 90 * time.Second

	// CompactTrioIdleCeiling bounds how long one step may wait for an idle
	// session before the sequence gives up. It is the reference watcher's
	// TRIO_TURN_TIMEOUT_S.
	CompactTrioIdleCeiling = 180 * time.Second

	// CompactTrioBoundaryCeiling bounds how long `post-compact` waits for a new
	// compaction boundary. It is the reference watcher's TRIO_COMPACT_TIMEOUT_S,
	// and it is the long one because `/compact` summarises the whole history.
	CompactTrioBoundaryCeiling = 600 * time.Second

	// CompactTrioRestarts bounds how many times a sequence that has sent NOTHING
	// (or only `prepare-compact`) may restart after a wait ceiling. A sequence
	// that has already compacted, or whose command still waits in the session
	// inbox, never restarts — see `giveUp`.
	CompactTrioRestarts = 3
)

// CompactTrioJob runs the three-command compact sequence for an approved card.
//
// ⚠️ It is a SEPARATE job rather than a branch inside the delivery arm, and that
// is what makes the sequence safe. One step waits up to 180 s for an idle
// session and the next up to 600 s for a compaction boundary, so running it
// inside `DeliverOnce` would stall every other answer delivery — including the
// permission gates that keep parked workers moving — for up to thirteen minutes
// per compact card.
type CompactTrioJob interface {
	// Run advances the sequence on every tick until the context is cancelled.
	Run(ctx context.Context) error

	// AdvanceOnce advances every live sequence by at most one step. It is a seam
	// so a spec can drive a tick deterministically instead of racing a ticker.
	AdvanceOnce(ctx context.Context) error
}

// CompactTrioOption configures a compact trio job.
type CompactTrioOption func(*compactTrioJob)

// WithCompactTrioAutoBook attaches the auto-compact book. Without it the job
// runs only the card-approval path — the behaviour before the crossing started
// automatic compactions.
func WithCompactTrioAutoBook(book AutoCompactBook) CompactTrioOption {
	return func(job *compactTrioJob) {
		job.autoBook = book
	}
}

// WithCompactTrioSessionRecords attaches the session-record store and projector
// the open-question gate reads. Without them the gate is skipped.
func WithCompactTrioSessionRecords(
	records SessionRecordStore,
	projector SessionRecordProjector,
) CompactTrioOption {
	return func(job *compactTrioJob) {
		job.sessionRecords = records
		job.sessionProjector = projector
	}
}

// WithCompactTrioFailureNotifier attaches the notifier that raises the one
// failure card when an automatic compaction fails.
func WithCompactTrioFailureNotifier(notifier AutoCompactFailureNotifier) CompactTrioOption {
	return func(job *compactTrioJob) {
		job.failureNotifier = notifier
	}
}

// NewCompactTrioJob creates the trio job.
//
// currentDateTimeGetter is injected rather than reached for, because every wait
// here is a decision about elapsed time and a spec has to be able to move the
// clock instead of sleeping through a quiet window.
func NewCompactTrioJob(
	store AttentionStore,
	carrier PaneCarrierAndLocator,
	writer PaneTextWriter,
	transcripts TranscriptReader,
	interval time.Duration,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
	options ...CompactTrioOption,
) CompactTrioJob {
	job := &compactTrioJob{
		store:                 store,
		carrier:               carrier,
		writer:                writer,
		transcripts:           transcripts,
		interval:              interval,
		currentDateTimeGetter: currentDateTimeGetter,
		progress:              map[string]*compactTrioProgress{},
		finished:              map[string]struct{}{},
		claimed:               map[string]string{},
	}
	for _, option := range options {
		if option != nil {
			option(job)
		}
	}
	return job
}

type compactTrioJob struct {
	store                 AttentionStore
	carrier               PaneCarrierAndLocator
	writer                PaneTextWriter
	transcripts           TranscriptReader
	interval              time.Duration
	currentDateTimeGetter libtime.CurrentDateTimeGetter

	// autoBook is the durable queue of sessions whose crossing started an
	// automatic compaction. Nil disables the auto path.
	autoBook AutoCompactBook
	// sessionRecords and sessionProjector feed the open-question gate: a session
	// whose live record holds an open question is left alone until it closes.
	sessionRecords   SessionRecordStore
	sessionProjector SessionRecordProjector
	// failureNotifier raises the one card an automatic compaction failure
	// produces. Nil drops the card (the book still marks the entry failed).
	failureNotifier AutoCompactFailureNotifier

	// progress is per-target state, keyed by `string(item.ItemID)` for a card
	// and `autoCompactProgressKey(sessionID)` for an automatic compaction. Run
	// drives AdvanceOnce serially, so it needs no lock; a spec that calls
	// AdvanceOnce directly is single-goroutine too.
	progress map[string]*compactTrioProgress
	// finished records targets whose sequence is over — delivered, refused, or
	// abandoned at a ceiling. Without it, forgetting the progress record would
	// make the NEXT tick create a fresh one and re-run the sequence from command
	// one, which after a compaction means compacting the session a second time.
	// A card that leaves the board — or an auto entry that leaves the pending
	// set — is dropped from both maps.
	finished map[string]struct{}
	// claimed names the auto-compact entry a card target took over by marking it
	// running before the card's first command, keyed by session id → the card's
	// progress key. The claimed entry is the card's own, not an automatic
	// sequence's, so the overlap guard must not settle the card delivered.
	claimed map[string]string
}

// compactTrioProgress is one card's position in the sequence.
type compactTrioProgress struct {
	// step is the index into CompactTrioCommands of the NEXT command to send.
	step int
	// pane is the pane the sequence resolved to, or 0 before the first step.
	pane int
	// waitingSince is when the current step began waiting.
	waitingSince libtime.DateTime
	// restarts counts how many times a wait ceiling reset the sequence.
	restarts int
	// boundaryBefore is the compaction count read immediately before
	// `/compact` was sent. Only meaningful from step 2 on.
	boundaryBefore int
	// inboxItemID is the current step's item in the session inbox, "" before it was
	// posted. A command waits there until the running turn is over.
	inboxItemID string
	// markOffset is the transcript byte offset taken just before the previous
	// command was typed; it bounds the proof that the command's turn finished.
	markOffset int64
	// hasMark is false before the first command was sent.
	hasMark bool
	// pendingMarkOffset is the transcript byte offset taken just before the
	// current step's command is typed. It becomes markOffset only when the send
	// is accepted: a DeliveryRetry/DeliveryBusy sends nothing, and promoting it
	// there would move the mark past the previous command's own turn.
	pendingMarkOffset int64
	hasPendingMark    bool
}

// mark returns the transcript byte mark of the last sent command, or nil when
// none was taken.
func (p *compactTrioProgress) mark() *int64 {
	if !p.hasMark {
		return nil
	}
	value := p.markOffset
	return &value
}

// Run advances the sequence on every tick until cancellation.
func (j *compactTrioJob) Run(ctx context.Context) error {
	if j.interval <= 0 {
		return errors.Errorf(ctx, "compact trio interval must be positive")
	}
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("compact trio job stopped")
			return nil
		case <-ticker.C:
			if err := j.AdvanceOnce(ctx); err != nil {
				// A failed tick costs one interval and loses nothing: the card is
				// still answered and the progress map still holds its position.
				glog.Warningf("job=compact-trio action=cycle_error error=%v", err)
			}
		}
	}
}

// AdvanceOnce advances every live sequence by at most one step.
func (j *compactTrioJob) AdvanceOnce(ctx context.Context) error {
	// ⚠️ Bounded like the delivery arm's own board read: this runs on a 2 s tick
	// and a store that stalls would otherwise hold the whole trio behind it.
	readCtx, cancel := context.WithTimeout(ctx, storeReadTimeout)
	defer cancel()
	items, err := j.store.ReadBoard(readCtx)
	if err != nil {
		return errors.Wrap(ctx, err, "read board failed")
	}
	seen := make(map[string]struct{}, len(items))
	live := make(Items, 0, len(items))
	for _, item := range items {
		if !compactTrioOwns(item) {
			continue
		}
		seen[string(item.ItemID)] = struct{}{}
		live = append(live, item)
	}
	// ⚠️ The attempt reports are read for EVERY trio card, because they are the
	// durable record that a sequence already ran. A failure here returns rather
	// than proceeding: running the trio without knowing whether it already ran
	// is exactly how a restart compacts a session twice.
	reports, err := j.store.DeliveryReports(readCtx, live)
	if err != nil {
		return errors.Wrap(ctx, err, "read delivery reports failed")
	}
	// cardSettled names the sessions whose approved card already durably ended
	// its sequence, with the outcome and the attempt time: a crash between the
	// card's attempt record and the book settle would otherwise re-run the
	// sequence. ⚠️ It is SCOPED by the attempt time in advanceAutoOne: a settled
	// card from an earlier crossing (answered cards stay on the board for up to
	// an hour) must not settle a later crossing's entry.
	cardSettled := make(map[string]settledCard, len(live))
	for _, item := range live {
		report := reports[item.ItemID]
		if !trioAlreadySettled(report) {
			continue
		}
		sessionID, ok := itemSessionID(ctx, item)
		if !ok {
			continue
		}
		cardSettled[sessionID] = settledCard{
			delivered:   report.Status == DeliveredStatus,
			reason:      report.Reason,
			attemptedAt: report.AttemptedAt,
		}
	}
	cardSessions, err := j.advanceCards(ctx, live, reports)
	if err != nil {
		return errors.Wrap(ctx, err, "advance compact cards failed")
	}
	if err := j.advanceAuto(ctx, seen, cardSessions, cardSettled); err != nil {
		return err
	}
	j.pruneState(seen)
	return nil
}

// pruneState drops the per-target state of targets that left the board or the
// pending set this pass: a card that left the board — or an auto entry that
// left the pending set — is finished, closed elsewhere, or answered by another
// arm, so its sequence is over and its state must not outlive it.
func (j *compactTrioJob) pruneState(seen map[string]struct{}) {
	for id := range j.progress {
		if _, ok := seen[id]; !ok {
			delete(j.progress, id)
		}
	}
	for id := range j.finished {
		if _, ok := seen[id]; !ok {
			delete(j.finished, id)
		}
	}
	for session, key := range j.claimed {
		if _, ok := seen[key]; !ok {
			delete(j.claimed, session)
		}
	}
}

// settledCard is a compact card whose durable attempt report says its sequence
// already ended, with the outcome it ended with.
type settledCard struct {
	delivered   bool
	reason      string
	attemptedAt *libtime.DateTime
}

// advanceCards advances every approved compact card by at most one step, and
// returns the session ids a card target owned in this pass.
func (j *compactTrioJob) advanceCards(
	ctx context.Context,
	live Items,
	reports map[ItemID]*DeliveryReport,
) (map[string]struct{}, error) {
	sessions := make(map[string]struct{}, len(live))
	for _, item := range live {
		if err := ctx.Err(); err != nil {
			return sessions, nil
		}
		key := string(item.ItemID)
		if _, done := j.finished[key]; done {
			continue
		}
		if report := reports[item.ItemID]; trioAlreadySettled(report) {
			// ⚠️ A card whose sequence already ended may still owe the session's
			// auto entry its settlement (a failed book write on the delivering
			// tick was propagated, so the card was not finished): retry the
			// settlement before finishing the card, and keep the card live for
			// the next tick when the write fails again. Finishing without it
			// would leave a pending auto entry that compacts the session a
			// second time once the card leaves the board.
			if err := j.settleAutoEntryFromReport(ctx, item, report); err != nil {
				return sessions, err
			}
			j.finish(key)
			continue
		}
		target, ok := j.cardTarget(ctx, item)
		if !ok {
			glog.V(2).Infof("job=compact-trio action=no_session item=%s", item.ItemID)
			j.finish(key)
			continue
		}
		// ⚠️ The overlap guard is TWO-WAY: an automatic compaction that is in
		// flight, or has settled delivered, owns the session — an approved card
		// must not start a second trio that would compact the session twice. The
		// card is settled delivered instead, so it never re-runs later.
		// ⚠️ A running entry THIS card claimed (claimAutoEntry) is the card's own
		// sequence, not an automatic one: do not settle the card delivered. The
		// claim is read from the book too, so a restarted controller still knows
		// the entry is the card's.
		claimedByThisCard, err := j.cardClaimsEntry(ctx, target.sessionID, key)
		if err != nil {
			return sessions, err
		}
		if !claimedByThisCard && j.autoSequenceOwns(ctx, target.sessionID) {
			glog.V(2).Infof(
				"job=compact-trio action=card_settled_by_auto item=%s session=%s",
				item.ItemID,
				target.sessionID,
			)
			j.record(ctx, item, DeliveredOutcome, "", target.sessionID)
			j.settleHeld(ctx, item)
			j.finish(key)
			continue
		}
		sessions[target.sessionID] = struct{}{}
		j.advance(ctx, target)
	}
	return sessions, nil
}

// settleAutoEntryFromReport settles a still-open auto entry from a card's
// durable attempt report, scoped to the crossing by the attempt time (the same
// rule as advanceAutoOne). It settles a PENDING entry, and a RUNNING entry the
// card itself claimed (claimAutoEntry): a card failure whose MarkFailed write
// failed left that running entry unsettled, and only this retry can settle it
// with the card's own outcome. A running entry owned by an automatic sequence
// is never settled from a card report. It is a no-op when the book holds no
// entry, the entry is already terminal, or the report settled an earlier
// crossing.
func (j *compactTrioJob) settleAutoEntryFromReport(
	ctx context.Context,
	item Item,
	report *DeliveryReport,
) error {
	if j.autoBook == nil || report == nil {
		return nil
	}
	sessionID, ok := itemSessionID(ctx, item)
	if !ok {
		return nil
	}
	state, ok, err := j.autoBook.State(ctx, sessionID)
	if err != nil {
		return errors.Wrap(ctx, err, "read auto compact state failed")
	}
	if !ok {
		return nil
	}
	claimedByThisCard, err := j.cardClaimsEntry(ctx, sessionID, string(item.ItemID))
	if err != nil {
		return err
	}
	claimed := state == AutoCompactRunning && claimedByThisCard
	if state != AutoCompactPending && !claimed {
		return nil
	}
	settled := settledCard{
		delivered:   report.Status == DeliveredStatus,
		reason:      report.Reason,
		attemptedAt: report.AttemptedAt,
	}
	if !j.cardSettledBelongsToEntry(ctx, sessionID, settled) {
		return nil
	}
	return j.settlePendingFromCard(ctx, sessionID, settled)
}

// autoSequenceOwns reports whether an automatic compaction already owns this
// session: a book entry that is running or already delivered.
//
// ⚠️ A PENDING entry — probed with its gate closed, nothing sent — owns nothing.
// Its progress record exists from the first probe, so presence in j.progress is
// no evidence of a send: reading it as ownership settled an approved card
// delivered without typing anything, and the pending entry was then settled
// delivered from that fabricated record, so the session was silently never
// compacted. The card path settles a pending entry when its own sequence ends
// (settleAutoEntry).
//
// ⚠️ A `running` entry owns the session even when this process did not start it
// (a restart mid-sequence): the card must not start a second trio alongside the
// interrupted sequence. advanceAutoOne fails that entry as interrupted and
// raises its failure card; the card is settled so it never runs later.
func (j *compactTrioJob) autoSequenceOwns(ctx context.Context, sessionID string) bool {
	if j.autoBook == nil {
		return false
	}
	state, ok, err := j.autoBook.State(ctx, sessionID)
	if err != nil {
		// ⚠️ Fail safe: an unreadable book cannot prove the sequence is idle,
		// so an in-flight sequence keeps ownership.
		_, inFlight := j.progress[autoCompactProgressKey(sessionID)]
		return inFlight
	}
	if !ok {
		return false
	}
	return state == AutoCompactRunning || state == AutoCompactDelivered
}

// cardClaimsEntry reports whether the compact card item (key) owns the session's
// running auto entry: it claimed it in this process, or the book records its
// item id as the claimer (surviving a controller restart).
func (j *compactTrioJob) cardClaimsEntry(ctx context.Context, sessionID, key string) (bool, error) {
	if j.autoBook == nil {
		return false, nil
	}
	if j.claimed[sessionID] == key {
		return true, nil
	}
	state, ok, err := j.autoBook.State(ctx, sessionID)
	if err != nil {
		return false, errors.Wrap(ctx, err, "read auto compact state failed")
	}
	if !ok || state != AutoCompactRunning {
		return false, nil
	}
	claimedBy, err := j.autoBook.ClaimedBy(ctx, sessionID)
	if err != nil {
		return false, errors.Wrap(ctx, err, "read auto compact claim failed")
	}
	return claimedBy == key, nil
}

// advanceAuto advances every pending automatic compaction by at most one step.
// seen collects the keys so the end-of-pass cleanup keeps their state,
// cardSessions names the sessions an approved card already drives this pass (an
// auto target for the same session is skipped so one session is never typed
// into by two sequences at once), and cardSettled names the sessions whose
// card is durably delivered/failed (the auto entry is settled instead of run).
func (j *compactTrioJob) advanceAuto(
	ctx context.Context,
	seen map[string]struct{},
	cardSessions map[string]struct{},
	cardSettled map[string]settledCard,
) error {
	if j.autoBook == nil {
		return nil
	}
	pending, err := j.autoBook.Pending(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "read auto compact book failed")
	}
	// ⚠️ Every pending key is marked seen UP FRONT, before any tick work: a
	// cancelled pass that returns from the loop must not leave unvisited keys
	// out of `seen`, or the cleanup would drop their progress and `finished`
	// guards and a later tick could re-run a delivered sequence.
	for _, sessionID := range pending {
		seen[autoCompactProgressKey(sessionID)] = struct{}{}
	}
	for _, sessionID := range pending {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if _, byCard := cardSessions[sessionID]; byCard {
			continue
		}
		// ⚠️ A running entry claimed by a compact card that is still on the board
		// belongs to the card path (it settles the entry when its sequence ends):
		// the auto path must not fail it as interrupted. The claim is read from
		// the book, so this holds after a controller restart too.
		claimed, err := j.claimedByLiveCard(ctx, sessionID, seen)
		if err != nil {
			return err
		}
		if claimed {
			continue
		}
		settled, hasSettled := cardSettled[sessionID]
		if err := j.advanceAutoOne(ctx, sessionID, settled, hasSettled); err != nil {
			return errors.Wrapf(ctx, err, "advance auto compact for session %s failed", sessionID)
		}
	}
	failures, err := j.autoBook.UnnotifiedFailures(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "read unnotified auto compact failures failed")
	}
	for _, failure := range failures {
		if err := ctx.Err(); err != nil {
			return nil
		}
		j.notifyFailure(ctx, failure.SessionID, failure.Reason)
	}
	return nil
}

// claimedByLiveCard reports whether the session's running entry was claimed by
// a compact card that is still live on the board this pass and not finished.
func (j *compactTrioJob) claimedByLiveCard(
	ctx context.Context,
	sessionID string,
	seen map[string]struct{},
) (bool, error) {
	claimedBy, err := j.autoBook.ClaimedBy(ctx, sessionID)
	if err != nil {
		return false, errors.Wrap(ctx, err, "read auto compact claim failed")
	}
	if claimedBy == "" {
		return false, nil
	}
	if _, done := j.finished[claimedBy]; done {
		return false, nil
	}
	_, liveCard := seen[claimedBy]
	return liveCard, nil
}

// failInterruptedRunning fails a running entry this process is not advancing:
// started by a previous process, or claimed by a card that left the board.
func (j *compactTrioJob) failInterruptedRunning(
	ctx context.Context,
	sessionID string,
	generation int,
) error {
	reason := "interrupted by a controller restart after the sequence started"
	claimedBy, err := j.autoBook.ClaimedBy(ctx, sessionID)
	if err != nil {
		return errors.Wrap(ctx, err, "read auto compact claim failed")
	}
	if claimedBy != "" {
		reason = "the compact card left the board before the sequence finished"
	}
	if err := j.autoTarget(sessionID, generation).fail(ctx, reason); err != nil {
		return errors.Wrap(ctx, err, "mark interrupted auto compact failed failed")
	}
	j.finish(autoCompactProgressKey(sessionID))
	return nil
}

// advanceAutoOne advances one pending or running auto entry by at most one
// step, settles a pending entry whose crossing's card already durably ended, or
// settles a running entry left behind by a previous process.
func (j *compactTrioJob) advanceAutoOne(
	ctx context.Context,
	sessionID string,
	settled settledCard,
	hasSettled bool,
) error {
	key := autoCompactProgressKey(sessionID)
	if _, done := j.finished[key]; done {
		return nil
	}
	state, ok, err := j.autoBook.State(ctx, sessionID)
	if err != nil {
		return errors.Wrap(ctx, err, "read auto compact state failed")
	}
	if !ok {
		return nil
	}
	// ⚠️ Only a PENDING entry (this crossing never started its sequence) can be
	// settled by a card, and only when the card's attempt is from THIS crossing
	// (recorded at or after the entry was enqueued): an answered card stays on
	// the board for up to an hour, and a stale settled card must not settle a
	// later crossing's entry or a failed card must not read as delivered.
	//
	// ⚠️ finish() runs ONLY after the book write succeeded: finishing on a
	// failed settle/fail write wedged the entry — it stayed pending/running on
	// disk while the in-memory finished guard skipped it on every later tick.
	if state == AutoCompactPending && hasSettled && j.cardSettledBelongsToEntry(
		ctx, sessionID, settled,
	) {
		if err := j.settlePendingFromCard(ctx, sessionID, settled); err != nil {
			return errors.Wrap(ctx, err, "settle auto compact from settled card failed")
		}
		j.finish(key)
		return nil
	}
	generation, err := j.autoBook.Generation(ctx, sessionID)
	if err != nil {
		return errors.Wrap(ctx, err, "read auto compact generation failed")
	}
	if state == AutoCompactRunning {
		claimedBy, err := j.autoBook.ClaimedBy(ctx, sessionID)
		if err != nil {
			return errors.Wrap(ctx, err, "read auto compact claim failed")
		}
		// ⚠️ A card claimed this entry: the auto path never advances it — even
		// when a stale progress record from an earlier pending probe exists
		// (that record is not a send). advanceAuto already skipped a live card,
		// so here the card is gone: fail the entry with the card-left reason.
		_, inFlight := j.progress[key]
		if claimedBy != "" || !inFlight {
			// Started by a previous process (or a card that left the board): do
			// not re-run the sequence from step 0 (a second /compact); report it
			// and stop.
			return j.failInterruptedRunning(ctx, sessionID, generation)
		}
	}
	j.advance(ctx, j.autoTarget(sessionID, generation))
	return nil
}

// settlePendingFromCard settles a pending auto entry from a settled card: a
// delivered card settles the entry delivered; a failed card settles it failed.
//
// ⚠️ A failed card leaves the entry UNNOTIFIED: the card path records the
// failure on the card but pushes no card to the owning manager, so suppressing
// the auto failure card here would drop the one SC4 failure report. The entry
// stays in UnnotifiedFailures and the failure card is pushed (and retried until
// it lands) like any automatic-compaction failure.
//
// An error means the book write failed and the entry is unchanged: the caller
// must not finish it, so the next tick retries the settle.
func (j *compactTrioJob) settlePendingFromCard(
	ctx context.Context,
	sessionID string,
	settled settledCard,
) error {
	if settled.delivered {
		return errors.Wrap(
			ctx,
			j.autoBook.MarkDelivered(ctx, sessionID),
			"mark auto compact delivered failed",
		)
	}
	return errors.Wrap(
		ctx,
		j.autoBook.MarkFailed(ctx, sessionID, settled.reason),
		"mark auto compact failed failed",
	)
}

// cardSettledBelongsToEntry reports whether the settled card's attempt was
// recorded at or after the auto entry was enqueued — i.e. the card settled THIS
// crossing, not an earlier one whose answered card is still on the board.
func (j *compactTrioJob) cardSettledBelongsToEntry(
	ctx context.Context,
	sessionID string,
	settled settledCard,
) bool {
	if settled.attemptedAt == nil {
		return false
	}
	enqueuedAt, err := j.autoBook.EnqueuedAt(ctx, sessionID)
	if err != nil || enqueuedAt.Time().IsZero() {
		return false
	}
	return !settled.attemptedAt.Time().Before(enqueuedAt.Time())
}

// autoCompactProgressKey is the progress-map key of one automatic compaction.
func autoCompactProgressKey(sessionID string) string {
	return "auto:" + sessionID
}

// compactTrioTarget is the sequence's work item: an approved card or an
// automatic compaction. The two paths share one advance/step/gate body; only
// the terminal actions differ.
type compactTrioTarget struct {
	// key is the progress-map key: `string(item.ItemID)` or `auto:<session>`.
	key string
	// sessionID is the session the commands are typed into.
	sessionID string
	// storeItemID is the delivery marker the carrier carries. For an automatic
	// compaction it is `auto:<session>:<generation>` — unique per crossing, so a
	// leftover submit-intent from an earlier crossing cannot match this one.
	storeItemID string
	// failOnUnreachable reports whether a NoPane/Refuse verdict is a terminal
	// failure that calls onFailed. The card path leaves it false so a temporarily
	// missing pane does not settle an operator's approval.
	failOnUnreachable bool
	// onStarted runs immediately before the FIRST command is typed. A non-nil
	// error aborts the send: the auto path persists the `running` state here, so
	// a crossing that was cleared before it started is never typed into.
	onStarted func(ctx context.Context) error
	// onDelivered runs when the third command was sent. A non-nil error means
	// the durable settlement was not written: the caller must NOT finish the
	// target, so the next tick retries the settlement instead of losing it.
	onDelivered func(ctx context.Context) error
	// onFailed runs when the sequence ended without delivering. A non-nil error
	// means the durable failure was not written: the caller must NOT finish the
	// target, so the next tick retries.
	onFailed func(ctx context.Context, reason string) error
}

// fail runs the target's failure action, when it has one, and reports whether
// the failure was durably recorded.
func (t compactTrioTarget) fail(ctx context.Context, reason string) error {
	if t.onFailed == nil {
		return nil
	}
	return t.onFailed(ctx, reason)
}

// deliver runs the target's delivered action, when it has one, and reports
// whether the delivery was durably recorded.
func (t compactTrioTarget) deliver(ctx context.Context) error {
	if t.onDelivered == nil {
		return nil
	}
	return t.onDelivered(ctx)
}

// finishDelivered logs the delivered sequence, settles it durably, and finishes
// it only when the settlement landed: a failed write keeps the target open so
// the next tick retries the settlement without re-sending.
func (j *compactTrioJob) finishDelivered(ctx context.Context, target compactTrioTarget, pane int) {
	glog.Infof(
		"job=compact-trio action=delivered item=%s pane=%d steps=%d",
		target.key,
		pane,
		len(CompactTrioCommands),
	)
	if err := target.deliver(ctx); err != nil {
		glog.Warningf(
			"job=compact-trio action=deliver_settle_error item=%s error=%v",
			target.key,
			err,
		)
		return
	}
	j.finish(target.key)
}

// finishFailed runs the target's failure action and finishes it only when the
// failure was durably recorded: a failed write keeps the target open so the
// next tick retries the settlement.
func (j *compactTrioJob) finishFailed(
	ctx context.Context,
	target compactTrioTarget,
	reason string,
) {
	if err := target.fail(ctx, reason); err != nil {
		glog.Warningf(
			"job=compact-trio action=fail_settle_error item=%s error=%v",
			target.key,
			err,
		)
		return
	}
	j.finish(target.key)
}

// cardTarget builds the target for an approved compact card.
func (j *compactTrioJob) cardTarget(ctx context.Context, item Item) (compactTrioTarget, bool) {
	sessionID, ok := itemSessionID(ctx, item)
	if !ok {
		return compactTrioTarget{}, false
	}
	return compactTrioTarget{
		key:         string(item.ItemID),
		sessionID:   sessionID,
		storeItemID: string(item.ItemID),
		// ⚠️ Before the card's first command, a pending auto entry for the session
		// is claimed as running: the card's own /compact drops the token count
		// below the threshold, and a sub-threshold re-arm CLEARS a pending entry
		// mid-card-sequence — losing the entry a later card failure must settle,
		// so the SC4 failure card would be dropped. Running entries survive Clear.
		onStarted: func(ctx context.Context) error {
			return j.claimAutoEntry(ctx, sessionID, string(item.ItemID))
		},
		onDelivered: func(ctx context.Context) error {
			// ⚠️ Settle the pending auto entry FIRST and propagate a failed write:
			// settleHeld below closes the card off the board, so a swallowed
			// error would take the card away with the auto entry still pending —
			// and the auto path would then compact the session a second time. A
			// failed write leaves the card held and open, so the next tick
			// retries this settlement without re-sending.
			if err := j.settleAutoEntry(ctx, sessionID, DeliveredOutcome, ""); err != nil {
				return err
			}
			j.record(ctx, item, DeliveredOutcome, "", sessionID)
			// ⚠️ Settle the HELD card: since 2026-12-12 a deliverable answer stays
			// open (held) until an arm observes delivery, and this arm is the one
			// that typed the sequence. Without this the compacted card would sit
			// open and be reopened at the delivery bound.
			j.settleHeld(ctx, item)
			return nil
		},
		onFailed: func(ctx context.Context, reason string) error {
			j.record(ctx, item, FailedOutcome, reason, sessionID)
			return j.settleAutoEntry(ctx, sessionID, FailedOutcome, reason)
		},
	}, true
}

// notifyFailure pushes the failure card for a failed auto entry and records
// that it was pushed.
//
// ⚠️ A failed entry stays retryable for its notification until MarkNotified
// succeeds: the entry is already `failed`, so a transient push error would
// otherwise drop the failure card for good. The store collapses a repeat push
// under the same `compact-failed:<session>` dedup key while the earlier card is
// open, so a retry cannot mint a second card.
func (j *compactTrioJob) notifyFailure(ctx context.Context, sessionID, reason string) {
	if j.failureNotifier == nil {
		// ⚠️ Without a notifier the failure card cannot be pushed: mark the entry
		// notified so it is not wedged in UnnotifiedFailures (and kept by Clear)
		// forever. Production always wires a notifier.
		if err := j.autoBook.MarkNotified(ctx, sessionID); err != nil {
			glog.Warningf(
				"job=compact-trio action=auto_mark_notified_error session=%s error=%v",
				sessionID,
				err,
			)
		}
		return
	}
	if err := j.failureNotifier.Notify(ctx, sessionID, reason); err != nil {
		glog.Warningf(
			"job=compact-trio action=auto_notify_error session=%s error=%v",
			sessionID,
			err,
		)
		return
	}
	if err := j.autoBook.MarkNotified(ctx, sessionID); err != nil {
		glog.Warningf(
			"job=compact-trio action=auto_mark_notified_error session=%s error=%v",
			sessionID,
			err,
		)
	}
}

// settleAutoEntry settles the session's auto-book entry from a card-driven
// sequence, so a card compaction and an auto crossing for the same session
// cannot compact it twice. A non-nil error means the book write failed: the
// card target must propagate it and stay unfinished, so the next tick retries
// the settlement instead of leaving a pending entry that could compact the
// session a second time.
//
// ⚠️ A card-driven failure leaves the entry UNNOTIFIED: the card path records
// the failure on the card but pushes no card to the owning manager, so the
// failure card is raised through UnnotifiedFailures like any other.
func (j *compactTrioJob) settleAutoEntry(
	ctx context.Context,
	sessionID string,
	outcome DeliveryOutcome,
	reason string,
) error {
	if j.autoBook == nil {
		return nil
	}
	if outcome == DeliveredOutcome {
		return errors.Wrap(
			ctx,
			j.autoBook.MarkDelivered(ctx, sessionID),
			"mark auto compact delivered failed",
		)
	}
	return errors.Wrap(
		ctx,
		j.autoBook.MarkFailed(ctx, sessionID, reason),
		"mark auto compact failed failed",
	)
}

// autoTarget builds the target for a crossing's automatic compaction.
//
// ⚠️ `failOnUnreachable` is true here: a pane-less or refused session cannot be
// compacted automatically, and SC4 wants that failure reported once to the
// owning manager instead of retried in silence.
//
// ⚠️ The carrier key (`storeItemID`) carries the crossing's generation, so each
// sequence has its own durable submit-intent key: a leftover intent from an
// earlier failed crossing can never make this crossing's first command read as
// already delivered at the old transcript offset.
func (j *compactTrioJob) autoTarget(sessionID string, generation int) compactTrioTarget {
	key := autoCompactProgressKey(sessionID)
	storeItemID := fmt.Sprintf("auto:%s:%d", sessionID, generation)
	fail := func(ctx context.Context, reason string) error {
		// ⚠️ MarkFailed is update-only: on an entry a sub-threshold re-arm
		// already cleared (the crossing waited with its gate closed and no
		// command was sent) it is a silent no-op, so check first and raise no
		// failure card for a crossing that no longer needs a compaction.
		state, ok, err := j.autoBook.State(ctx, sessionID)
		if err != nil {
			return errors.Wrap(ctx, err, "read auto compact state failed")
		}
		if !ok || (state != AutoCompactPending && state != AutoCompactRunning) {
			return nil
		}
		if err := j.autoBook.MarkFailed(ctx, sessionID, reason); err != nil {
			return errors.Wrap(ctx, err, "mark auto compact failed failed")
		}
		j.notifyFailure(ctx, sessionID, reason)
		return nil
	}
	return compactTrioTarget{
		key:               key,
		sessionID:         sessionID,
		storeItemID:       storeItemID,
		failOnUnreachable: true,
		onStarted: func(ctx context.Context) error {
			return j.autoBook.MarkStarted(ctx, sessionID)
		},
		onDelivered: func(ctx context.Context) error {
			return errors.Wrap(
				ctx,
				j.autoBook.MarkDelivered(ctx, sessionID),
				"mark auto compact delivered failed",
			)
		},
		onFailed: fail,
	}
}

// trioAlreadySettled reports whether this card's sequence already ended, read
// from the durable attempt record rather than from process memory.
//
// ⚠️ `delivered` and `failed` are both terminal. `failed` covers the sequence
// that gave up at a ceiling — re-running it after a restart would send
// `prepare-compact` and `/compact` again, i.e. compact a second time, which is
// precisely what giving up exists to prevent.
func trioAlreadySettled(report *DeliveryReport) bool {
	if report == nil || report.Carrier != compactTrioCarrier {
		return false
	}
	return report.Status == DeliveredStatus || report.Status == FailedStatus
}

// compactTrioOwns reports whether an approved compact card's answer is the
// trio's to execute rather than the delivery arm's to type as prose.
//
// ⚠️ The two arms read ONE answer, so exactly one of them must own it. This
// predicate is shared by the trio's selection and by the delivery arm's
// `deliverable` guard: if the delivery arm kept the card it would type
// "Operator answer, via attention board: Compact now [id]" — prose that starts
// with "Operator", not "/", so the session would read it as a message and never
// dispatch anything — while the trio compacted the session underneath it.
func compactTrioOwns(item Item) bool {
	if !cardAnswered(item) || item.AnsweredAt == nil {
		return false
	}
	if !strings.HasPrefix(item.DedupKey.String(), compactApprovalDedupPrefix) {
		return false
	}
	return compactApproved(item)
}

// compactApproved reports whether the operator's answer APPROVED the compaction.
//
// A card carrying NO options is the ack shape: there is nothing to choose
// between, so acknowledging IS the approval and it passes. A `message` card
// approves only when the answer names one of its `recommended` labels.
//
// ⚠️ It fails CLOSED, and the skip/hidden check comes FIRST for that reason. A
// dismissed or hidden answer on a zero-option card would otherwise satisfy the
// no-options branch and run the trio against the operator's own decline — the
// measured 2026-10-17 defect, where every answer ran the sequence and answering
// "Not now" compacted the session anyway. A false approval cannot be undone; a
// false decline only leaves the session as it was, and the card may be raised
// again.
func compactApproved(item Item) bool {
	if item.Answer != nil &&
		(item.Answer.Kind == SkipAnswerKind || item.Answer.Kind == HiddenAnswerKind) {
		return false
	}
	if len(item.Options) == 0 {
		return true
	}
	approved := make(map[string]struct{}, len(item.Options))
	for _, option := range item.Options {
		if option.Recommended && strings.TrimSpace(option.Label) != "" {
			approved[strings.TrimSpace(option.Label)] = struct{}{}
		}
	}
	if len(approved) == 0 {
		return false
	}
	if item.Answer == nil || item.Answer.Kind != OptionAnswerKind {
		return false
	}
	_, ok := approved[strings.TrimSpace(item.Answer.Value)]
	return ok
}

// advance moves one target at most one step.
func (j *compactTrioJob) advance(ctx context.Context, target compactTrioTarget) {
	progress := j.progressOf(target.key)
	if progress.step >= len(CompactTrioCommands) {
		// All three commands were sent on an earlier tick but the durable
		// settlement was not written (a failed book save): retry it now, never
		// re-send, and finish only once it landed.
		if err := target.deliver(ctx); err != nil {
			glog.Warningf(
				"job=compact-trio action=deliver_settle_error item=%s error=%v",
				target.key,
				err,
			)
			return
		}
		j.finish(target.key)
		return
	}
	// Pane 0 makes the carrier resolve the pane from the session's own tty; the
	// resolved id is kept so the gates can read the composer without resolving
	// again on every tick.
	delivery := &PaneDelivery{
		SessionID:   target.sessionID,
		StoreItemID: target.storeItemID,
	}
	pane, verdict := j.resolvePane(ctx, target, delivery)
	if verdict != DeliveryOK {
		// ⚠️ A transient resolution failure must not bypass the ceiling. Left
		// unbounded, a session whose panes cannot be listed is re-probed every
		// tick forever — the same "gate that can never open" the ceiling exists
		// to bound. Restarting is safe here: nothing has been sent.
		if verdict == DeliveryRetry && j.overdue(progress) {
			j.giveUp(ctx, target, progress, "pane could not be resolved")
		}
		return
	}
	if progress.pane != pane {
		progress.pane = pane
		progress.waitingSince = j.currentDateTimeGetter.Now()
	}
	j.step(ctx, target, pane, delivery, progress)
}

// resolvePane resolves the target's pane, reporting whether the sequence may
// proceed this tick. It also finishes the target on a terminal verdict, so the
// caller never has to.
func (j *compactTrioJob) resolvePane(
	ctx context.Context,
	target compactTrioTarget,
	delivery *PaneDelivery,
) (int, DeliveryVerdict) {
	verdict, pane, reason := j.carrier.Locate(ctx, delivery)
	switch verdict {
	case DeliveryOK:
		return pane, DeliveryOK
	case DeliveryRetry:
		// A transient read failure: keep the position and try again next tick.
		return 0, DeliveryRetry
	case DeliveryNoPane:
		glog.V(2).Infof(
			"job=compact-trio action=no-pane item=%s reason=%q", target.key, reason,
		)
	default:
		glog.V(2).Infof(
			"job=compact-trio action=refuse item=%s verdict=%s reason=%q",
			target.key,
			verdict,
			reason,
		)
	}
	if target.failOnUnreachable && target.onFailed != nil {
		j.finishFailed(ctx, target, "session unreachable: "+string(verdict)+": "+reason)
		return 0, verdict
	}
	j.finish(target.key)
	return 0, verdict
}

// prepareStep reports whether the next command may be sent now, and records what the
// steps after it compare with.
func (j *compactTrioJob) prepareStep(
	ctx context.Context,
	target compactTrioTarget,
	pane int,
	progress *compactTrioProgress,
) bool {
	open, why := j.gateOpen(ctx, target.sessionID, pane, progress)
	if !open {
		if j.overdue(progress) {
			j.giveUp(ctx, target, progress, why)
		}
		return false
	}
	// ⚠️ The auto path persists `running` before the FIRST command: a re-arm that
	// cleared the pending entry in between refuses the send, and a sub-threshold
	// reading produced by the compaction itself cannot drop the in-flight
	// sequence (Clear keeps a running entry).
	if !j.startIfNeeded(ctx, target, progress) {
		return false
	}
	// ⚠️ The boundary count is read immediately BEFORE `/compact` is sent, so
	// the wait after it counts only the boundary that command produces.
	if progress.step == 1 {
		boundaries, ok := j.transcripts.CompactionBoundaries(target.sessionID)
		if !ok {
			return false
		}
		progress.boundaryBefore = boundaries
	}
	// ⚠️ The transcript mark is taken immediately BEFORE the command is typed, so
	// the next step's proof that this command's own turn finished reads from
	// here and cannot be satisfied by an earlier command's turn. It is held as
	// the PENDING mark and promoted only when the send is accepted (step): a
	// DeliveryRetry/DeliveryBusy sends nothing, and promoting it there would
	// move the mark past the previous command's own turn and wedge this step.
	if offset, ok := j.transcripts.Offset(target.sessionID); ok {
		progress.pendingMarkOffset = offset
		progress.hasPendingMark = true
	}
	return true
}

// step sends the next command when its gate is open, or records why it waited.
func (j *compactTrioJob) step(
	ctx context.Context,
	target compactTrioTarget,
	pane int,
	delivery *PaneDelivery,
	progress *compactTrioProgress,
) {
	command := CompactTrioCommands[progress.step]
	// A command that is in the session inbox is only asked about: it may be running,
	// and the boundary it produces must not be counted as one from before.
	if progress.inboxItemID == "" && !j.prepareStep(ctx, target, pane, progress) {
		return
	}
	handedOver := progress.inboxItemID
	delivery.InboxItemID = progress.inboxItemID
	verdict, why := j.carrier.TypeIntoPane(ctx, delivery, command, true)
	progress.inboxItemID = delivery.InboxItemID
	if handedOver == "" && progress.inboxItemID != "" {
		// The wait for a queued command starts when it was handed over, not when the
		// previous step ended.
		progress.waitingSince = j.currentDateTimeGetter.Now()
	}
	switch verdict {
	case DeliveryOK:
		// One record PER SEND, naming the command and the pane. This is the
		// artifact that tells an automated run from a hand-typed one.
		glog.V(2).Infof(
			"job=compact-trio action=send item=%s command=%s pane=%d step=%d/%d",
			target.key,
			command,
			pane,
			progress.step+1,
			len(CompactTrioCommands),
		)
		progress.step++
		progress.inboxItemID = ""
		// The send was accepted: the mark taken before typing becomes the bound
		// the next step's proof reads from.
		if progress.hasPendingMark {
			progress.markOffset = progress.pendingMarkOffset
			progress.hasMark = true
			progress.hasPendingMark = false
		}
		progress.waitingSince = j.currentDateTimeGetter.Now()
		if progress.step >= len(CompactTrioCommands) {
			j.finishDelivered(ctx, target, pane)
		}
	case DeliveryRetry, DeliveryBusy:
		// The session does not have the command yet, so the position is unchanged.
		// ⚠️ The ceiling applies whether or not the command was handed to the session
		// inbox: an unreachable claude-wrapper or an unreadable chain keeps the gate
		// open, so without it the job would ask again every tick forever.
		if j.overdue(progress) {
			j.giveUp(ctx, target, progress, why)
		}
	default:
		glog.V(2).Infof(
			"job=compact-trio action=stop item=%s command=%s step=%d/%d verdict=%s reason=%q",
			target.key,
			command,
			progress.step+1,
			len(CompactTrioCommands),
			verdict,
			why,
		)
		j.finishFailed(ctx, target, why)
	}
}

// startIfNeeded persists the auto path's `running` state before the FIRST
// command. It reports whether the send may proceed.
//
// ⚠️ A persistent MarkStarted error (e.g. a failing book save) must not spin
// every tick forever: it applies the same idle ceiling as a closed gate.
func (j *compactTrioJob) startIfNeeded(
	ctx context.Context,
	target compactTrioTarget,
	progress *compactTrioProgress,
) bool {
	if progress.step != 0 || target.onStarted == nil {
		return true
	}
	if err := target.onStarted(ctx); err != nil {
		glog.Warningf(
			"job=compact-trio action=start_refused item=%s reason=%v",
			target.key,
			err,
		)
		if j.overdue(progress) {
			j.giveUp(ctx, target, progress, "start refused: "+err.Error())
		}
		return false
	}
	return true
}

// record writes the sequence's terminal outcome to the store.
//
// ⚠️ This is the DURABLE half of "never compact twice": `finished` forgets on
// restart, the attempt record does not. A failure is logged and never stops the
// tick — the sequence has already ended either way.
func (j *compactTrioJob) record(
	ctx context.Context,
	item Item,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) {
	if _, err := j.store.RecordAttemptWithReason(
		ctx, item.ItemID, compactTrioCarrier, outcome, reason, targetSession,
	); err != nil {
		glog.Warningf(
			"job=compact-trio action=attempt_error item=%s outcome=%s error=%v",
			item.ItemID,
			outcome,
			err,
		)
	}
}

// settleHeld moves a delivered card from HELD (open + answered_at) to answered.
//
// ⚠️ A failure is logged and never stops the tick: the sequence has already run,
// and the delivery record is what proves it. See trioAlreadySettled.
func (j *compactTrioJob) settleHeld(ctx context.Context, item Item) {
	if _, err := j.store.SettleAnswer(ctx, item.ItemID); err != nil {
		glog.Warningf(
			"job=compact-trio action=settle_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
}

// gateOpen reports whether the next command may be typed, and why not.
//
// Two halves, and both are required because they fail differently. The composer
// half catches the operator's own half-typed input, which Enter would submit.
// The transcript half catches a running turn: its input box is drawn and EMPTY,
// so the composer alone reads "empty" for a session that will swallow the text
// without ever submitting it — the measured 2026-10-17 defect, where `/compact`
// was typed while `prepare-compact` still ran, every Enter was spent, and the
// text left in the composer made every later retry read "busy".
func (j *compactTrioJob) gateOpen(
	ctx context.Context,
	sessionID string,
	pane int,
	progress *compactTrioProgress,
) (bool, string) {
	// `post-compact` is gated on a NEW compaction boundary. An emptiness-only
	// gate would fire it mid-compaction, losing exactly what the sequence exists
	// to preserve.
	if progress.step == len(CompactTrioCommands)-1 {
		boundaries, ok := j.transcripts.CompactionBoundaries(sessionID)
		if !ok {
			return false, "transcript unreadable"
		}
		if boundaries <= progress.boundaryBefore {
			return false, "no new compaction boundary"
		}
	}
	// ⚠️ A command is sent only once the PREVIOUS command's own turn is proven
	// to have started and finished in the transcript. The quiet window alone is
	// not proof: right after a command is typed the new turn is not written yet,
	// so the old silence still satisfies the mtime check and the next command
	// went out 2–9 s later, into the running turn (measured 2026-12-29: the
	// `9b4cdc8c` sequence — prepare 00:46:19Z, `/compact` 00:46:22Z, prepare
	// finished 00:48:10Z).
	if progress.step > 0 {
		if !j.transcripts.CommandTurnCompleted(
			sessionID,
			CompactTrioCommands[progress.step-1],
			progress.mark(),
		) {
			return false, "previous command not finished"
		}
	} else if command, unfinished := j.transcripts.UnfinishedCommand(
		sessionID,
		CompactTrioCommands,
	); unfinished {
		// ⚠️ A controller restart mid-sequence has no byte mark: the transcript
		// tail is the only proof, and without this check the restarted job would
		// type prepare-compact into the turn that is still running.
		return false, "previous command not finished: " + command
	}
	if j.writer.ComposerState(ctx, pane) != ComposerEmpty {
		return false, "composer not empty"
	}
	if j.holdsOpenQuestion(ctx, sessionID) {
		return false, "open question"
	}
	modified, ok := j.transcripts.ModifiedAt(sessionID)
	if !ok {
		return false, "transcript unreadable"
	}
	if j.currentDateTimeGetter.Now().Time().Sub(modified) < CompactTrioQuiet {
		return false, "transcript still being written"
	}
	return true, "idle"
}

// holdsOpenQuestion reports whether the session's live record names an open
// question.
//
// ⚠️ Only a LIVE record blocks: a stale or absent record is a snapshot that
// cannot speak for the session now, and treating it as "open" would stall
// compaction on every session whose writer stopped. A read error is treated as
// "may hold an open question" — the safe direction is not typing into a session
// parked on a prompt.
func (j *compactTrioJob) holdsOpenQuestion(ctx context.Context, sessionID string) bool {
	if j.sessionRecords == nil || j.sessionProjector == nil {
		return false
	}
	record, ok, err := j.sessionRecords.Get(ctx, sessionID)
	if err != nil {
		glog.Warningf(
			"job=compact-trio action=record_read_error session=%s error=%v",
			sessionID,
			err,
		)
		return true
	}
	if !ok {
		return false
	}
	read := j.sessionProjector.Project(record)
	if !read.Live {
		return false
	}
	return read.Question != nil && read.Question.IsOpen()
}

// overdue reports whether the current step has waited past its ceiling.
func (j *compactTrioJob) overdue(progress *compactTrioProgress) bool {
	ceiling := CompactTrioIdleCeiling
	if progress.step == len(CompactTrioCommands)-1 {
		ceiling = CompactTrioBoundaryCeiling
	}
	return j.currentDateTimeGetter.Now().Sub(progress.waitingSince) >
		libtime.Duration(ceiling)
}

// giveUp handles a step that waited past its ceiling.
//
// ⚠️ A sequence that has already sent `/compact` NEVER restarts. Restarting
// would re-run `prepare-compact` and `/compact`, i.e. compact the session a
// second time — and the runbook's own rule is the opposite: "No drop → report
// COMPACT FAILED and stop. Never retry: a retry loop against a wedged session is
// worse than a full context." A sequence that has sent nothing, or only
// `prepare-compact`, may restart, bounded — that is the reference watcher's
// documented cooldown cost (one extra prepare turn), and it is the only way a
// session that was busy at the moment the card was approved ever makes progress.
// A command still waiting in the session inbox ends the sequence instead: it cannot
// be withdrawn, and restarting would send the sequence again while it may still run.
func (j *compactTrioJob) giveUp(
	ctx context.Context,
	target compactTrioTarget,
	progress *compactTrioProgress,
	why string,
) {
	if progress.step > 1 {
		glog.Warningf(
			"job=compact-trio action=compact_failed item=%s step=%d/%d reason=%q",
			target.key,
			progress.step+1,
			len(CompactTrioCommands),
			why,
		)
		j.finishFailed(ctx, target, why)
		return
	}
	// ⚠️ A command already in the session inbox cannot be withdrawn (the inbox has no
	// cancel, and a bare line expires only after hours). Restarting would send the
	// sequence again while that command may still run — for `/compact` that is a
	// second compaction. Wait for its terminal state is not bounded, so an overdue
	// queued command ends the sequence instead.
	if progress.inboxItemID != "" {
		glog.Warningf(
			"job=compact-trio action=compact_failed item=%s step=%d/%d inbox_item=%s reason=%q",
			target.key,
			progress.step+1,
			len(CompactTrioCommands),
			progress.inboxItemID,
			why,
		)
		j.finishFailed(ctx, target, why)
		return
	}
	progress.restarts++
	if progress.restarts > CompactTrioRestarts {
		glog.Warningf(
			"job=compact-trio action=abandon item=%s step=%d/%d restarts=%d reason=%q",
			target.key,
			progress.step+1,
			len(CompactTrioCommands),
			progress.restarts-1,
			why,
		)
		j.finishFailed(ctx, target, why)
		return
	}
	glog.V(2).Infof(
		"job=compact-trio action=restart item=%s step=%d/%d restarts=%d reason=%q",
		target.key,
		progress.step+1,
		len(CompactTrioCommands),
		progress.restarts,
		why,
	)
	progress.step = 0
	progress.inboxItemID = ""
	progress.boundaryBefore = 0
	progress.hasMark = false
	progress.hasPendingMark = false
	progress.waitingSince = j.currentDateTimeGetter.Now()
}

// progressOf returns the target's progress record, creating it on first
// sighting.
func (j *compactTrioJob) progressOf(key string) *compactTrioProgress {
	if progress, ok := j.progress[key]; ok {
		return progress
	}
	progress := &compactTrioProgress{waitingSince: j.currentDateTimeGetter.Now()}
	j.progress[key] = progress
	return progress
}

// finish ends a target's sequence for good.
//
// ⚠️ It records the target in `finished` rather than only forgetting its
// progress, because a forgotten progress record is indistinguishable from one
// never seen — and the next tick would create a fresh one and re-run the
// sequence from `prepare-compact`. After a compaction that means compacting the
// session a second time, which is the one outcome the ceiling exists to prevent.
func (j *compactTrioJob) finish(key string) {
	delete(j.progress, key)
	j.finished[key] = struct{}{}
	for session, claimedBy := range j.claimed {
		if claimedBy == key {
			delete(j.claimed, session)
		}
	}
}

// claimAutoEntry marks a pending auto entry as running for a card-driven
// sequence, recording the card's item id as the claimer so a controller restart
// still knows the entry belongs to the card. A missing or non-pending entry is a
// no-op; a failed write is returned so the card does not send.
func (j *compactTrioJob) claimAutoEntry(ctx context.Context, sessionID, key string) error {
	if j.autoBook == nil {
		return nil
	}
	if err := j.autoBook.ClaimCard(ctx, sessionID, key); err != nil {
		return errors.Wrap(ctx, err, "claim auto compact entry for card failed")
	}
	claimedBy, err := j.autoBook.ClaimedBy(ctx, sessionID)
	if err != nil {
		return errors.Wrap(ctx, err, "read auto compact claim failed")
	}
	if claimedBy == key {
		j.claimed[sessionID] = key
		// ⚠️ Drop any progress record an earlier pending probe left for the auto
		// target: it never sent a command, and keeping it would make the auto
		// path read the card-claimed entry as in flight.
		delete(j.progress, autoCompactProgressKey(sessionID))
	}
	return nil
}

// Compile-time guard: the job must satisfy its own interface.
var _ CompactTrioJob = (*compactTrioJob)(nil)
