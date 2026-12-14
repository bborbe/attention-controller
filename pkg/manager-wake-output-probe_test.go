// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// The manager wake transcript arm's output-equivalence probe.
//
// ⚠️ Why this exists: the parent row's DoD3 graded output preservation on the
// raw `kept` and `flushed` means, and those track the board's open-item
// population (items p50 ~126 -> ~15-18), so the same criterion flipped sign
// between two consecutive post-fix windows (+12.4 % then -10.9 %). The probe
// replaces that with a statistic whose denominator is the work the arm
// actually does — states per manager-pass — and whose verdict is exact
// equivalence of the projected state set against the per-manager reference.
//
// ⚠️ The archived stderr.log windows record only the transcript arm's TIMING
// fields (transcript_s, gatereads_s, storeviews_s, observe_s, typing_s), never
// its state counts, so the probe replays each archived window's logged shape
// (`managers` p50, `items` p50) through the real wake job. The raw kept means
// below are the archived windows' own readings, quoted from
// [[The Manager Wake Latency Tail Is Bounded]].

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// wakeOutputProbeWorkersPerManager is how many worker sessions each probe
// manager spawns. It fixes the arm's tracked-set size (the manager plus its
// workers) and therefore the expected gate states per manager-pass.
const wakeOutputProbeWorkersPerManager = 2

// wakeOutputProbeWindow is one archived stderr.log window's shape: the p50 of
// its `managers` and `items` pass_elapsed fields, plus the raw `kept` mean
// recorded for that window.
type wakeOutputProbeWindow struct {
	name     string
	managers int
	items    int
	keptMean float64
}

// archivedWakeOutputWindows are the four windows the parent row graded DoD3
// on, read from ~/Library/Logs/attention-controller/stderr.log* pass_elapsed
// lines. Pre-fix A/B differ 8.4x in `items` p50 (15 vs 126); post-fix A/B are
// the two windows whose kept means straddled the old ±10 % band.
var archivedWakeOutputWindows = []wakeOutputProbeWindow{
	{
		name:     "pre-fix A  2026-12-13 10:30-10:41Z (142 passes)",
		managers: 18,
		items:    15,
		keptMean: 8.542,
	},
	{
		name:     "pre-fix B  2026-12-12 21:26-2026-12-13 10:41Z (19 799 passes)",
		managers: 18,
		items:    126,
		keptMean: 8.685,
	},
	{
		name:     "post-fix A 2026-12-13 22:42-2026-12-14 00:42Z (2 596 passes)",
		managers: 19,
		items:    18,
		keptMean: 9.601,
	},
	{
		name:     "post-fix B 2026-12-14 12:23-14:02Z (1 414 passes)",
		managers: 15,
		items:    17,
		keptMean: 7.612,
	},
}

// probeTranscriptSource is a deterministic transcript-and-registry source: a
// tracked session reads gated when it holds an open store item, cleared
// otherwise. It is stateless across calls, so the per-manager reference call
// returns the same reading as the pass's shared call.
type probeTranscriptSource struct{}

func (s *probeTranscriptSource) GateStates(
	_ context.Context,
	sessionIDs []string,
	openItems map[string]struct{},
	_ map[string]struct{},
) (pkg.ManagerGateStates, error) {
	states := make(pkg.ManagerGateStates, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		state := pkg.ManagerGateState{
			SessionID: id,
			Label:     id,
			Decision:  pkg.ManagerGateCleared,
			Reason:    "headless:no-ask",
		}
		if _, open := openItems[id]; open {
			state.Decision = pkg.ManagerGateGated
			state.Reason = "store:open-item"
		}
		states = append(states, state)
	}
	return states, nil
}

// probeRecordingTracker wraps the real tracker and records the states the arm
// handed to `Observe` for each manager — the transcript arm's projected
// output, observed at the tracker seam.
type probeRecordingTracker struct {
	inner    pkg.ManagerGateTracker
	mutex    sync.Mutex
	observed map[string]pkg.ManagerGateStates
}

func (t *probeRecordingTracker) Observe(
	ctx context.Context,
	in pkg.ManagerGateObserveInput,
) (pkg.ManagerGateOutcome, error) {
	t.mutex.Lock()
	if t.observed == nil {
		t.observed = map[string]pkg.ManagerGateStates{}
	}
	t.observed[in.Manager] = append(pkg.ManagerGateStates(nil), in.States...)
	t.mutex.Unlock()
	return t.inner.Observe(ctx, in)
}

// wakeOutputProbeReading is one window's probe reading. The statistic is
// statesPerManagerPass: the states the arm projected per manager-pass, the
// denominator being the arm's work (one Observe call per manager per pass).
type wakeOutputProbeReading struct {
	window         wakeOutputProbeWindow
	managers       int
	passes         int
	statesObserved int
	statesExpected int
	matched        int
	mismatched     int
}

func (r wakeOutputProbeReading) statesPerManagerPass() float64 {
	if r.managers == 0 || r.passes == 0 {
		return 0
	}
	return float64(r.statesObserved) / float64(r.managers*r.passes)
}

