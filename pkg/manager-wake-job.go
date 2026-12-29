// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// ManagerWakeInterval is how often the wake job runs a pass when no change
// signal arrives.
//
// ⚠️ The 10 s value is the owning task's SC2 target (raised → woken within
// 10 s), not a free choice. It is the backstop only: a store write signals the
// notifier, and the job runs a pass on that signal without waiting for a tick.
const ManagerWakeInterval = 10 * time.Second

// ManagerWakeReemitAfter is how long a kept entry may sit with no emission
// before the job re-types it.
//
// ⚠️ It is keyed on the entry's LAST EMISSION, never on the pass: an open card
// whose wake may have been lost is recovered inside the next window, while an
// entry that is still open is never re-typed once per pass. The value is the
// Python filter's own re-emit default (3600 s), and it has NO disable value —
// `0` would mean "re-type on every pass", the hot loop this replaces.
const ManagerWakeReemitAfter = time.Hour

// ManagerWakeBatchWindow is the longest one producer session's entering cards
// are coalesced before they are typed as one line.
//
// ⚠️ It is a DELAY, never a drop: every card that enters inside the window is
// named in the batched line when the window closes. The window exists because a
// producer session often raises a burst of cards together — a manager turn spent
// on the first one re-reads a board that is about to carry the rest.
//
// ⚠️ It is a CAP, not the expected wait, and it may never exceed the tick. A
// batch normally closes on the first pass that finds it quiet, so the window
// only bounds a batch that keeps growing. A window longer than
// ManagerWakeInterval therefore buys no coalescing a tick does not already give
// and spends the difference as pure latency on every card. Deriving it from the
// interval rather than restating a literal keeps the two from drifting apart
// again.
const ManagerWakeBatchWindow = ManagerWakeInterval / 2

// ManagerWakeEmissionLogPath is where every pane write is recorded.
//
// ⚠️ Fixed beside the job, not a config knob: the emission record is what makes
// `raised_at → woken_at` measurable, so a repointable path would make the measurement
// a property of the host. A `const` enforces that; a `var` would not. It sits outside
// `~/.claude/state` (the daemon's tree); `resolvedPath` expands the `~/` at use.
const ManagerWakeEmissionLogPath = "~/Library/Application Support/attention-controller/manager-wake/emissions.jsonl"

// managerWakeLinePrefix opens a wake line. A wake is not an answer, so the line
// is typed bare — it carries no delivery prefix and no card id.
const managerWakeLinePrefix = "attention gate:"

// managerWakeLabelMax bounds the payload an item contributes to its wake line,
// in runes, so one long card cannot paste a page into a manager's composer.
const managerWakeLabelMax = 160

// managerClearedLinePrefix opens the line that announces a gate leaving the set.
const managerClearedLinePrefix = "attention cleared:"

// managerLedgerRole is the ledger's own marker for a manager row. ONLY an
// explicit `manager` counts; a row with no role reads as a worker, which is the
// fail-open direction that cannot silence a fleet.
const managerLedgerRole = "manager"

// managerLedgerRoleHuman is the ledger's marker for the operator's own
// workspace, opened into the Direct window by `/supervisor:open --flagged`.
//
// ⚠️ It fails CLOSED in the opposite direction from managerLedgerRole: only an
// explicit `human` matches, so a row with no role, a null role or no row at all
// is NOT human. The two defaults point opposite ways because the failure
// directions do — absence reads as a manager so a pre-field record cannot
// silence the fleet, and reads as not-human so an unrecorded session cannot be
// silently excluded, which is that same silence reached from the other side.
const managerLedgerRoleHuman = "human"

// ManagerWakeEmission is one record of one pane write.
//
// It exists so the wake has a producer: a criterion measuring
// `raised_at → woken_at` against a wake with no record could only be ticked
// from a hand-written log line.
type ManagerWakeEmission struct {
	// ItemID is the attention item the wake named, when the wake named exactly
	// one. A batched wake names every card it carries in ItemIDs and leaves this
	// empty.
	ItemID ItemID `json:"item_id"`
	// ItemIDs is every attention item the wake named. It is empty for a
	// transcript wake, which names at most one card, in ItemID.
	ItemIDs []ItemID `json:"item_ids,omitempty"`
	// ItemCreatedAt is each named item's own CreatedAt, in the same order as
	// ItemIDs.
	//
	// ⚠️ "Same length as ItemIDs" holds only for records written after this field
	// existed. Every earlier line in the log carries ItemIDs with no
	// ItemCreatedAt, so a reader MUST tolerate a missing or short array and fall
	// back to the id alone rather than indexing it.
	//
	// ⚠️ It exists because an item id is NOT unique across incarnations. The id
	// is `sha256(session:kind:detail)`, so a card that is closed and later raised
	// again reuses it, and a reopen or a duplicate-suppressed push rewrites the
	// item's CreatedAt in place. A join keyed on the id alone therefore pairs an
	// old emission with a new creation. Carrying the creation stamp the wake
	// actually saw makes the pair unambiguous: (ItemID, CreatedAt) names one
	// incarnation.
	//
	// It is parallel to ItemIDs rather than a struct per item so a reader that
	// only wants ids keeps the existing `item_ids` shape. A record that names no
	// card carries neither field.
	ItemCreatedAt []libtime.DateTime `json:"item_created_at,omitempty"`
	// Carrier is which path typed the wake: `typed_line` for the pane write the
	// job makes itself, `store_drain` for the turn-boundary drain. Empty on
	// records written before this field existed.
	//
	// ⚠️ It is what lets a latency measurement split the two populations. Without
	// it a reader can see that a card was woken but not whether its composer was
	// free (typed line) or busy past the budget (drain) — and those are the two
	// distributions the defect is about.
	Carrier string `json:"carrier,omitempty"`
	// ManagerSession is the manager session the wake was typed into.
	ManagerSession string `json:"manager_session"`
	// EmittedAt is the clock reading the write was made at.
	EmittedAt libtime.DateTime `json:"emitted_at"`
}

// newBatchEmission builds one emission naming every item in one delivery.
//
// ⚠️ It is the ONE place the parallel-array invariant lives: ids and creation
// stamps are appended together, so they cannot drift apart, and the single-id
// field is set only when the delivery named exactly one card.
func newBatchEmission(
	manager string,
	carrier string,
	at libtime.DateTime,
	items []Item,
) ManagerWakeEmission {
	ids := make([]ItemID, 0, len(items))
	createdAt := make([]libtime.DateTime, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ItemID)
		createdAt = append(createdAt, item.CreatedAt)
	}
	emission := ManagerWakeEmission{
		ManagerSession: manager,
		Carrier:        carrier,
		EmittedAt:      at,
		ItemIDs:        ids,
		ItemCreatedAt:  createdAt,
	}
	if len(ids) == 1 {
		emission.ItemID = ids[0]
	}
	return emission
}

// ManagerWakeEmissionSink records one emission.
type ManagerWakeEmissionSink interface {
	// Append writes one record. A failure is logged and never stops the wake:
	// the line has already reached the manager.
	Append(ctx context.Context, emission ManagerWakeEmission) error
}

// ManagerWakeJob wakes a manager for the gates it owns.
//
// ⚠️ It replaces the per-manager `gate-owner-filter.py` poll: the ownership
// graph is computed here, once per pass, over the store, the spawn ledger and
// the registry this process already holds — and only the entries that ENTER a
// manager's kept set are typed into that manager's pane. A manager re-reading a
// fleet-wide feed every 60 s pays a full turn for every foreign wake; a push
// that knows the ownership graph pays one turn per gate it actually owns.
type ManagerWakeJob interface {
	// Run runs a pass on every change signal and on every tick until the
	// context is cancelled. A failed pass is logged and the loop continues: a
	// missed pass costs one interval and loses nothing.
	Run(ctx context.Context) error

	// WakeOnce runs one pass. It is a seam so a spec can drive a pass
	// deterministically instead of racing a ticker.
	WakeOnce(ctx context.Context) error
}

// ManagerWakeOption adjusts the job's tick.
type ManagerWakeOption func(*managerWakeJob)

// WithManagerWakeInterval overrides the tick interval. It is a seam for specs,
// not a deployment knob: the production value is ManagerWakeInterval.
func WithManagerWakeInterval(interval time.Duration) ManagerWakeOption {
	return func(job *managerWakeJob) {
		job.interval = interval
	}
}

// WithManagerWakeMinPassInterval overrides the floor between two
// change-triggered passes. It is a seam for specs, not a deployment knob: the
// production value is managerWakeMinPassInterval.
func WithManagerWakeMinPassInterval(interval time.Duration) ManagerWakeOption {
	return func(job *managerWakeJob) {
		job.minPassInterval = interval
	}
}

// WithManagerWakeGoalScope enables the foreign-goal exclusion. Without it the
// job keeps every gate the spawn edge keeps — the behaviour before the vault was
// consulted, which is what a spec that does not care about scoping should get.
func WithManagerWakeGoalScope(scope GoalScope) ManagerWakeOption {
	return func(job *managerWakeJob) {
		job.goalScope = scope
	}
}

// WithManagerWakeFleetRegistry enables the unowned-class routing. Without it the
// job keeps an unowned gate for every manager — the behaviour before this change,
// which is what a spec that does not care about fleet routing should get.
func WithManagerWakeFleetRegistry(registry FleetManagerRegistry) ManagerWakeOption {
	return func(job *managerWakeJob) {
		job.fleet = registry
	}
}

// WithManagerWakeTranscriptSource adds the transcript-and-registry source beside
// the store source. It is an option, not a constructor parameter, so the one
// registration site and every spec keep their call shape.
func WithManagerWakeTranscriptSource(
	source ManagerTranscriptSource,
	tracker ManagerGateTracker,
) ManagerWakeOption {
	return func(job *managerWakeJob) {
		job.transcriptSource = source
		job.gateTracker = tracker
	}
}

// WithManagerWakeLiveness enables the orphaned-park reaper: an open `park:<sid8>`
// card whose session is no longer live is closed with the empty
// (producer-retract) arm. Without it the reaper is a no-op, which is the
// behaviour before this change — a dead manager's park card sat until its 24 h
// expiry with no control on the board that could clear it.
//
// ⚠️ Pass the same checker the store prunes through. With `session-liveness=off`
// that is NewAlwaysLiveSessionLivenessChecker, whose every verdict is live, so
// the reaper correctly closes nothing there.
func WithManagerWakeLiveness(liveness SessionLivenessChecker) ManagerWakeOption {
	return func(job *managerWakeJob) {
		job.liveness = liveness
	}
}

// NewManagerWakeJob creates the wake job.
//
// currentDateTimeGetter is injected rather than reached for, because both the
// re-emit window and the recorded emission timestamp are decisions about
// elapsed time, and a spec has to be able to move the clock instead of sleeping
// through an hour.
func NewManagerWakeJob(
	store AttentionStore,
	ledger SessionLedgerStore,
	provenance ProvenanceResolver,
	carrier PaneCarrier,
	notifier AttentionChangeNotifier,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
	sink ManagerWakeEmissionSink,
	options ...ManagerWakeOption,
) ManagerWakeJob {
	job := &managerWakeJob{
		store:                 store,
		ledger:                ledger,
		provenance:            provenance,
		carrier:               carrier,
		notifier:              notifier,
		currentDateTimeGetter: currentDateTimeGetter,
		sink:                  sink,
		interval:              ManagerWakeInterval,
		minPassInterval:       managerWakeMinPassInterval,
		reemitAfter:           ManagerWakeReemitAfter,
		emitted:               map[string]map[ItemID]libtime.DateTime{},
		parks:                 map[string]string{},
		pending:               map[string]map[string]*managerWakeBatch{},
		ledgerCache:           &wakeLedgerCache{},
	}
	for _, option := range options {
		option(job)
	}
	return job
}

type managerWakeJob struct {
	store                 AttentionStore
	ledger                SessionLedgerStore
	provenance            ProvenanceResolver
	carrier               PaneCarrier
	notifier              AttentionChangeNotifier
	currentDateTimeGetter libtime.CurrentDateTimeGetter
	sink                  ManagerWakeEmissionSink
	interval              time.Duration
	minPassInterval       time.Duration
	reemitAfter           time.Duration

	// transcriptSource is the job's second source; nil disables the transcript
	// arm, so a spec built without the option runs exactly the store arm.
	transcriptSource ManagerTranscriptSource
	// gateTracker owns the transcript arm's history: the previous gated set, the
	// content keys and the park ages.
	gateTracker ManagerGateTracker
	// goalScope is the vault's ownership answer; nil disables the foreign-goal
	// exclusion, so a spec built without the option keeps every gate the spawn
	// edge keeps.
	goalScope GoalScope
	// fleet is the Fleet Manager registration list; nil disables the unowned
	// routing, so a spec built without it keeps the pre-change behaviour.
	fleet FleetManagerRegistry
	// liveness is the job's own session-liveness probe, read only by the
	// orphaned-park reaper. nil disables the reaper, so a spec built without the
	// option keeps the pre-change behaviour: a dead manager's park card is left
	// to expire.
	//
	// ⚠️ It is a checker of its own rather than store.IsSessionLive, which
	// answers false BOTH for a nil checker and for an empty session id. A reaper
	// reading that verdict could not tell "the session died" from "nobody wired a
	// checker", and would close a live card in the second case.
	liveness SessionLivenessChecker
	// ledgerCache holds the ledger-derived maps for managerWakeLedgerTTL.
	ledgerCache *wakeLedgerCache
	// lastWakePrune is when PruneWakeEvents last ran. Guarded by passMu.
	lastWakePrune libtime.DateTime
	// passMu serializes passes. It is TryLock'd rather than Lock'd so two
	// overlapping passes cannot both diff against the same previous set and
	// type the same entry twice: the second pass is skipped, and the next pass
	// diffs against the set the first one committed.
	//
	// ⚠️ It guards `emitted` and `parks` as well as the pass itself — one lock
	// for one piece of state is why no second mutex exists here.
	passMu sync.Mutex
	// emitted is, per manager session, the last emission timestamp of each kept
	// item. An entry absent from a manager's map ENTERED the kept set since the
	// last pass, which is the only thing that emits.
	emitted map[string]map[ItemID]libtime.DateTime
	// parks names the manager sessions whose pane could not be written, with
	// the verdict that parked them. A park clears on liveness, exactly as a
	// delivery park does.
	parks map[string]string
	// pending is, per manager session, the batches awaiting a quiet pass or the
	// window cap: keyed by producer session, each holding the items that entered
	// and the time the first of them did. It is the buffer flushPending closes.
	pending map[string]map[string]*managerWakeBatch
}

// managerWakeBatch is one producer session's pending delivery.
type managerWakeBatch struct {
	// firstSeen is when the batch's first item entered. The window is measured
	// from it, so a later arrival joins the batch instead of restarting the
	// clock.
	firstSeen libtime.DateTime
	// lastSeen is when the batch last grew. A pass whose clock is later than
	// this saw no new card, so the producer has stopped raising and the line may
	// be typed without waiting out the window.
	lastSeen libtime.DateTime
	// deferredAt is when a delivery attempt was deferred (a busy or unreadable
	// pane). A batch carrying it waits out the window before it is re-probed, so
	// a busy pane costs one probe per window rather than one per store-change
	// signal. Zero means no attempt has been deferred.
	deferredAt libtime.DateTime
	// queued is set when a delivery attempt was deferred and logged as a
	// wake_queued; the successful delivery then logs wake_drained with the same
	// item ids, so the retention is observable rather than asserted.
	queued bool
	// passes counts the probes this batch has survived. It separates "the batch is
	// young and the pane is busy" from "the batch has been re-probed dozens of
	// times without delivery" when an enqueue lag is investigated: a large age
	// with one pass is a scheduling gap, a large age with many passes is a pane
	// that never opened.
	passes int
	// items are the batch's items, in the order they entered.
	items []Item
}

// WakeOnce computes every live manager's kept set and types the entries that
// entered it.
//
// ⚠️ Fail-open: a store or ledger read that fails emits nothing and returns the
// error, which Run logs. Emitting on a partial read would wake a manager for an
// ownership decision made from half the ledger — an unknown destination is not
// a reason to drop, but it is also not a reason to type.
func (j *managerWakeJob) WakeOnce(ctx context.Context) error {
	if !j.passMu.TryLock() {
		glog.V(2).Infof("job=manager-wake action=pass_skipped reason=overlapping")
		return nil
	}
	defer j.passMu.Unlock()
	startedAt := j.currentDateTimeGetter.Now()
	pass, err := j.newPass(ctx)
	if err != nil {
		return err
	}
	// The reaper runs before the per-manager loop and outside it. It is keyed on
	// a session being GONE, and a gone session is never in `pass.managers` — so
	// the loop below can never reach its card.
	pass.reapOrphanedParkCards()
	pass.reapExpiredHeldParkCards()
	// ⚠️ The transcript arm's shared reads are taken ONCE per pass, before the
	// manager loop. `GateStates` re-reads the registry and re-globs the whole
	// transcript tree on every call, and the loop used to call it once per
	// manager — so a pass paid managers × whole-tree-glob where one glob would do.
	// Measured 2026-12-11: `gatereads_s / managers` is flat at 112–135 ms across
	// manager counts 3, 8 and 16 (a per-CALL cost, not a per-pass one), and one
	// glob of `~/.claude/projects` (9 303 project dirs, 147 829 files) costs
	// 0.29–0.52 s on an idle machine. A gate state depends only on its session and
	// the pass-level inputs, never on which manager is asking, so one reading
	// serves every manager unchanged.
	pass.prepareTranscriptArm()
	// The wake record is pruned at most once per wakePruneInterval and never on a
	// delivery check's path: the prune walks every key, so pruning per item would
	// put the full-bucket cost straight back where the prefix scan just removed it.
	j.pruneWakeEvents(ctx)
	// ⚠️ setup_s is the WHOLE of newPass — the store+ledger read, but also
	// resolveFleetManager, liveManagers and addLiveGoalOwners (a ReadDir walk
	// over goal pages). Provenance is resolved lazily in provenanceFor, only for
	// the items a wake line is built for. It is deliberately NOT called read_s:
	// naming it after the store read is the misattribution that made two earlier
	// readings wrong. store_s and transcript_s below are the arms that do the
	// typing, and they are the ones that answer "where did the pass go".
	setupAt := j.currentDateTimeGetter.Now()
	// One pass over every manager. channelAbortTouched is a monotonic total, so the
	// before/after delta is this pass's touched-path count — exact because WakeOnce
	// holds passMu and overlapping passes are skipped. The cap is ONE global map, so
	// the union across managers is the number the cap question needs, not any single
	// manager's GateStates count.
	touchedBefore := channelAbortTouched.Load()
	for _, manager := range pass.managers {
		if ctx.Err() != nil {
			return nil
		}
		pass.wake(manager)
	}
	touched := channelAbortTouched.Load() - touchedBefore
	channelAbortTouchedPerPass.Store(touched)
	glog.V(2).Infof(
		"job=manager-wake action=channel_abort_pass_touched touched=%d managers=%d",
		touched, len(pass.managers),
	)
	pending := 0
	for _, byProducer := range j.pending {
		for _, batch := range byProducer {
			pending += len(batch.items)
		}
	}
	pass.stats.pending = pending
	glog.V(2).Infof(
		"job=manager-wake action=pass_elapsed setup_s=%.3f store_s=%.3f transcript_s=%.3f gatereads_s=%.3f storeviews_s=%.3f observe_s=%.3f typing_s=%.3f total_s=%.3f managers=%d items=%d kept=%d enqueued=%d flushed=%d pending=%d parked=%d gate_states=%d",
		setupAt.Sub(startedAt).Duration().Seconds(),
		pass.stats.storeS,
		pass.stats.transcriptS,
		pass.stats.gateReadsS,
		pass.stats.storeViewsS,
		pass.stats.observeS,
		pass.stats.typingS,
		j.currentDateTimeGetter.Now().Sub(startedAt).Duration().Seconds(),
		len(pass.managers),
		len(pass.items),
		pass.stats.kept,
		pass.stats.enqueued,
		pass.stats.flushed,
		pass.stats.pending,
		pass.stats.parked,
		pass.stats.gateStates,
	)
	return nil
}