// equivalence is matched states over the larger of the observed and expected
// state counts, so an unfiltered projection that carries every expected state
// PLUS foreign ones reads below 1, and a dropped manager reads below 1 too.
func (r wakeOutputProbeReading) equivalence() float64 {
	denominator := r.statesExpected
	if r.statesObserved > denominator {
		denominator = r.statesObserved
	}
	if denominator == 0 {
		return 1
	}
	return float64(r.matched) / float64(denominator)
}

func (r wakeOutputProbeReading) String() string {
	return fmt.Sprintf(
		"window=%q managers=%d items=%d passes=%d states_observed=%d states_expected=%d "+
			"states_per_manager_pass=%.3f equivalence=%.3f mismatched=%d kept_mean=%.3f",
		r.window.name,
		r.managers,
		r.window.items,
		r.passes,
		r.statesObserved,
		r.statesExpected,
		r.statesPerManagerPass(),
		r.equivalence(),
		r.mismatched,
		r.window.keptMean,
	)
}

// probeWakeOutputBoard builds the board for one window shape and runs one pass
// of the real wake job, returning the observed states per manager and the
// per-manager reference states computed by the pre-fix per-manager call shape.
func probeWakeOutputBoard(
	ctx context.Context,
	window wakeOutputProbeWindow,
) ([]string, pkg.Items, map[string]pkg.ManagerGateStates, map[string]pkg.ManagerGateStates) {
	managers, workers, entries := probeLedger(window.managers)
	items, openSet := probeItems(window.items, workers)
	store := &mocks.AttentionStore{}
	store.IsSessionLiveReturns(true)
	store.ReadReturns(items, nil)
	store.ReserveWakeReturns(true, nil)
	store.WakeDeliveredSinceReturns(false, nil)
	ledger := &mocks.SessionLedgerStore{}
	ledger.ListReturns(entries, nil)
	provenance := &mocks.ProvenanceResolver{}
	provenance.ResolveReturns(pkg.Provenances{})
	notifier := &mocks.AttentionChangeNotifier{}
	notifier.SubscribeReturns(make(chan struct{}), func() {})
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(stdtime.Date(2026, 12, 14, 12, 0, 0, 0, stdtime.UTC))
	})
	stateDir, err := os.MkdirTemp("", "wake-output-probe-")
	Expect(err).To(BeNil())
	DeferCleanup(func() { _ = os.RemoveAll(stateDir) })
	tracker := &probeRecordingTracker{inner: pkg.NewManagerGateTracker(stateDir, clock)}
	source := &probeTranscriptSource{}
	job := pkg.NewManagerWakeJob(
		store, ledger, provenance, newWakeRecordingCarrier(), notifier, clock,
		&recordingEmissionSink{},
		pkg.WithManagerWakeTranscriptSource(source, tracker),
	)
	Expect(job.WakeOnce(ctx)).To(Succeed())

	expected := make(map[string]pkg.ManagerGateStates, len(managers))
	for _, manager := range managers {
		tracked := append([]string{manager}, workers[manager]...)
		sort.Strings(tracked)
		states, err := source.GateStates(ctx, tracked, openSet, map[string]struct{}{})
		Expect(err).To(BeNil())
		expected[manager] = states
	}
	return managers, items, expected, tracker.observed
}

// probeLedger builds the spawn ledger for a board of `count` managers, each
// with wakeOutputProbeWorkersPerManager workers.
func probeLedger(
	count int,
) ([]string, map[string][]string, pkg.SessionLedgerEntries) {
	managers := make([]string, 0, count)
	workers := make(map[string][]string, count)
	entries := make(pkg.SessionLedgerEntries, 0, count*(1+wakeOutputProbeWorkersPerManager))
	for i := 0; i < count; i++ {
		manager := fmt.Sprintf("mgr-%02d", i)
		managers = append(managers, manager)
		entries = append(entries, pkg.SessionLedgerEntry{SessionID: manager, Role: "manager"})
		for j := 0; j < wakeOutputProbeWorkersPerManager; j++ {
			worker := fmt.Sprintf("w-%02d-%d", i, j)
			workers[manager] = append(workers[manager], worker)
			entries = append(entries, pkg.SessionLedgerEntry{
				SessionID:        worker,
				Role:             "agent",
				SpawnerSessionID: manager,
			})
		}
	}
	return managers, workers, entries
}

// probeItems builds `count` open items owned by the board's workers and the
// open-session set the transcript source reads.
func probeItems(
	count int,
	workers map[string][]string,
) (pkg.Items, map[string]struct{}) {
	owners := make([]string, 0, len(workers)*wakeOutputProbeWorkersPerManager)
	for _, managerWorkers := range workers {
		owners = append(owners, managerWorkers...)
	}
	sort.Strings(owners)
	items := make(pkg.Items, 0, count)
	openSet := make(map[string]struct{}, len(owners))
	for k := 0; k < count; k++ {
		owner := owners[k%len(owners)]
		openSet[owner] = struct{}{}
		items = append(items, pkg.Item{
			ItemID:      pkg.ItemID(fmt.Sprintf("item-%04d", k)),
			ProducerID:  pkg.ProducerID(owner),
			LivenessRef: pkg.LivenessRef("session:" + owner),
			State:       pkg.OpenState,
		})
	}
	return items, openSet
}