// newPass reads one pass's inputs.
func (j *managerWakeJob) newPass(ctx context.Context) (*wakePass, error) {
	// ⚠️ Read, never ReadBoard: the population source already drops expired
	// items, so the job adds no second expiry check.
	items, err := j.store.Read(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read attention items failed")
	}
	owners, spawnerChildren, err := j.ledgerMaps(ctx)
	if err != nil {
		return nil, err
	}
	pass := &wakePass{
		job:             j,
		ctx:             ctx,
		items:           items,
		owners:          owners,
		live:            map[string]bool{},
		trackedCache:    map[string][]string{},
		statesCache:     map[string]ManagerGateStates{},
		spawnerChildren: spawnerChildren,
		now:             j.currentDateTimeGetter.Now(),
	}
	pass.fleetManager = pass.resolveFleetManager()
	pass.managers = pass.liveManagers()
	pass.managers = pass.addLiveGoalOwners(pass.managers)
	pass.clearParksNotLive()
	return pass, nil
}

// wakePass is one pass's read state: the ledger rows, the provenance and a
// liveness cache, so a pass asks the registry once per session rather than once
// per (manager, item) pair.
type wakePass struct {
	job        *managerWakeJob
	ctx        context.Context
	items      Items
	owners     map[string]SessionLedgerEntry
	provenance Provenances
	// provenanceAsked records the items provenanceFor has already resolved in
	// this pass, so an item with no provenance is not re-resolved per batch.
	provenanceAsked map[ItemID]struct{}
	managers        []string
	fleetManager    string
	live            map[string]bool
	// tierCache memoises OwnerTier for the pass. ⚠️ `keeps()` asks it once per
	// (manager, item) pair, and for a manager whose subject is only on a goal
	// page the answer walks `ReadDir` plus the goal pages until the stamp
	// matches. Without this, one pass costs items × managers × goal pages.
	tierCache map[string]tierResolution
	now       libtime.DateTime
	// transcriptStates is the pass's ONE GateStates reading, keyed by session id.
	// Every manager's slice is a projection of it: a gate state depends on its
	// session and the pass-level inputs only, never on which manager is asking.
	transcriptStates map[string]ManagerGateState
	// trackedCache memoises trackedFor(manager) for the pass. trackedFor scans
	// every ledger row, and the pass asks it up to four times per manager
	// (trackedSessions, prepareAnsweredUnion's statesFor, wakeTranscript's
	// statesFor, and the Observe/retract paths) — measured 2026-12-16 in the
	// after4 profile: 0.18 s (2.25 % of samples) across 66 passes.
	trackedCache map[string][]string
	// spawnerChildren indexes the ledger by spawner once per pass, so trackedFor
	// is a lookup rather than a scan of every ledger row per manager (0.18 s in
	// the after5 profile, all of it trackedSessions).
	spawnerChildren map[string][]string
	// statesCache memoises statesFor(manager) for the pass. transcriptStates is
	// fixed before any caller runs, so the projection is identical on every call.
	statesCache map[string]ManagerGateStates
	// transcriptArmReady is true once the arm's shared reads succeeded. False
	// means the arm is disabled (no source or no tracker) or its single read
	// failed, and every manager skips it — the same outcome as the old per-manager
	// error path, with one log line instead of one per manager.
	transcriptArmReady bool
	// transcriptOpen is `managerOpenView(p.items)`, built once: it reads only
	// pass-level input, so it is identical for every manager.
	transcriptOpen *ManagerOpenView
	// transcriptAnsweredByKey caches the park-answer view PER PRODUCER SET.
	// It is still taken only when a manager actually has a parked session.
	//
	// ⚠️ Keyed, not a single bool. A pass-wide bool was computed from the FIRST
	// parked manager's states and then served to every later manager, so a manager
	// with a different parked worker re-posted an already-answered park — the exact
	// defect this read exists to prevent (bot review on #555, chunk 2). The key is
	// the sorted producer id set, so two managers parking the same sessions share
	// one read and different sets never share an answer.
	transcriptAnsweredByKey map[string]*ManagerAnswerView
	// transcriptAnsweredUnion is the pass's ONE answered-history read, taken
	// over the UNION of every unparked manager's parked producer set. It is never
	// served unfiltered: managerStoreViews filters it per manager through
	// managerAnswerViewFor, so each manager still sees only its own producer
	// set's answers — the #555 invariant holds while one AnsweredByProducersJSON walk covers
	// every manager. Nil means the read failed or nothing was parked.
	transcriptAnsweredUnion *ManagerAnswerView
	// stats is this pass's work tally and per-stage time, logged once at the end
	// as action=pass_elapsed. ⚠️ It exists because the job could not say WHERE a
	// pass's time went: between `keeps()`, the enqueue condition, the flush gate
	// and the transcript arm, a pass was a black box, and every attempt to
	// attribute its cost from the outside was an inference rather than a reading.
	stats passStats
}

// passStats is one pass's countable work and its per-stage time.
//
// ⚠️ The counts alone cannot say where a pass's seconds went — two passes with
// identical kept/enqueued/flushed can differ by tens of seconds depending on
// typing and transcript cost — so the two arms of `wake()` carry their own
// elapsed time as well.
type passStats struct {
	// kept is how many (manager, item) PAIRS `keeps()` admitted. It is not
	// comparable with the pass's distinct item count.
	kept int
	// enqueued is how many entries entered a batch buffer this pass.
	enqueued int
	// flushed is how many entries a batch actually typed this pass.
	flushed int
	// parked is how many managers the pass skipped for a park.
	parked int
	// gateStates is how many gate states the transcript arm projected and handed
	// to the tracker this pass — the sum of `len(statesFor(manager))` over every
	// manager the arm ran for. It is the output-volume half of the output-
	// equivalence probe (docs/manager-wake.md): divided by (managers × passes)
	// it reads states per manager-pass, a statistic that does NOT track the
	// store's item population because `GateStates` returns one state per
	// requested tracked session whatever the session's decision is. It changes
	// when the projection changes (unfiltered: managers × the union; dropped:
	// zero for the dropped manager), which is what the probe must catch.
	gateStates int
	// pending is how many entries were still buffered when the pass ended. A
	// pass with enqueued > 0 and flushed == 0 is not necessarily slow: the batch
	// may be waiting out its window, a park, or the wake budget, and this count
	// is what tells those apart.
	pending int
	// storeS and transcriptS are the two arms of `wake()`, summed over managers.
	storeS      float64
	transcriptS float64
	// The transcript arm is four calls per manager. Timing the arm says it is
	// expensive, not which call is — and a fix aimed at the arm rather than at
	// the call repeats the mistake of fixing the stage above the one holding the
	// time. These four split it.
	gateReadsS  float64
	storeViewsS float64
	observeS    float64
	typingS     float64
}

// tierResolution is one memoised OwnerTier answer.
type tierResolution struct {
	target Target
	ok     bool
}

// liveManagers returns the sessions this pass computes a kept set for: the
// ledger's live `role: manager` rows PLUS the registry's live Fleet Manager,
// sorted so a pass is reproducible.
//
// ⚠️ The ledger alone is not enough, and the gap was silent. `keeps()` routes
// the unowned class and the task-with-no-goal class to the Fleet Manager ALONE
// (via `isFleetManager`, which reads the REGISTRY), but a Fleet Manager started
// in a plain tab writes no ledger row — measured 2026-11-26: `9564fdf5`,
// `7f512f18`, `52b0bf3e` and `1b75167a` are all absent from
// `GET /api/1.0/session-ledger`. So `keeps()` kept those cards for a manager
// this loop never iterated, and no wake was typed for them at all. Measured
// 2026-11-25T19:49Z → 2026-11-26T19:49Z: 62 of the 118 operator-answered
// manager-tier gates were in exactly that class.
//
// ⚠️ It is added only when LIVE and not already present from the ledger: a dead
// registration would route the unowned class to a black hole with extra steps.
func (p *wakePass) liveManagers() []string {
	managers := make([]string, 0, len(p.owners)+1)
	seen := make(map[string]struct{}, len(p.owners)+1)
	for sessionID, entry := range p.owners {
		if entry.Role != managerLedgerRole || !p.isLive(sessionID) {
			continue
		}
		managers = append(managers, sessionID)
		seen[sessionID] = struct{}{}
	}
	if fleet := p.fleetManager; fleet != "" {
		if _, ok := seen[fleet]; !ok {
			managers = append(managers, fleet)
		}
	}
	sort.Strings(managers)
	return managers
}

// addLiveGoalOwners extends managers with the live manager that serves each
// item producer's goal, when that manager carries no ledger row.
//
// ⚠️ The same gap as the Fleet Manager above, one rung down, and the dominant
// one. The ledger is a SPAWN record; a goal manager started in a plain tab or
// resumed writes none, while `ownerTierOf` still resolves it from the goal
// page's `claude_session_id` stamp — its own comment says that stamp is the only
// place an operator-started manager is identified. Enumerating from the ledger
// alone therefore excluded exactly those managers: measured 2026-12-04 on
// v0.121.0, 204 of 281 produced tier-manager cards targeted a goal whose live
// manager (`0817a46b`, heartbeat live, `GET /api/1.0/session-ledger` NOT_FOUND)
// was never iterated, and the wake job typed no line for any of them.
//
// ⚠️ Added only when LIVE: a dead goal owner must keep waiting for escalation,
// never be woken into a pane that no longer exists.
func (p *wakePass) addLiveGoalOwners(managers []string) []string {
	if p.job.goalScope == nil {
		return managers
	}
	seen := make(map[string]struct{}, len(managers))
	for _, manager := range managers {
		seen[manager] = struct{}{}
	}
	sessions := make(map[string]struct{}, len(p.items))
	for _, item := range p.items {
		sessionID := sessionIDFromItem(item)
		if sessionID == "" {
			continue
		}
		if _, dup := sessions[sessionID]; dup {
			continue
		}
		sessions[sessionID] = struct{}{}
		owner, ok := p.job.goalScope.GoalOwner(sessionID)
		if !ok || owner == "" {
			continue
		}
		if _, dup := seen[owner]; dup {
			continue
		}
		if !p.isLive(owner) {
			continue
		}
		seen[owner] = struct{}{}
		managers = append(managers, owner)
	}
	sort.Strings(managers)
	return managers
}

// resolveFleetManager returns the newest LIVE Fleet Manager registration, or ""
// when no registry is attached and none is live.
//
// ⚠️ It also returns "" when the pass's context is cancelled mid-scan. That is
// deliberate and never a silent partial state: a cancelled pass aborts
// `newPass`, so no manager is woken for any item and the next pass re-resolves
// the registry from scratch. Returning the half-scanned best would route on
// stale input while the rest of the pass is dying.
//
// ⚠️ Resolved once per pass and cached on `fleetManager`: `isFleetManager` is
// called from `keeps()` for every (manager, item) pair, so a registry read there
// would turn one file scan into thousands.
func (p *wakePass) resolveFleetManager() string {
	if p.job.fleet == nil {
		return ""
	}
	best, bestAt := "", ""
	for _, registration := range p.job.fleet.Registrations(p.ctx) {
		select {
		case <-p.ctx.Done():
			return ""
		default:
		}
		if !p.isLive(registration.SessionID) {
			continue
		}
		if best == "" || registration.ResolvedAt >= bestAt {
			best, bestAt = registration.SessionID, registration.ResolvedAt
		}
	}
	return best
}

// isLive answers whether a session is live, from the pass's cache.
func (p *wakePass) isLive(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	if live, ok := p.live[sessionID]; ok {
		return live
	}
	live := p.job.store.IsSessionLive(p.ctx, sessionID)
	p.live[sessionID] = live
	return live
}

// isHuman reports whether a session's ledger row declares `role: human` — the
// operator's own workspace, opened into the Direct window rather than as a
// worker.
//
// A human row is answered in its own tab, so no manager ever acts on it, and
// waking a manager for one costs a full turn spent re-establishing that the gate
// is the operator's own. Measured 2026-10-27 on Fleet Manager `ac24db61`: pane
// 2165 (`role: human`) fired the feed three times across three consecutive
// 30-minute windows and relayed nothing.
//
// ⚠️ The match is deliberately NOT scoped to this manager's own spawns: `role`
// is a global ledger fact, so a human row spawned by another manager is
// excluded too — a human row is never a manager's to route, whoever spawned it.
func (p *wakePass) isHuman(sessionID string) bool {
	entry, ok := p.owners[sessionID]
	if !ok {
		return false
	}
	return entry.Role == managerLedgerRoleHuman
}

// isFleetManager reports whether manager is the live Fleet Manager.
//
// ⚠️ Newest `resolved_at` wins among the LIVE registrations only. Routing the
// unowned class to a dead session is a black hole with extra steps, so a stale
// registration is skipped rather than used — the same rule the Python filter's
// `fleet_manager()` applies.
//
// ⚠️ It answers false when no registry is attached: a job built without the
// option keeps the unowned class for every manager, which is the pre-change
// behaviour.
func (p *wakePass) isFleetManager(manager string) bool {
	if p.job.fleet == nil || manager == "" {
		return false
	}
	return p.fleetManager == manager
}

// isLiveManager reports whether sessionID is a LIVE manager session.
//
// Two arms, the same two `gate-owner-filter.py`'s hop 3 reads: a ledger row
// that declares `role: manager`, and a session with NO ledger row at all —
// because a manager started in a plain tab writes no row. A ledger row that
// declares any other role (a worker, an `agent`) is NOT a manager.
//
// ⚠️ Liveness is read here, unlike the structural `OwnerTier` walk. That is
// deliberate and scoped to the SPAWNER choice alone: "is the spawner alive to
// answer its own worker's gate" is exactly the question this branch exists to
// answer, and a dead spawner must let the card climb.
func (p *wakePass) isLiveManager(sessionID string) bool {
	if sessionID == "" || !p.isLive(sessionID) {
		return false
	}
	entry, ok := p.owners[sessionID]
	if !ok {
		return true // no ledger row: a manager started in a plain tab
	}
	return entry.Role == managerLedgerRole
}

// clearParksNotLive drops the parks of managers that are no longer live, so a
// manager that comes back is attempted again.
func (p *wakePass) clearParksNotLive() {
	live := make(map[string]struct{}, len(p.managers))
	for _, manager := range p.managers {
		live[manager] = struct{}{}
	}
	for manager := range p.job.parks {
		if _, ok := live[manager]; ok {
			continue
		}
		delete(p.job.parks, manager)
		glog.V(2).Infof("job=manager-wake action=park_cleared manager=%s", manager)
	}
}

// wake runs both sources for one manager: the store arm spec 021 defined, then
// the transcript-and-registry arm when it is wired.
func (p *wakePass) wake(manager string) {
	if reason, parked := p.job.parks[manager]; parked {
		p.stats.parked++
		glog.V(3).Infof("job=manager-wake action=parked manager=%s reason=%q", manager, reason)
		return
	}
	// The two arms are timed apart because they have different fixes: the store
	// arm is keeps() plus the flush gate, the transcript arm is GateStates,
	// tracker.Observe and reposts. Counts alone cannot tell a pass that typed
	// nothing from one that typed the same amount slowly.
	storeStartedAt := p.job.currentDateTimeGetter.Now()
	p.wakeStore(manager)
	transcriptStartedAt := p.job.currentDateTimeGetter.Now()
	p.wakeTranscript(manager)
	transcriptEndedAt := p.job.currentDateTimeGetter.Now()
	p.stats.storeS += transcriptStartedAt.Sub(storeStartedAt).Duration().Seconds()
	p.stats.transcriptS += transcriptEndedAt.Sub(transcriptStartedAt).Duration().Seconds()
}

// wakeStore computes one manager's kept set from the store and delivers the
// entries that entered it as one batched line per producer session.
//
// ⚠️ An entering entry is BUFFERED, not typed: the batch closes on the first pass
// that finds the producer quiet, or once ManagerWakeBatchWindow has elapsed since
// its first item, so a burst from one producer session costs the manager one turn
// instead of one turn per card. A card is never dropped — a batched line names
// every id it carries.
func (p *wakePass) wakeStore(manager string) {
	previous := p.job.emitted[manager]
	next := make(map[ItemID]libtime.DateTime, len(previous))
	kept := make(map[ItemID]Item, len(p.items))
	for _, item := range p.items {
		if !p.keeps(manager, item) {
			// ⚠️ An entry that leaves the set is forgotten, so a re-entry is a
			// fresh entry and emits again.
			continue
		}
		kept[item.ItemID] = item
		p.stats.kept++
		if last, seen := previous[item.ItemID]; seen && !p.stale(last) {
			next[item.ItemID] = last
			continue
		}
		p.enqueue(manager, item)
	}
	p.prunePending(manager, kept)
	for id := range p.flushPending(manager, kept) {
		next[id] = p.now
		p.stats.flushed++
	}
	p.commit(manager, next)
}

// enqueue adds one item to its producer session's batch, starting the batch's
// window on the first item and recording the arrival that keeps it open.
func (p *wakePass) enqueue(manager string, item Item) {
	byProducer := p.job.pending[manager]
	if byProducer == nil {
		byProducer = map[string]*managerWakeBatch{}
		p.job.pending[manager] = byProducer
	}
	producer := wakeProducerKey(item)
	batch := byProducer[producer]
	if batch == nil {
		batch = &managerWakeBatch{firstSeen: p.now, lastSeen: p.now}
		byProducer[producer] = batch
	}
	for _, pending := range batch.items {
		if pending.ItemID == item.ItemID {
			return
		}
	}
	batch.items = append(batch.items, item)
	batch.lastSeen = p.now
	p.stats.enqueued++
	// Queue the wake at creation, not only at the first failed typed-line attempt:
	// the drain can then deliver the card at the manager's next POST even while the
	// typed arm is still deferring it. The drain skips a card that has a delivery
	// since its creation, so a card the typed arm types is never re-delivered.
	if p.job.store != nil {
		if err := p.job.store.PutPendingWake(p.ctx, manager, item.ItemID, batch.firstSeen); err != nil {
			glog.V(2).Infof(
				"job=manager-wake action=pending_wake_write_failed manager=%s item=%s err=%v",
				manager, item.ItemID, err,
			)
		}
	}
	// lag_s is the attribution wait: how long the card existed before it reached
	// this manager's batch. Nothing else records it, and it is the half of the
	// enqueue leg that is invisible from the emission log alone.
	if !item.CreatedAt.IsZero() {
		glog.V(2).Infof(
			"job=manager-wake action=wake_enqueue_lag manager=%s item=%s created_at=%s first_seen=%s lag_s=%.1f",
			manager,
			item.ItemID,
			item.CreatedAt.String(),
			batch.firstSeen.String(),
			p.now.Time().Sub(item.CreatedAt.Time()).Seconds(),
		)
	}
}