// compareProbeOutput grades the observed projection against the reference: a
// state matches only when the session id and the whole reading agree, so an
// extra foreign state, a dropped state or a changed decision all count as
// mismatches. The verdict is exact equality — mismatched must be 0.
func compareProbeOutput(
	window wakeOutputProbeWindow,
	managers []string,
	expected map[string]pkg.ManagerGateStates,
	observed map[string]pkg.ManagerGateStates,
) wakeOutputProbeReading {
	reading := wakeOutputProbeReading{window: window, managers: len(managers), passes: 1}
	for _, manager := range managers {
		exp := make(map[string]pkg.ManagerGateState, len(expected[manager]))
		for _, state := range expected[manager] {
			exp[state.SessionID] = state
		}
		obs := make(map[string]pkg.ManagerGateState, len(observed[manager]))
		for _, state := range observed[manager] {
			obs[state.SessionID] = state
		}
		reading.statesObserved += len(observed[manager])
		reading.statesExpected += len(expected[manager])
		for session, want := range exp {
			got, ok := obs[session]
			if ok && sameProbeGateState(got, want) {
				reading.matched++
				delete(obs, session)
				delete(exp, session)
			}
		}
		reading.mismatched += len(obs) + len(exp)
	}
	return reading
}

func sameProbeGateState(a, b pkg.ManagerGateState) bool {
	return a.SessionID == b.SessionID &&
		a.Label == b.Label &&
		a.Decision == b.Decision &&
		a.Reason == b.Reason &&
		a.Detail == b.Detail
}

func runWakeOutputProbe(window wakeOutputProbeWindow) wakeOutputProbeReading {
	managers, _, expected, observed := probeWakeOutputBoard(context.Background(), window)
	return compareProbeOutput(window, managers, expected, observed)
}

var _ = Describe("manager wake output-equivalence probe", func() {
	It("is stable across the archived windows' board shapes while raw kept varies", func() {
		readings := make([]wakeOutputProbeReading, 0, len(archivedWakeOutputWindows))
		for _, window := range archivedWakeOutputWindows {
			reading := runWakeOutputProbe(window)
			GinkgoWriter.Printf("probe reading: %s\n", reading)
			readings = append(readings, reading)
		}

		// Pre-fix A/B differ >= 3x in items p50 (15 vs 126).
		Expect(archivedWakeOutputWindows[1].items).To(
			BeNumerically(">=", 3*archivedWakeOutputWindows[0].items),
		)

		minStates, maxStates := readings[0].statesPerManagerPass(), readings[0].statesPerManagerPass()
		minKept, maxKept := readings[0].window.keptMean, readings[0].window.keptMean
		for _, reading := range readings {
			Expect(reading.mismatched).To(Equal(0), reading.String())
			Expect(reading.equivalence()).To(Equal(1.0), reading.String())
			Expect(reading.statesPerManagerPass()).To(
				Equal(float64(1+wakeOutputProbeWorkersPerManager)),
				reading.String(),
			)
			if s := reading.statesPerManagerPass(); s < minStates {
				minStates = s
			} else if s > maxStates {
				maxStates = s
			}
			if k := reading.window.keptMean; k < minKept {
				minKept = k
			} else if k > maxKept {
				maxKept = k
			}
		}
		// The probe statistic varies by less than the ±10 % band ...
		Expect(maxStates / minStates).To(BeNumerically("<", 1.10))
		// ... while the raw kept mean over the same windows varies by more.
		Expect(maxKept / minKept).To(BeNumerically(">", 1.10))
	})

	It("fails when the projected output changes", func() {
		window := archivedWakeOutputWindows[0]
		managers, _, expected, observed := probeWakeOutputBoard(context.Background(), window)
		baseline := compareProbeOutput(window, managers, expected, observed)
		Expect(baseline.mismatched).To(Equal(0), baseline.String())

		// Drop one manager's states: the projection lost its whole tracked set.
		dropped := make(map[string]pkg.ManagerGateStates, len(observed))
		for manager, states := range observed {
			dropped[manager] = states
		}
		dropped[managers[0]] = nil
		dropReading := compareProbeOutput(window, managers, expected, dropped)
		Expect(dropReading.mismatched).To(BeNumerically(">", 0), dropReading.String())
		Expect(dropReading.equivalence()).To(BeNumerically("<", 1.0), dropReading.String())

		// Return the shared reading unfiltered: every manager sees foreign
		// sessions on top of its own.
		unfiltered := make(map[string]pkg.ManagerGateStates, len(observed))
		for manager := range observed {
			union := pkg.ManagerGateStates{}
			for _, other := range managers {
				union = append(union, expected[other]...)
			}
			unfiltered[manager] = union
		}
		unfilteredReading := compareProbeOutput(window, managers, expected, unfiltered)
		Expect(unfilteredReading.mismatched).To(BeNumerically(">", 0), unfilteredReading.String())
		Expect(
			unfilteredReading.equivalence(),
		).To(BeNumerically("<", 1.0), unfilteredReading.String())
	})
})