// managerOpenSessionSet is the set of sessions holding at least one open store
// item, resolved through sessionIDFromItem so every liveness model counts. An
// item that names no session is skipped rather than keyed on "".
func managerOpenSessionSet(items Items) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		if session := sessionIDFromItem(item); session != "" {
			set[session] = struct{}{}
		}
	}
	return set
}

// managerAnsweredSessionSet is the set of sessions whose open store items are
// ALL answered — the card was answered but no arm has delivered or closed it.
//
// ⚠️ It is the answered-ONLY set, not "holds an answered card". A session with
// one answered card and one unanswered one is NOT in it, because the unanswered
// card is a gate nobody has answered; row 1 must keep holding that session.
func managerAnsweredSessionSet(items Items) map[string]struct{} {
	open := make(map[string]struct{}, len(items))
	unanswered := make(map[string]struct{}, len(items))
	for _, item := range items {
		session := sessionIDFromItem(item)
		if session == "" {
			continue
		}
		open[session] = struct{}{}
		if item.AnsweredAt == nil {
			unanswered[session] = struct{}{}
		}
	}
	answered := make(map[string]struct{}, len(open))
	for session := range open {
		if _, held := unanswered[session]; held {
			continue
		}
		answered[session] = struct{}{}
	}
	return answered
}

// wakeProducerKey groups an item by the session that raised it. An item naming
// no session is grouped with the other session-less items.
func wakeProducerKey(item Item) string {
	if session := sessionIDFromItem(item); session != "" {
		return session
	}
	return string(item.ProducerID)
}

// prunePending drops the pending items that are no longer in the kept set —
// answered, expired, or lost to a peer manager — and the batches and managers
// they empty. A card still in the kept set is never dropped: only its delivery
// waits.
func (p *wakePass) prunePending(manager string, kept map[ItemID]Item) {
	byProducer := p.job.pending[manager]
	if len(byProducer) == 0 {
		return
	}
	for producer, batch := range byProducer {
		pending := batch.items[:0]
		for _, item := range batch.items {
			if _, ok := kept[item.ItemID]; ok {
				pending = append(pending, item)
			}
		}
		batch.items = pending
		if len(batch.items) == 0 {
			delete(byProducer, producer)
		}
	}
	if len(byProducer) == 0 {
		delete(p.job.pending, manager)
	}
}

// flushPending types every batch that has closed — one delivery per producer
// session — and returns the items it delivered.
func (p *wakePass) flushPending(
	manager string,
	kept map[ItemID]Item,
) map[ItemID]struct{} {
	delivered := map[ItemID]struct{}{}
	byProducer := p.job.pending[manager]
	if len(byProducer) == 0 {
		return delivered
	}
	producers := make([]string, 0, len(byProducer))
	for producer := range byProducer {
		producers = append(producers, producer)
	}
	sort.Strings(producers)
	for _, producer := range producers {
		if p.processBatch(manager, producer, byProducer, kept, delivered) {
			break
		}
	}
	if len(byProducer) == 0 {
		delete(p.job.pending, manager)
	}
	return delivered
}

// processBatch runs one producer's batch: it waits out the window, drops a card
// the drain already delivered, types what the budget grants and records the
// outcome. It reports a park, which stops the pass.
func (p *wakePass) processBatch(
	manager string,
	producer string,
	byProducer map[string]*managerWakeBatch,
	kept map[ItemID]Item,
	delivered map[ItemID]struct{},
) bool {
	batch := byProducer[producer]
	// A batch that was deferred waits out the window before another probe.
	if p.now.Sub(batch.deferredAt) < libtime.Duration(ManagerWakeBatchWindow) {
		return false
	}
	// A batch closes when the producer has gone quiet, or when it has stayed open
	// for the whole window.
	quiet := p.now.Sub(batch.lastSeen) > 0
	if !quiet && p.now.Sub(batch.firstSeen) < libtime.Duration(ManagerWakeBatchWindow) {
		return false
	}
	if p.dropDelivered(manager, batch, delivered) {
		delete(byProducer, producer)
		return false
	}
	batch.passes++
	typed, parked, reason := p.typeBatch(manager, batch, kept)
	if parked {
		p.job.parks[manager] = reason
		return true
	}
	if len(typed) == 0 {
		glog.V(2).Infof(
			"job=manager-wake action=wake_defer manager=%s producer=%s items=%v age_s=%.1f passes=%d",
			manager,
			producer,
			batchItemIDs(batch),
			p.now.Time().Sub(batch.firstSeen.Time()).Seconds(),
			batch.passes,
		)
		if p.deferBatch(manager, batch) {
			delete(byProducer, producer)
		}
		return false
	}
	if batch.queued {
		glog.V(2).Infof(
			"job=manager-wake action=wake_drained manager=%s items=%v",
			manager, batchItemIDs(batch),
		)
	}
	// ⚠️ Only the cards the carrier actually typed are cleared and advanced. A
	// card the budget refused, or whose reservation failed, was never in the line:
	// clearing its pending row would mark an unsent card delivered and silence it
	// for another re-emit interval.
	p.clearDeliveredWakes(manager, typed)
	for _, item := range typed {
		delivered[item.ItemID] = struct{}{}
	}
	removeTyped(batch, typed)
	if len(batch.items) == 0 {
		delete(byProducer, producer)
	}
	return false
}

// removeTyped drops the items the carrier typed from the batch, leaving the ones
// it did not — a cap refusal, a failed reservation — for the next window.
func removeTyped(batch *managerWakeBatch, typed []Item) {
	sent := make(map[ItemID]struct{}, len(typed))
	for _, item := range typed {
		sent[item.ItemID] = struct{}{}
	}
	kept := batch.items[:0]
	for _, item := range batch.items {
		if _, ok := sent[item.ItemID]; ok {
			continue
		}
		kept = append(kept, item)
	}
	batch.items = kept
}

// dropDelivered drops the batch's already-delivered items and counts them. It
// reports whether the batch is now empty.
func (p *wakePass) dropDelivered(
	manager string,
	batch *managerWakeBatch,
	delivered map[ItemID]struct{},
) bool {
	drained := p.dropDrainedItems(manager, batch)
	for id := range drained {
		delivered[id] = struct{}{}
	}
	return len(drained) > 0 && len(batch.items) == 0
}

// deferBatch handles one deferred delivery attempt: it records the wake durably
// and starts the window the next probe waits out. It reports whether the batch is
// now empty.
func (p *wakePass) deferBatch(manager string, batch *managerWakeBatch) bool {
	// Deferred: nothing was typed and nothing failed. Log the queued state so the
	// retention is observable (a later wake_drained names the same ids), then
	// record it so the next probe waits out the window instead of firing on the
	// next signal.
	if !batch.queued {
		batch.queued = true
		glog.V(2).Infof(
			"job=manager-wake action=wake_queued manager=%s items=%v",
			manager, batchItemIDs(batch),
		)
	}
	// Persist the deferral so the wake survives this process and can be drained
	// at the manager's own turn boundary.
	p.persistDeferredWakes(manager, batch)
	batch.deferredAt = p.now
	return false
}

// persistDeferredWakes writes a deferred batch's items to the store, so the
// wake survives this process and can be drained at the manager's own turn
// boundary instead of waiting for a pass that a continuously-busy manager never
// gives it.
//
// ⚠️ A failed write must not fail the pass — the in-memory batch still carries
// the wake, exactly as it did before this record existed. The failure is logged
// and the deferral proceeds.
func (p *wakePass) persistDeferredWakes(manager string, batch *managerWakeBatch) {
	for _, item := range batch.items {
		if err := p.job.store.PutPendingWake(
			p.ctx, manager, item.ItemID, batch.firstSeen,
		); err != nil {
			glog.V(2).Infof(
				"job=manager-wake action=pending_wake_write_failed manager=%s item=%s err=%v",
				manager, item.ItemID, err,
			)
		}
	}
}

// dropDrainedItems removes the batch's items the store drain has already
// delivered since the batch first entered, and returns them so the pass counts
// them as emissions.
//
// ⚠️ Fail-open on a read error: the item stays in the batch and is persisted
// again, which costs at most a duplicate drain — bounded by the cap — rather
// than a lost wake.
func (p *wakePass) dropDrainedItems(
	manager string,
	batch *managerWakeBatch,
) map[ItemID]struct{} {
	delivered := map[ItemID]struct{}{}
	kept := batch.items[:0]
	for _, item := range batch.items {
		drained, err := p.job.store.WakeDeliveredSince(
			p.ctx, item.ItemID, manager, batch.firstSeen,
		)
		if err != nil {
			glog.V(2).Infof(
				"job=manager-wake action=wake_delivery_read_failed manager=%s item=%s err=%v",
				manager, item.ItemID, err,
			)
			kept = append(kept, item)
			continue
		}
		if drained {
			delivered[item.ItemID] = struct{}{}
			continue
		}
		kept = append(kept, item)
	}
	batch.items = kept
	return delivered
}

// clearDeliveredWakes removes the persisted records for a batch this pass has
// just delivered, so the turn-boundary drain cannot re-deliver them.
//
// ⚠️ A failed clear is logged, not fatal: the drain re-reads the live item, so
// the worst case is one redundant delivery attempt, never a lost wake.
func (p *wakePass) clearDeliveredWakes(manager string, items []Item) {
	itemIDs := make([]ItemID, 0, len(items))
	for _, item := range items {
		itemIDs = append(itemIDs, item.ItemID)
	}
	if err := p.job.store.ClearPendingWakes(p.ctx, manager, itemIDs); err != nil {
		glog.V(2).Infof(
			"job=manager-wake action=pending_wake_clear_failed manager=%s err=%v",
			manager, err,
		)
	}
}

// commit stores a manager's kept set, dropping the manager's entry when it kept
// nothing.
func (p *wakePass) commit(manager string, next map[ItemID]libtime.DateTime) {
	if len(next) == 0 {
		delete(p.job.emitted, manager)
		return
	}
	p.job.emitted[manager] = next
}

// trackedFor returns the manager's own session plus every ledger row it spawned,
// sorted so one pass is reproducible.
//
// ⚠️ **A child that is ITSELF a manager is not tracked by its spawner.** The
// child already tracks its own session — it is the first entry of its own
// trackedFor — so tracking it here as well makes TWO managers observe the same
// `park:<sid>` and both hand it to `retractPark`: one closes the card, the
// other fails `transition closed -> closed`. Measured 2026-12-08 in the
// controller log: 18 `park_retract_error` lines across six keys, and five of
// them (`4be01958`, `ccde8bc5`, `93e8988a`, `40837d6c`, `097534a3`) are exactly
// this pair — a manager row spawned by another manager, retracted by both.
// `ccde8bc5` is recorded from the child's side; its spawner `cb9bd67c` logged
// five `park_retracted` on the same key.
//
// ⚠️ The session's own manager tier wins over its spawn edge, which is the same
// precedence `keeps()` already applies when it routes a manager's own card to
// that manager (`sessionID == manager`) rather than to its spawner. A
// non-manager child stays here: it tracks nothing of its own, so its spawner is
// the only manager that can withdraw its park.
func (p *wakePass) trackedFor(manager string) []string {
	if cached, ok := p.trackedCache[manager]; ok {
		return cached
	}
	if p.spawnerChildren == nil {
		p.spawnerChildren = childrenByOwners(p.owners)
	}
	sessions := make([]string, 0, 1+len(p.spawnerChildren[manager]))
	sessions = append(sessions, manager)
	for _, sessionID := range p.spawnerChildren[manager] {
		if sessionID == manager {
			continue
		}
		sessions = append(sessions, sessionID)
	}
	sort.Strings(sessions)
	if p.trackedCache == nil {
		p.trackedCache = map[string][]string{}
	}
	p.trackedCache[manager] = sessions
	return sessions
}

// typeGateRecords types one line per transition and records one emission per
// typed line.
//
// ⚠️ A lost-sight HELD record (its detail is managerUntrackedDetail) is
// bookkeeping and is never announced. ⚠️ The emission's ManagerSession is the
// gate's OWN session id — the worker's — never the manager's: that is the field
// the operator probe joins on.
func (p *wakePass) typeGateRecords(
	manager string,
	states ManagerGateStates,
	records []ManagerGateRecord,
) {
	bySession := make(map[string]ManagerGateState, len(states))
	for _, state := range states {
		bySession[state.SessionID] = state
	}
	openItemBySession := managerOpenItemBySession(p.items)
	for _, record := range records {
		if record.Kind == ManagerGateRecordHeld && record.Detail == managerUntrackedDetail {
			continue
		}
		item := openItemBySession[record.Session]
		line, ok := managerGateRecordLine(manager, record, item)
		if !ok {
			continue
		}
		state := bySession[record.Session]
		verdict, reason := p.job.carrier.TypeIntoPane(
			p.ctx,
			&PaneDelivery{SessionID: manager},
			line,
			true,
		)
		if verdict == DeliveryNoPane || verdict == DeliveryRefuse {
			p.job.parks[manager] = string(verdict) + ": " + reason
			glog.V(2).Infof(
				"job=manager-wake action=transcript_park manager=%s reason=%q",
				manager,
				reason,
			)
			return
		}
		if verdict != DeliveryOK {
			continue
		}
		p.recordGateEmission(state, item)
	}
}

// recordGateEmission appends one emission naming the item the gate line named,
// when it named one.
func (p *wakePass) recordGateEmission(state ManagerGateState, item managerOpenItem) {
	if p.job.sink == nil {
		return
	}
	emission := ManagerWakeEmission{
		ItemID:         item.ID,
		ManagerSession: state.SessionID,
		EmittedAt:      p.now,
	}
	if err := p.job.sink.Append(p.ctx, emission); err != nil {
		glog.Warningf(
			"job=manager-wake action=emission_error session=%s error=%v",
			state.SessionID,
			err,
		)
	}
}

// postRepost posts one re-presented card, logging rather than failing: a failed
// push costs this card and never the pass.
func (p *wakePass) postRepost(manager string, request ManagerRepostRequest) {
	push := managerRepostPushRequest(request, p.now)
	if err := push.Validate(p.ctx); err != nil {
		glog.Warningf(
			"job=manager-wake action=repost_invalid manager=%s error=%v", manager, err,
		)
		return
	}
	if _, err := p.job.store.Push(p.ctx, push); err != nil {
		glog.Warningf(
			"job=manager-wake action=repost_error manager=%s error=%v", manager, err,
		)
	}
}

// retractPark closes one open park card whose session has stopped being parked.
// A producer retract carries no answering arm — the manager is withdrawing its
// own card, not recording an operator decision.
//
// ⚠️ The close is IDEMPOTENT, because the card this pass selected may already be
// closed. The pass reads the open set once (newPass) and closes from that
// snapshot, so another closer — the board arm, the answered sweep, an expiry —
// can retire the card in the gap. Measured 2026-12-07 on `park:d8c941d1`: the
// board arm closed the card at 19:22:08 and this retract ran at 19:22:45, 38 s
// into the pass, so the old Close logged `transition closed -> closed` for a
// withdrawal whose intent was already satisfied. `park_retract_already_closed`
// is that outcome, at the same verbosity as a successful retract; it is not an
// error and must not be counted as one.
//
// It reports whether this call performed the close, so a spec can drive the
// stale-snapshot shape directly instead of reading a log line.
func (p *wakePass) retractPark(manager string, retract ManagerRetractRequest) bool {
	closed, err := p.closeParkCard(retract.ItemID)
	if err != nil {
		glog.Warningf(
			"job=manager-wake action=park_retract_error manager=%s key=%s error=%v",
			manager, retract.DedupKey, err,
		)
		return false
	}
	if !closed {
		glog.V(2).Infof(
			"job=manager-wake action=park_retract_already_closed manager=%s key=%s",
			manager, retract.DedupKey,
		)
		return false
	}
	glog.V(2).Infof(
		"job=manager-wake action=park_retracted manager=%s key=%s", manager, retract.DedupKey,
	)
	return true
}

// stale reports whether an entry's last emission is old enough to re-type. The
// clock is read once per pass, so two passes inside one reading cannot both see
// a stale entry.
//
// ⚠️ Strictly greater, not `>=`: the spec's rule is "more than
// ManagerWakeReemitAfter ago", so an entry exactly at the window has not yet
// aged out. The two spellings differ on that single instant, which is the only
// place a test can pin the choice.
func (p *wakePass) stale(last libtime.DateTime) bool {
	return p.now.Sub(last) > libtime.Duration(p.job.reemitAfter)
}

// keeps is the ownership rule, and it reads in exactly two parts:
//
//	structural owner == this manager  AND  the exclusions pass
//
// The structural half is OwnerTier: session → spawner → the task's goal → the
// goal's declaring topic → fleet → operator, resolved from the ledger and the
// vault alone. The exclusions are the three cases no ownership answer can
// override:
//
//   - self-produced — DROPPED: the answer routes back to the producer and
//     `closed` is terminal, so typing it back replays a gate the manager can
//     neither answer nor dismiss until it expires (measured 2026-11-24:
//     `374a0226…` typed six times to its own producer `0551a75f`);
//   - `role: human` — DROPPED: the operator's own workspace is never a
//     manager's to route, whoever spawned it (measured 2026-10-27: pane 2165
//     fired the feed three times across three windows and relayed nothing);
//   - no session at all — DROPPED: an untargeted card is the operator's, and
//     the operator is the one tier that never hides it.
//
// ⚠️ Liveness is NOT part of this rule any more. "Can M act on I now" is not
// "who owns I": a card whose goal manager is down keeps targeting that manager
// and climbs at its deadline. Routing on absence here would move it a tier up
// permanently, since a target never silently re-resolves. The one liveness
// input left is the fleet registration list `isFleetManager` reads, which is
// how a manager is recognised as the fleet tier at all.
func (p *wakePass) keeps(manager string, item Item) bool {
	// ⚠️ The test is on ProducerID — the field that names WHO ASKED — not on
	// sessionIDFromItem, which prefers `liveness_ref` and would also drop a card
	// this manager merely OWNS (`owner:` / `heartbeat:`). A manager still sees
	// its own gate when another producer raised it.
	if strings.TrimPrefix(string(item.ProducerID), sessionProducerPrefix) == manager {
		return false
	}
	// ⚠️ A HELD card — open with `answered_at` set — never emits. The store has
	// recorded the answer and only its delivery is outstanding, so a wake would
	// ask the manager to handle a gate it has already handled. A CLOSED card is
	// excluded by the population itself: `store.Read` returns only open items, and
	// the drain checks the state before it returns one.
	if heldCard(item) {
		return false
	}
	// ⚠️ An empty session is NOT dropped here: a producer with no session (a cron
	// job, a dark-factory run, a k8s agent) is unowned work, and the structural
	// walk below resolves it to the fleet.
	sessionID := sessionIDFromItem(item)
	// The manager's own gate, raised by someone else, is the one it exists to
	// see. It is decided here rather than by the structural walk: a manager that
	// is stamped on no page resolves no subject, and its own card must still
	// reach it.
	if sessionID == manager {
		return true
	}
	if p.isHuman(sessionID) {
		return false
	}
	// ⚠️ **THE STORED TARGET IS THE ROUTING DECISION, and reading it here is what
	// makes escalation mean anything.** Re-resolving the producer's owner answers
	// "who structurally owns this work", which is the SAME answer at every tier
	// the card has ever been at — so a card the escalation job had already moved
	// from its goal manager up to the topic manager was still kept and dropped
	// for exactly the managers it was at before, and the climb reached nobody.
	// `target` never descends, so reading it can only widen a card's audience as
	// it ages, which is the direction this model promises.
	//
	// ⚠️ An EMPTY target falls back to the structural walk: items minted before
	// the target model carry none, and treating "absent" as "the operator's"
	// would silently drop every pre-migration card from every manager's feed.
	target := item.Target
	if target == "" {
		owner, ok := p.OwnerTier(sessionID)
		if !ok {
			return false
		}
		target = owner
	}
	// ⚠️ An operator-only card never routes to a manager, whatever spawned the
	// worker. The store sets this target from the operator-tier classification,
	// and it is terminal here — this is the inverted control Lane 3 must not
	// widen.
	if target.IsOperator() {
		return false
	}
	// ⚠️ **SPAWNER FIRST, AT THE GOAL TIER.** The manager that spawned the
	// producer answers its gate: the gate-answerer's own ownership predicate
	// (`own-park-check.py`) accepts the spawn edge UNCONDITIONALLY, so routing
	// here is the one path that cannot land on a manager which must then refuse
	// "not this session's worker". Routing by the structural GOAL subject instead
	// lands the gate on a goal manager that is often stamped on no page and
	// cannot admit it — the 30-of-32 ownership refusals measured 2026-12-04.
	//
	// ⚠️ It fires ONLY at the goal tier. Once the escalation job has climbed the
	// stored target to `topic:`/`fleet`/`operator`, the card routes by that
	// target, not by the spawner — `TestStoredTargetRoutesTheCard` is the hard
	// invariant here, and a spawner that outranks a climbed target would make
	// the climb reach nobody. The spawner branch is what makes a FRESH card (its
	// target still `goal:`) reach the manager that can actually answer it before
	// it climbs.
	if strings.HasPrefix(string(target), GoalTargetPrefix) {
		if spawner := p.owners[sessionID].SpawnerSessionID; spawner != "" &&
			spawner != sessionID && p.isLiveManager(spawner) &&
			sameVaultDir(p.owners[sessionID].Cwd, p.owners[spawner].Cwd) {
			return manager == spawner
		}
	}
	return p.keepsAtTier(manager, sessionID, target)
}

// keepsAtTier applies the non-goal-tier keep-set: a live manager's own gate is
// dropped for every manager except its own live spawner in the same vault,
// whatever tier the target names; every other session routes by the stored
// target.
//
// ⚠️ Why here and not only in the goal-tier spawner branch above: once the
// escalation job climbs the stored target to `topic:`/`fleet`, that branch no
// longer runs and `ownsTier` would hand the card to the tier manager — a
// manager woken for another manager's own gate. Measured 2026-12-29 on the live
// wake log: session b5c2c9fe (a goal manager, spawner 5603b79f) was emitted to
// the Fleet Manager on a `fleet` target. The gate-owner-filter's hop 3b
// (`peer-manager-own`) and its spawner path (`peer-manager`) both dropped this
// class; the one manager that keeps it is the session's own spawner (the
// filter's `own-worker` arm, above every hop). A live manager with no spawner
// is nobody else's to wake; a dead or cross-vault spawner keeps the tier
// routing.
func (p *wakePass) keepsAtTier(manager string, sessionID string, target Target) bool {
	if p.isLiveManager(sessionID) {
		spawner := p.owners[sessionID].SpawnerSessionID
		if spawner == "" || spawner == sessionID {
			return false
		}
		if p.isLiveManager(spawner) &&
			sameVaultDir(p.owners[sessionID].Cwd, p.owners[spawner].Cwd) {
			return manager == spawner
		}
	}
	return p.ownsTier(manager, target)
}

// ownsTier reports whether this manager IS the tier a target names.
//
// ⚠️ The fleet tier is the one rung with no subject to compare: exactly one
// manager holds it, and `isFleetManager` reads the live registry to say which.
// Every other rung compares against the manager's OWN structural target, so a
// goal manager is its goal's owner and a topic manager its topic's — one
// resolution, no live-manager iteration.
func (p *wakePass) ownsTier(manager string, target Target) bool {
	if target == FleetTarget {
		return p.isFleetManager(manager)
	}
	if target.IsOperator() {
		return false
	}
	mine, ok := p.OwnerTier(manager)
	return ok && mine == target
}

// OwnerTier resolves one session to its structural owner from this pass's
// ledger snapshot and the job's goal scope.
func (p *wakePass) OwnerTier(sessionID string) (Target, bool) {
	if resolved, ok := p.tierCache[sessionID]; ok {
		return resolved.target, resolved.ok
	}
	target, ok, _ := ownerTierOf(sessionID, "", p.owners, p.job.goalScope)
	if p.tierCache == nil {
		p.tierCache = make(map[string]tierResolution, len(p.owners)+1)
	}
	p.tierCache[sessionID] = tierResolution{target: target, ok: ok}
	return target, ok
}

// sameVaultDir reports whether two cwds resolve to the same Obsidian vault.
//
// ⚠️ It answers true when either side cannot be resolved to a vault name: an
// unknown vault is not evidence of a cross-vault spawn, and keeping is the
// fail-open direction every other unresolvable case in keeps() takes.
func sameVaultDir(a, b string) bool {
	va, vb := vaultNameOf(a), vaultNameOf(b)
	if va == "" || vb == "" {
		return true
	}
	return va == vb
}

// vaultNameOf returns the vault directory name a cwd sits in, or "".
//
// The vaults live in ~/vaults since the 2026-12-22 move; /documents/obsidian/
// stays because ledger rows for sessions started before the move keep their
// old cwd.
func vaultNameOf(cwd string) string {
	lower := strings.ToLower(cwd)
	for _, marker := range []string{"/documents/obsidian/", "/vaults/"} {
		i := strings.Index(lower, marker)
		if i < 0 {
			continue
		}
		rest := cwd[i+len(marker):]
		if j := strings.Index(rest, "/"); j >= 0 {
			rest = rest[:j]
		}
		return rest
	}
	return ""
}

// typeBatch types one producer session's batch as one line and records one
// emission naming every item it carried.
//
// It returns the items the carrier actually typed — the granted ones — so the
// caller advances and clears only what was sent.
func (p *wakePass) typeBatch(
	manager string,
	batch *managerWakeBatch,
	kept map[ItemID]Item,
) ([]Item, bool, string) {
	items := batchItems(batch, kept)
	if len(items) == 0 {
		return nil, false, ""
	}
	// ⚠️ Reserve each card's allowance BEFORE the send. A card the budget refuses
	// is not typed and stays in the batch, so the cap bounds emissions without
	// dropping the card from the kept set. A reservation that cannot be persisted
	// sends nothing: an unaccounted wake could exceed the bound.
	granted := make([]Item, 0, len(items))
	for _, item := range items {
		ok, err := p.job.store.ReserveWake(
			p.ctx, item.ItemID, manager, WakeCarrierTypedLine,
			wakeStateAtEmission(item), p.now,
		)
		if err != nil {
			glog.Warningf(
				"job=manager-wake action=wake_reserve_failed manager=%s item=%s err=%v",
				manager, item.ItemID, err,
			)
			continue
		}
		if ok {
			granted = append(granted, item)
		}
	}
	if len(granted) == 0 {
		glog.V(2).Infof(
			"job=manager-wake action=wake_budget_spent manager=%s items=%v",
			manager, batchItemIDs(batch),
		)
		return nil, false, ""
	}
	line := managerWakeBatchLine(granted, p.provenanceFor(granted))
	// ⚠️ The delivery is built from the record as it stood BEFORE this attempt,
	// then the attempt is recorded, then the text goes in. Building it after the
	// write would make every attempt read its own line back as a pending marker.
	delivery := p.newBatchDelivery(manager, granted)
	p.recordWakeAttempt(manager, granted, line)
	verdict, reason := p.job.carrier.TypeIntoPane(p.ctx, delivery, line, true)
	switch verdict {
	case DeliveryOK:
		p.recordWakeOutcome(manager, granted, WakeDelivered, line)
		p.recordBatch(manager, granted)
		glog.V(2).Infof(
			"job=manager-wake action=wake items=%d manager=%s", len(granted), manager,
		)
		return granted, false, ""
	case DeliveryNoPane:
		p.recordWakeOutcome(manager, granted, WakeReleased, "")
		glog.V(2).Infof("job=manager-wake action=no-pane manager=%s reason=%q", manager, reason)
		return nil, true, "no-pane: " + reason
	case DeliveryRefuse:
		p.recordWakeOutcome(manager, granted, WakeReleased, "")
		glog.V(2).Infof("job=manager-wake action=refuse manager=%s reason=%q", manager, reason)
		return nil, true, "refuse: " + reason
	case DeliveryResolved:
		p.recordWakeOutcome(manager, granted, WakeReleased, "")
		glog.V(2).Infof(
			"job=manager-wake action=deferred items=%d manager=%s verdict=%s reason=%q",
			len(granted), manager, verdict, reason,
		)
		return nil, false, ""
	default:
		// ⚠️ `retry` is the carrier's AMBIGUOUS answer: it covers both "nothing
		// was typed" and "typed, but the submit could not be proven". The
		// reservation is not refunded — an uncertain send keeps its allowance —
		// so a typed-but-unsubmitted line is never counted as if it had never
		// happened. The batch keeps its place and the pending record still lets
		// the turn-boundary drain deliver it. The line is recorded on the outcome
		// so the next attempt can prove whether it already landed.
		p.recordWakeOutcome(manager, granted, WakeUncertain, line)
		glog.V(2).Infof(
			"job=manager-wake action=deferred items=%d manager=%s verdict=%s reason=%q",
			len(granted),
			manager,
			verdict,
			reason,
		)
		return nil, false, ""
	}
}

// newBatchDelivery builds the delivery for one batch and rebuilds its pending
// marker from the wake record.
//
// ⚠️ The marker is the replay guard. Every attempt builds a FRESH delivery, so
// without it a wake the carrier typed but could not prove — or one a crash left
// with no outcome — is typed again on the next pass with another allowance. A
// BARE send is the dangerous case: with no marker the carrier skips its
// transcript check entirely, so the marker is the only thing that can prove the
// line already landed.
func (p *wakePass) newBatchDelivery(
	manager string,
	items []Item,
) *PaneDelivery {
	delivery := &PaneDelivery{SessionID: manager}
	if len(items) == 1 {
		delivery.StoreItemID = string(items[0].ItemID)
	}
	if pending := p.replayLine(manager, items); pending != "" {
		delivery.PendingLine = pending
		// A durable record, not an in-process marker: the copy may sit further
		// back than the narrow tail after a restart.
		delivery.PriorAttempt = true
	}
	return delivery
}

// replayLine returns the line an unsettled attempt already put into the pane for
// any card in this batch, or "".
//
// The carrier compares it with the line about to be typed and clears the marker
// on a mismatch, so a batch that grew since the attempt types its new line while
// a batch that did not is proven against the transcript instead.
func (p *wakePass) replayLine(manager string, items []Item) string {
	for _, item := range items {
		line, ok, err := p.job.store.WakeReplayLine(p.ctx, item.ItemID, manager)
		if err != nil {
			glog.Warningf(
				"job=manager-wake action=wake_replay_read_failed manager=%s item=%s err=%v",
				manager, item.ItemID, err,
			)
			continue
		}
		if ok && line != "" {
			return line
		}
	}
	return ""
}

// recordWakeAttempt writes the line about to be typed, once per card it carries.
//
// ⚠️ An `attempted` event is NOT an allowance: the reservation already counted.
// A failed append is logged and never stops the wake — the reservation still
// bounds it, and the loss costs one replay guard, not a lost wake.
func (p *wakePass) recordWakeAttempt(manager string, items []Item, line string) {
	for _, item := range items {
		event := WakeEvent{
			ItemID:          item.ItemID,
			ManagerSession:  manager,
			Carrier:         WakeCarrierTypedLine,
			Kind:            WakeAttempted,
			StateAtEmission: wakeStateAtEmission(item),
			Line:            line,
			At:              p.now,
		}
		if err := p.job.store.AppendWakeEvent(p.ctx, event); err != nil {
			glog.Warningf(
				"job=manager-wake action=wake_event_error manager=%s item=%s kind=%s err=%v",
				manager, item.ItemID, WakeAttempted, err,
			)
		}
	}
}

// recordWakeOutcome appends one outcome event per item. A failed append is
// logged and never stops the wake: the reservation stays spent, which is the
// fail-safe direction for the cap.
func (p *wakePass) recordWakeOutcome(
	manager string,
	items []Item,
	kind WakeEventKind,
	line string,
) {
	for _, item := range items {
		event := WakeEvent{
			ItemID:          item.ItemID,
			ManagerSession:  manager,
			Carrier:         WakeCarrierTypedLine,
			Kind:            kind,
			StateAtEmission: wakeStateAtEmission(item),
			Line:            line,
			At:              p.now,
		}
		if err := p.job.store.AppendWakeEvent(p.ctx, event); err != nil {
			glog.Warningf(
				"job=manager-wake action=wake_event_error manager=%s item=%s kind=%s err=%v",
				manager, item.ItemID, kind, err,
			)
		}
	}
}

// batchItems returns the batch's items in a deterministic order, refreshed from
// the kept set so a label that changed while the batch waited renders current.
func batchItems(batch *managerWakeBatch, kept map[ItemID]Item) []Item {
	items := make([]Item, 0, len(batch.items))
	for _, pending := range batch.items {
		if item, ok := kept[pending.ItemID]; ok {
			items = append(items, item)
			continue
		}
		items = append(items, pending)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ItemID < items[j].ItemID })
	return items
}

// batchItemIDs returns the batch's item ids in order, for the wake_queued and
// wake_drained log lines that make a busy-composer deferral observable.
func batchItemIDs(batch *managerWakeBatch) []ItemID {
	ids := make([]ItemID, 0, len(batch.items))
	for _, item := range batch.items {
		ids = append(ids, item.ItemID)
	}
	return ids
}

// recordBatch appends one emission naming every item the batch carried,
// logging rather than failing: the line has already reached the manager.
func (p *wakePass) recordBatch(manager string, items []Item) {
	if p.job.sink == nil {
		return
	}
	emission := newBatchEmission(manager, WakeCarrierTypedLine, p.now, items)
	if err := p.job.sink.Append(p.ctx, emission); err != nil {
		glog.Warningf(
			"job=manager-wake action=emission_error items=%d manager=%s error=%v",
			len(emission.ItemIDs),
			manager,
			err,
		)
	}
}

// managerWakeBatchLine renders one producer session's batch as one plain line,
// naming every item it carries.
func managerWakeBatchLine(items []Item, provenance Provenances) string {
	segments := make([]string, 0, len(items))
	for _, item := range items {
		segments = append(segments, managerWakeSegment(item, provenance[item.ItemID]))
	}
	return managerWakeLinePrefix + " " + strings.Join(segments, "; ")
}

// managerWakeSegment renders one item's part of a wake line.
//
// ⚠️ The target and the interrupt class are on EVERY segment, not on the line's
// header. A batch can carry a card at another tier — a goal manager's own card
// that escalated, or an operator-tier card whose liveness subject is the
// manager itself — so one header for the whole batch would state a tier the
// batch does not have. A manager must be able to tell, card by card, whether
// the card is its own to answer.
func managerWakeSegment(item Item, provenance Provenance) string {
	segment := string(item.ItemID)
	if provenance.SessionName != "" {
		segment += " (" + provenance.SessionName + ")"
	}
	segment += " target=" + strconv.Quote(wakeTargetLabel(item.Target)) +
		" class=" + strconv.Quote(wakeClassLabel(item.InterruptClass))
	if label := managerWakeLabel(item.Payload); label != "" {
		segment += ": " + label
	}
	return segment
}

// wakeTargetLabel renders an item's target for a wake line.
//
// ⚠️ The caller QUOTES this value, and that is load-bearing: a goal/topic
// target carries a vault title (`goal:Trading: Deploy to Prod`), so an
// unquoted `target=<value>` would put a `: ` inside the field and the reader
// could not tell where the target ends and the payload begins.
//
// ⚠️ An empty target reads as the operator: the schema's fail-open default, and
// the same reading IsOperator() gives it. Rendering it blank would leave a
// pre-migration card looking like a tier the reader could not name, which is
// exactly the ambiguity the line exists to remove.
func wakeTargetLabel(target Target) string {
	if target == "" {
		return OperatorTarget.String()
	}
	return target.String()
}

// wakeClassLabel renders an item's interrupt class for a wake line.
//
// An empty class is a pre-field card, and `unknown` is stated rather than
// omitted: a missing token reads as "not applicable", which would let a card
// with no declared rung look like one that has none.
func wakeClassLabel(class InterruptClass) string {
	if class == "" {
		return "unknown"
	}
	return class.String()
}

// managerWakeLabel flattens an item's payload to one bounded line.
func managerWakeLabel(payload Payload) string {
	flat := strings.Join(strings.Fields(string(payload)), " ")
	runes := []rune(flat)
	if len(runes) > managerWakeLabelMax {
		return string(runes[:managerWakeLabelMax]) + "…"
	}
	return flat
}

// NewManagerWakeEmissionLog creates the append-only emission log at the fixed
// ManagerWakeEmissionLogPath.
func NewManagerWakeEmissionLog() ManagerWakeEmissionSink {
	return &managerWakeEmissionLog{path: ManagerWakeEmissionLogPath}
}

// NewManagerWakeEmissionLogAt creates the log at an explicit path. It is a seam
// for specs; production always uses the constant.
func NewManagerWakeEmissionLogAt(path string) ManagerWakeEmissionSink {
	return &managerWakeEmissionLog{path: path}
}

// managerWakeEmissionLog appends one JSON line per emission.
type managerWakeEmissionLog struct {
	path string
}

// Append writes one record, creating the directory on first use.
func (l *managerWakeEmissionLog) Append(
	ctx context.Context,
	emission ManagerWakeEmission,
) error {
	path, err := l.resolvedPath(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "resolve emission log path failed")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return errors.Wrap(ctx, err, "create emission log dir failed")
	}
	// ⚠️ 0600: the log names item ids and session ids, and nothing but this
	// process reads it.
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.Wrap(ctx, err, "open emission log failed")
	}
	defer file.Close()
	body, err := json.Marshal(emission)
	if err != nil {
		return errors.Wrap(ctx, err, "encode emission failed")
	}
	if _, err := file.Write(append(body, '\n')); err != nil {
		return errors.Wrap(ctx, err, "append emission failed")
	}
	return nil
}

// resolvedPath expands a leading `~/` against the home directory.
func (l *managerWakeEmissionLog) resolvedPath(ctx context.Context) (string, error) {
	if !strings.HasPrefix(l.path, "~/") {
		return l.path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve home dir failed")
	}
	return filepath.Join(home, strings.TrimPrefix(l.path, "~/")), nil
}

// Compile-time guard: the job must satisfy its own interface.
var _ ManagerWakeJob = (*managerWakeJob)(nil)
