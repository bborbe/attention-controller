// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"sync"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// wakeCall is one line the carrier was asked to type.
type wakeCall struct {
	session string
	item    string
	text    string
	bare    bool
}

// wakeRecordingCarrier is a scripted PaneCarrier that records every call. The
// mutex is not decoration: a spec that drives Run reads this from the test
// goroutine while the job writes from its own.
type wakeRecordingCarrier struct {
	mutex   chan struct{}
	calls   []wakeCall
	verdict pkg.DeliveryVerdict
}

func newWakeRecordingCarrier() *wakeRecordingCarrier {
	carrier := &wakeRecordingCarrier{mutex: make(chan struct{}, 1), verdict: pkg.DeliveryOK}
	carrier.mutex <- struct{}{}
	return carrier
}

func (c *wakeRecordingCarrier) TypeIntoPane(
	_ context.Context,
	delivery *pkg.PaneDelivery,
	text string,
	bare bool,
) (pkg.DeliveryVerdict, string) {
	<-c.mutex
	defer func() { c.mutex <- struct{}{} }()
	c.calls = append(c.calls, wakeCall{
		session: delivery.SessionID,
		item:    delivery.StoreItemID,
		text:    text,
		bare:    bare,
	})
	return c.verdict, "scripted"
}

// recorded returns a copy of the calls made so far.
func (c *wakeRecordingCarrier) recorded() []wakeCall {
	<-c.mutex
	defer func() { c.mutex <- struct{}{} }()
	copied := make([]wakeCall, len(c.calls))
	copy(copied, c.calls)
	return copied
}

// sessions returns the session of every recorded call.
func (c *wakeRecordingCarrier) sessions() []string {
	sessions := make([]string, 0, len(c.recorded()))
	for _, call := range c.recorded() {
		sessions = append(sessions, call.session)
	}
	return sessions
}

// setVerdict swaps the verdict the carrier returns.
func (c *wakeRecordingCarrier) setVerdict(verdict pkg.DeliveryVerdict) {
	<-c.mutex
	defer func() { c.mutex <- struct{}{} }()
	c.verdict = verdict
}

// recordingEmissionSink records every emission, and can be made to fail so a
// caller's "the delivery already happened, the record is only a log" path is
// reachable in a test.
type recordingEmissionSink struct {
	records []pkg.ManagerWakeEmission
	err     error
}

func (s *recordingEmissionSink) Append(
	_ context.Context,
	emission pkg.ManagerWakeEmission,
) error {
	s.records = append(s.records, emission)
	return s.err
}

// wakeItem builds an open item raised by a session.
func wakeItem(id string, session string) pkg.Item {
	return pkg.Item{
		ItemID:      pkg.ItemID(id),
		ProducerID:  pkg.ProducerID(session),
		LivenessRef: pkg.LivenessRef("session:" + session),
		Payload:     pkg.Payload("gate " + id),
	}
}

// goalWakeItem builds one open card whose stored target names a goal — the
// routing decision keeps() reads.
func goalWakeItem(id string, session string, goal string) pkg.Item {
	item := wakeItem(id, session)
	item.Target = pkg.Target(pkg.GoalTargetPrefix + goal)
	return item
}

// ledgerRow builds one spawn-ledger row.
func ledgerRow(session string, role string, spawner string) pkg.SessionLedgerEntry {
	return pkg.SessionLedgerEntry{
		SessionID:        session,
		Role:             role,
		SpawnerSessionID: spawner,
	}
}

// ledgerRowInVault builds one spawn-ledger row carrying the cwd the vault
// comparison reads.
func ledgerRowInVault(
	session string,
	role string,
	spawner string,
	cwd string,
) pkg.SessionLedgerEntry {
	row := ledgerRow(session, role, spawner)
	row.Cwd = cwd
	return row
}

var _ = Describe("manager wake job", func() {
	var (
		store      *mocks.AttentionStore
		ledger     *mocks.SessionLedgerStore
		provenance *mocks.ProvenanceResolver
		notifier   *mocks.AttentionChangeNotifier
		carrier    *wakeRecordingCarrier
		sink       *recordingEmissionSink
		live       map[string]bool
		now        stdtime.Time
		clock      libtime.CurrentDateTimeGetter
		// clockMu guards now between the test goroutine (advance) and a Run
		// goroutine reading the injected clock.
		clockMu sync.Mutex
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		ledger = &mocks.SessionLedgerStore{}
		provenance = &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		notifier = &mocks.AttentionChangeNotifier{}
		notifier.SubscribeReturns(make(chan struct{}), func() {})
		carrier = newWakeRecordingCarrier()
		sink = &recordingEmissionSink{}
		live = map[string]bool{}
		store.IsSessionLiveCalls(func(_ context.Context, sessionID string) bool {
			return live[sessionID]
		})
		// The wake budget: grant by default, so a spec about ownership or batching
		// is not silently silenced by an unstubbed reservation. The cap's own specs
		// stub the refusal; the delivery-record read defaults to "not delivered".
		store.ReserveWakeReturns(true, nil)
		store.WakeDeliveredSinceReturns(false, nil)
		now = stdtime.Date(2026, 11, 18, 12, 0, 0, 0, stdtime.UTC)
		clock = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			clockMu.Lock()
			defer clockMu.Unlock()
			return libtime.DateTime(now)
		})
	})

	// newJob builds a job with the default vault scope, so ownership resolves the
	// way production does: a worker inherits its spawner's goal and a manager owns
	// its own. A spec that scripts the vault passes its own scope LAST, which
	// replaces the default.
	newJob := func(options ...pkg.ManagerWakeOption) pkg.ManagerWakeJob {
		base := make([]pkg.ManagerWakeOption, 0, 1+len(options))
		base = append(
			base,
			pkg.WithManagerWakeGoalScope(&stubGoalScope{subjects: defaultSubjects}),
		)
		return pkg.NewManagerWakeJob(
			store, ledger, provenance, carrier, notifier, clock, sink,
			append(base, options...)...,
		)
	}

	// advance moves the injected clock forward.
	advance := func(duration stdtime.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(duration)
	}

	// flushBatch runs the pass that buffers an entering card and the pass one
	// batch window later that types it.
	flushBatch := func(job pkg.ManagerWakeJob) {
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
	}

	// oneManager seeds a live manager with one worker of its own.
	oneManager := func() {
		live["mgr-1"] = true
		ledger.ListReturns(pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("w-1", "agent", "mgr-1"),
		}, nil)
	}

	It(
		"TestBatchWindowStaysWithinOneTick — an entering card is typed within the job's own wake target",
		func() {
			// The window is a delay on every card, so it may never exceed the tick
			// the job already promises (raised → woken within ManagerWakeInterval).
			Expect(pkg.ManagerWakeBatchWindow).To(BeNumerically("<=", pkg.ManagerWakeInterval))

			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
			job := newJob()

			// The first pass buffers the card; nothing is typed inside the window.
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(BeEmpty())

			// ONE tick later — not the old 60 s — the card is typed.
			advance(pkg.ManagerWakeInterval)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(1))
			Expect(carrier.recorded()[0].text).To(ContainSubstring("item-1"))
		},
	)

	It("TestEmitOnlyOnEnterNotOnRepoll — emits only entries that enter the kept set", func() {
		oneManager()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1"), wakeItem("item-2", "w-1")}, nil)
		job := newJob()

		// The first pass buffers both cards; nothing is typed inside the window.
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())

		// The window closes: both cards ride ONE line.
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-1"))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-2"))

		// A second pass over the unchanged store types nothing.
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))

		// A third entry emits exactly one line, naming only the third.
		store.ReadReturns(pkg.Items{
			wakeItem("item-1", "w-1"),
			wakeItem("item-2", "w-1"),
			wakeItem("item-3", "w-1"),
		}, nil)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(2))
		Expect(carrier.recorded()[1].text).To(ContainSubstring("item-3"))
		Expect(carrier.recorded()[1].text).NotTo(ContainSubstring("item-1"))

		// An entry that leaves the set and re-enters it emits again.
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1"), wakeItem("item-2", "w-1")}, nil)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(2))
		store.ReadReturns(pkg.Items{
			wakeItem("item-1", "w-1"),
			wakeItem("item-2", "w-1"),
			wakeItem("item-3", "w-1"),
		}, nil)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(2))
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(3))
		Expect(carrier.recorded()[2].text).To(ContainSubstring("item-3"))
	})

	It(
		"TestRearmReEmitsEntryOlderThanReemitAfter — one re-emit per window, none inside it",
		func() {
			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
			job := newJob()

			Expect(job.WakeOnce(context.Background())).To(Succeed())
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(1))

			// Inside the window: no re-emit.
			advance(pkg.ManagerWakeReemitAfter - stdtime.Minute)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(1))

			// Past the window: the entry re-enters the batch...
			advance(2 * stdtime.Minute)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(1))

			// ...and is typed when its own batch window closes: exactly one re-emit.
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(2))

			// A second consecutive pass past the window emits nothing, because the
			// first one moved the entry's last-emission timestamp.
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(2))
		},
	)

	It("TestProducerIDScopingIgnoresPeerCard — a live peer manager's card never fires", func() {
		live["mgr-1"] = true
		live["mgr-2"] = true
		peerWorker := pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("mgr-2", "manager", ""),
			ledgerRow("w-2", "agent", "mgr-2"),
		}
		ledger.ListReturns(peerWorker, nil)
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-2")}, nil)

		flushBatch(newJob())
		Expect(carrier.sessions()).To(ConsistOf("mgr-2"))

		// ⚠️ The same fixture with the peer DEAD types NOTHING. A dead manager
		// does not hand its card to a peer: the card keeps targeting the peer's
		// goal and climbs at its `escalate_at` (row D). Inheriting on absence
		// here is what made a card jump a tier permanently.
		carrier = newWakeRecordingCarrier()
		live["mgr-2"] = false
		flushBatch(newJob())
		Expect(carrier.sessions()).To(BeEmpty())

		// Positive control: this manager's OWN worker is kept.
		carrier = newWakeRecordingCarrier()
		live["mgr-2"] = true
		ledger.ListReturns(pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("mgr-2", "manager", ""),
			ledgerRow("w-1", "agent", "mgr-1"),
		}, nil)
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
		flushBatch(newJob())
		Expect(carrier.sessions()).To(ConsistOf("mgr-1"))

		// Positive control: a card whose SESSION is this manager but which
		// another producer raised is still kept — only a card the manager
		// ITSELF produced is dropped.
		carrier = newWakeRecordingCarrier()
		store.ReadReturns(pkg.Items{{
			ItemID:      "item-1",
			ProducerID:  "elsewhere",
			LivenessRef: "session:mgr-1",
			Payload:     "gate item-1",
		}}, nil)
		flushBatch(newJob())
		Expect(carrier.sessions()).To(ConsistOf("mgr-1"))

		// ⚠️ An item owned by NOBODY resolves to the FLEET, not to every manager.
		// With no fleet registration attached it is typed nowhere — the model
		// keeps an unowned card off every goal manager's feed.
		carrier = newWakeRecordingCarrier()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "ghost")}, nil)
		flushBatch(newJob())
		Expect(carrier.sessions()).To(BeEmpty())

		// Positive control: with a live fleet registered, the same unowned item is
		// the fleet's.
		carrier = newWakeRecordingCarrier()
		live["fleet-1"] = true
		store.ReadReturns(pkg.Items{wakeItem("item-1", "ghost")}, nil)
		flushBatch(newJob(pkg.WithManagerWakeFleetRegistry(
			&stubFleetRegistry{registrations: []pkg.FleetManagerRegistration{
				{SessionID: "fleet-1", ResolvedAt: "2026-11-21T10:00:00+01:00"},
			}},
		)))
		Expect(carrier.sessions()).To(ConsistOf("fleet-1"))
	})

	It(
		"TestStoredTargetRoutesTheCard — a card reaches the tier its target names, escalated or not",
		func() {
			// ⚠️ Defect (1): `keeps()` re-resolved the PRODUCER's owner and never read
			// `item.Target`, so a card the escalation job had moved up a tier was still
			// kept and dropped for exactly the managers it was at before — the climb
			// reached nobody. The stored target is the routing decision.
			live["mgr-1"] = true
			live["mgr-topic"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-1", "manager", ""),
				ledgerRow("mgr-topic", "manager", ""),
				ledgerRow("w-1", "agent", "mgr-1"),
			}, nil)
			scope := &stubGoalScope{subjects: map[string]stubSubject{
				"mgr-1":     {goal: "Goal mgr-1", ok: true},
				"mgr-topic": {topic: "Some Topic", ok: true},
			}}

			// The producer is structurally the GOAL manager's worker, but the card's
			// stored target is the TOPIC manager's — the shape escalation produces.
			escalated := wakeItem("item-1", "w-1")
			escalated.Target = pkg.Target("topic:Some Topic")
			store.ReadReturns(pkg.Items{escalated}, nil)
			flushBatch(newJob(pkg.WithManagerWakeGoalScope(scope)))
			Expect(carrier.sessions()).To(ConsistOf("mgr-topic"))

			// Control: an item with NO stored target still resolves structurally,
			// exactly as before — the goal manager keeps its own worker's card.
			carrier = newWakeRecordingCarrier()
			store.ReadReturns(pkg.Items{wakeItem("item-2", "w-1")}, nil)
			flushBatch(newJob(pkg.WithManagerWakeGoalScope(scope)))
			Expect(carrier.sessions()).To(ConsistOf("mgr-1"))
		},
	)

	It("TestSelfProducedCardNeverWakesItsProducer — a manager is never typed its own card", func() {
		oneManager()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "mgr-1")}, nil)

		// The card the manager raised is buffered-then-flushed like any other;
		// the drop happens in the keep-set, so nothing is ever typed and nothing
		// is recorded.
		flushBatch(newJob())
		Expect(carrier.sessions()).To(BeEmpty())
		Expect(sink.records).To(BeEmpty())

		// ⚠️ The test is on ProducerID, not on the liveness_ref-resolved session.
		// A card the manager PRODUCED for its own worker is still the manager's
		// own card, and is dropped even though liveness_ref names the worker.
		carrier = newWakeRecordingCarrier()
		store.ReadReturns(pkg.Items{{
			ItemID:      "item-1",
			ProducerID:  "mgr-1",
			LivenessRef: "session:w-1",
			Payload:     "gate item-1",
		}}, nil)
		flushBatch(newJob())
		Expect(carrier.sessions()).To(BeEmpty())

		// Positive control: the same worker card raised by ANOTHER producer is
		// kept, so the drop is scoped to the producer rather than to the worker.
		carrier = newWakeRecordingCarrier()
		store.ReadReturns(pkg.Items{{
			ItemID:      "item-1",
			ProducerID:  "elsewhere",
			LivenessRef: "session:w-1",
			Payload:     "gate item-1",
		}}, nil)
		flushBatch(newJob())
		Expect(carrier.sessions()).To(ConsistOf("mgr-1"))

		// A producer written with the `session:` marker names the same manager
		// (`sessionIDFromItem` strips it as a last resort).
		carrier = newWakeRecordingCarrier()
		store.ReadReturns(pkg.Items{{
			ItemID:     "item-1",
			ProducerID: "session:mgr-1",
			Payload:    "gate item-1",
		}}, nil)
		flushBatch(newJob())
		Expect(carrier.sessions()).To(BeEmpty())

		// An item whose `liveness_ref` resolves EMPTY but whose producer is the
		// manager is still the manager's own card.
		carrier = newWakeRecordingCarrier()
		store.ReadReturns(pkg.Items{{
			ItemID:      "item-1",
			ProducerID:  "mgr-1",
			LivenessRef: "session:   ",
			Payload:     "gate item-1",
		}}, nil)
		flushBatch(newJob())
		Expect(carrier.sessions()).To(BeEmpty())
	})

	It("TestHop3bDropsOnLiveNonWorker — a live peer manager's own gate is dropped", func() {
		live["mgr-1"] = true
		live["mgr-2"] = true
		ledger.ListReturns(pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("mgr-2", "manager", ""),
		}, nil)
		store.ReadReturns(pkg.Items{wakeItem("item-1", "mgr-2")}, nil)

		// The card is mgr-2's OWN (producer == mgr-2): mgr-1 drops it as a live
		// peer's gate, and mgr-2 drops it as self-produced. Neither is typed.
		flushBatch(newJob())
		Expect(carrier.sessions()).To(BeEmpty())

		// ⚠️ A dead peer's own gate is typed NOWHERE: it keeps targeting that
		// peer's goal and climbs at its `escalate_at`, rather than being inherited
		// by whichever manager is still live.
		carrier = newWakeRecordingCarrier()
		live["mgr-2"] = false
		flushBatch(newJob())
		Expect(carrier.sessions()).To(BeEmpty())
	})

	It(
		"TestPeerManagerOwnGateDroppedAtEveryTier — a live manager's own gate is dropped for every manager but its spawner, whatever the target names",
		func() {
			// Measured 2026-12-29: session b5c2c9fe (a goal manager, spawner
			// 5603b79f) was emitted to the Fleet Manager on a `fleet` target,
			// because the goal-tier spawner branch no longer runs once escalation
			// climbs the target and `ownsTier` hands the card to the tier manager.
			// A live manager's own gate must drop for every manager but its own
			// live spawner, whatever tier the target names.
			live["mgr-topic"] = true
			live["mgr-goal"] = true
			live["fleet-1"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-topic", "manager", ""),
				ledgerRow("mgr-goal", "manager", "mgr-topic"),
				ledgerRow("fleet-1", "manager", ""),
			}, nil)
			scope := &stubGoalScope{subjects: map[string]stubSubject{
				"mgr-topic": {topic: "Some Topic", ok: true},
				"mgr-goal":  {goal: "Goal mgr-goal", ok: true},
				"fleet-1":   {goal: "Goal fleet-1", ok: true},
			}}
			fleet := &stubFleetRegistry{registrations: []pkg.FleetManagerRegistration{
				{SessionID: "fleet-1", ResolvedAt: "2026-11-21T10:00:00+01:00"},
			}}
			item := wakeItem("item-1", "mgr-goal")
			item.Target = pkg.FleetTarget
			store.ReadReturns(pkg.Items{item}, nil)

			// The Fleet Manager owns the `fleet` tier, but the gate is a live
			// manager's own and its spawner is the topic manager: the spawner
			// keeps it, the Fleet Manager does not.
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(scope),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(ConsistOf("mgr-topic"))

			// Positive control: the same `fleet` target with a WORKER's session
			// still routes to the Fleet Manager — the drop is the live-manager
			// session, not the climbed target.
			carrier = newWakeRecordingCarrier()
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-topic", "manager", ""),
				ledgerRow("mgr-goal", "manager", "mgr-topic"),
				ledgerRow("fleet-1", "manager", ""),
				ledgerRow("w-1", "agent", "mgr-topic"),
			}, nil)
			workerItem := wakeItem("item-2", "w-1")
			workerItem.Target = pkg.FleetTarget
			store.ReadReturns(pkg.Items{workerItem}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(scope),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(ConsistOf("fleet-1"))

			// Positive control: a live manager with NO spawner is dropped at the
			// fleet tier too (hop 3b) — the Fleet Manager is not woken for it.
			carrier = newWakeRecordingCarrier()
			live["mgr-solo"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-topic", "manager", ""),
				ledgerRow("fleet-1", "manager", ""),
				ledgerRow("mgr-solo", "manager", ""),
			}, nil)
			soloItem := wakeItem("item-3", "mgr-solo")
			soloItem.Target = pkg.FleetTarget
			store.ReadReturns(pkg.Items{soloItem}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(scope),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(BeEmpty())
		},
	)

	It(
		"TestRoleHumanNeverWakes — the operator's own workspace is not a manager's to route",
		func() {
			live["mgr-1"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-1", "manager", ""),
				// The reported case: the manager IS the human row's spawner, so the
				// `own-worker` branch would keep it — which is exactly the wake that
				// fired three times on 2026-10-27 and relayed nothing.
				ledgerRow("human-1", "human", "mgr-1"),
				ledgerRow("w-1", "agent", "mgr-1"),
			}, nil)
			store.ReadReturns(pkg.Items{
				wakeItem("item-human", "human-1"),
				wakeItem("item-worker", "w-1"),
			}, nil)

			flushBatch(newJob())
			// The worker's card still wakes the manager; only the human row is dropped.
			Expect(carrier.recorded()).To(HaveLen(1))
			Expect(carrier.recorded()[0].text).To(ContainSubstring("item-worker"))

			// Positive control: the same row read as an agent is kept, so the drop is
			// the `role: human` predicate and not the spawn edge.
			carrier = newWakeRecordingCarrier()
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-1", "manager", ""),
				ledgerRow("human-1", "agent", "mgr-1"),
			}, nil)
			store.ReadReturns(pkg.Items{wakeItem("item-human", "human-1")}, nil)
			flushBatch(newJob())
			Expect(carrier.recorded()).To(HaveLen(1))
			Expect(carrier.recorded()[0].text).To(ContainSubstring("item-human"))
		},
	)

	It(
		"TestCrossVaultSpawnerNeverWakes — a manager does not keep a worker it spawned in another vault",
		func() {
			live["mgr-1"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRowInVault(
					"mgr-1", "manager", "", "/Users/x/vaults/seibert-brogrammers",
				),
				ledgerRowInVault(
					"w-1", "agent", "mgr-1", "/Users/x/vaults/private-personal",
				),
			}, nil)
			store.ReadReturns(pkg.Items{wakeItem("item-cross", "w-1")}, nil)

			// The spawn edge names mgr-1, but the two vaults differ, so ownership is
			// not conferred and the card is dropped. Measured 2026-11-25: `2410e53c`
			// (seibert-brogrammers) spawned `76e9af4b` (private-personal) and kept 142
			// emission rows.
			flushBatch(newJob())
			Expect(carrier.recorded()).To(BeEmpty())

			// Positive control: the same spawn edge inside ONE vault still keeps the
			// card, so the drop is the vault comparison and not the spawn edge.
			carrier = newWakeRecordingCarrier()
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRowInVault(
					"mgr-1", "manager", "", "/Users/x/vaults/private-personal",
				),
				ledgerRowInVault(
					"w-1", "agent", "mgr-1", "/Users/x/vaults/private-personal",
				),
			}, nil)
			flushBatch(newJob())
			Expect(carrier.recorded()).To(HaveLen(1))
		},
	)

	It(
		"TestSpawnerKeepsItsWorkerAcrossGoals — the spawner keeps its own worker's card whatever goal the task names",
		func() {
			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-foreign", "w-1")}, nil)

			// ⚠️ Lane 3 (decision recorded on the task page 2026-12-04): SPAWNER FIRST. The manager
			// that spawned the worker owns its card at the goal tier even when the
			// task names another goal. Routing by the task's goal landed the gate on
			// a goal manager that was often stamped on no page and refused "not this
			// session's worker" — 30 of 32 ownership refusals measured 2026-12-04.
			// This supersedes the prior "TestForeignGoalNeverWakes" drop.
			flushBatch(newJob(pkg.WithManagerWakeGoalScope(&stubGoalScope{
				subjects: map[string]stubSubject{
					"w-1":   {goal: "Other Goal", ok: true},
					"mgr-1": {goal: "Goal mgr-1", ok: true},
				},
			})))
			Expect(carrier.sessions()).To(ConsistOf("mgr-1"))

			// A DIFFERENT live manager (not the spawner) does not keep it — the keep
			// is the spawn edge, not "every manager sees every card".
			carrier = newWakeRecordingCarrier()
			live["mgr-2"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-1", "manager", ""),
				ledgerRow("mgr-2", "manager", ""),
				ledgerRow("w-1", "agent", "mgr-1"),
			}, nil)
			flushBatch(newJob(pkg.WithManagerWakeGoalScope(&stubGoalScope{
				subjects: map[string]stubSubject{
					"w-1":   {goal: "Other Goal", ok: true},
					"mgr-1": {goal: "Goal mgr-1", ok: true},
					"mgr-2": {goal: "Goal mgr-2", ok: true},
				},
			})))
			Expect(carrier.sessions()).To(ConsistOf("mgr-1"))
		},
	)

	It(
		"TestSpawnerWakesForItsWorkerBeforeTheGoalOwner — the spawner keeps a worker another goal's manager also owns",
		func() {
			live["mgr-goal"] = true
			live["mgr-spawn"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-goal", "manager", ""),
				ledgerRow("mgr-spawn", "manager", ""),
				ledgerRow("w-1", "agent", "mgr-spawn"),
			}, nil)
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)

			// ⚠️ Lane 3 (decision recorded on the task page 2026-12-04): SPAWNER FIRST. mgr-spawn
			// SPAWNED w-1, so it owns the card at the goal tier even though the
			// task's goal belongs to mgr-goal. The answerer accepts the spawn edge
			// unconditionally; the goal manager must instead admit through a scope
			// it may not resolve, which is the 30-of-32 ownership refusal. This
			// supersedes "TestGoalOwnerWakesForForeignSpawnedWorker".
			flushBatch(newJob(pkg.WithManagerWakeGoalScope(&stubGoalScope{
				subjects: map[string]stubSubject{
					"w-1":       {goal: "Goal mgr-goal", ok: true},
					"mgr-goal":  {goal: "Goal mgr-goal", ok: true},
					"mgr-spawn": {goal: "Goal mgr-spawn", ok: true},
				},
			})))
			Expect(carrier.sessions()).To(ConsistOf("mgr-spawn"))
		},
	)

	It(
		"TestLiveSpawnerKeepsAWorkerWhoseGoalManagerIsDead — the spawner owns the card while it lives",
		func() {
			live["mgr-spawn"] = true
			live["fleet-1"] = true
			// The task's goal ("Dead Goal") has no live manager.
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-spawn", "manager", ""),
				ledgerRow("w-1", "agent", "mgr-spawn"),
			}, nil)
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)

			fleet := &stubFleetRegistry{registrations: []pkg.FleetManagerRegistration{
				{SessionID: "fleet-1", ResolvedAt: "2026-11-21T10:00:00+01:00"},
			}}
			// ⚠️ Lane 3 (decision recorded on the task page 2026-12-04): SPAWNER FIRST. The task's
			// goal has no live manager, but mgr-spawn SPAWNED w-1 and is live, so it
			// owns the card at the goal tier — the card is not left for a goal
			// manager that is gone. This supersedes "TestDeadGoalOwnerStaysTargetedAtItsGoal"
			// and its "absence is escalation's job" principle: the spawner is a LIVE
			// owner, so the card does not sit unowned. Only when the spawner too is
			// dead does the card climb (see TestClimbsToTheGoalManagerWhenTheSpawnerIsDead).
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{
					subjects: map[string]stubSubject{
						"w-1":       {goal: "Dead Goal", ok: true},
						"mgr-spawn": {goal: "Goal mgr-spawn", ok: true},
					},
				}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(ConsistOf("mgr-spawn"))
		},
	)

	It(
		"TestClimbsToTheGoalManagerWhenTheSpawnerIsDead — a dead spawner lets the card climb to its goal tier",
		func() {
			// mgr-spawn is NOT live; the goal's own manager is.
			live["mgr-goal"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-goal", "manager", ""),
				ledgerRow("mgr-spawn", "manager", ""),
				ledgerRow("w-1", "agent", "mgr-spawn"),
			}, nil)
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)

			// ⚠️ Lane 3 (decision recorded on the task page 2026-12-04): the SPAWNER-FIRST branch
			// fires only while the spawner is a LIVE manager. Here mgr-spawn is dead,
			// so the card climbs to the goal tier and mgr-goal — the goal's own
			// manager — keeps it. This is the "climb only on the owner's death" half.
			flushBatch(newJob(pkg.WithManagerWakeGoalScope(&stubGoalScope{
				subjects: map[string]stubSubject{
					"w-1":       {goal: "Goal mgr-goal", ok: true},
					"mgr-goal":  {goal: "Goal mgr-goal", ok: true},
					"mgr-spawn": {goal: "Goal mgr-spawn", ok: true},
				},
			})))
			Expect(carrier.sessions()).To(ConsistOf("mgr-goal"))
		},
	)

	It(
		"TestOperatorOnlyCardNeverWakesAManager — an operator-tier gate still escalates past every manager",
		func() {
			// ⚠️ Lane 3 inverted control: the spawner-first branch must NOT swallow an
			// operator-only card. The store targets an operator-tier permission gate
			// at the operator; `keeps()` must return false for every manager, so the
			// card escalates to the operator exactly as before.
			live["mgr-1"] = true
			live["fleet-1"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-1", "manager", ""),
				ledgerRow("w-1", "agent", "mgr-1"),
			}, nil)
			operatorCard := wakeItem("item-op", "w-1")
			operatorCard.Target = pkg.OperatorTarget
			store.ReadReturns(pkg.Items{operatorCard}, nil)

			fleet := &stubFleetRegistry{registrations: []pkg.FleetManagerRegistration{
				{SessionID: "fleet-1", ResolvedAt: "2026-11-21T10:00:00+01:00"},
			}}
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{
					subjects: map[string]stubSubject{
						"w-1":   {goal: "Goal mgr-1", ok: true},
						"mgr-1": {goal: "Goal mgr-1", ok: true},
					},
				}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.recorded()).To(BeEmpty())
		},
	)

	It(
		"TestBusyComposerRetainsTheWakeUntilFree — a busy-composer deferral is not lost and delivers once the composer frees",
		func() {
			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
			job := newJob()
			carrier.setVerdict(pkg.DeliveryRetry)

			// The composer is busy: the wake is deferred (retained), never delivered — no
			// emission is recorded, so the busy attempt did not land.
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(sink.records).To(BeEmpty())

			// The composer frees; the retained wake is delivered on a later pass — the
			// deferral was not a drop. (The wake_queued / wake_drained lines make this
			// retention observable in production.)
			carrier.setVerdict(pkg.DeliveryOK)
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(sink.records).To(HaveLen(1))
			Expect(sink.records[0].ItemIDs).To(ConsistOf(pkg.ItemID("item-1")))
		},
	)

	It(
		"TestBusyComposerPersistsTheWakeToTheStore — a deferral is written to the store keyed by the manager, so it survives the process",
		func() {
			// The in-memory batch is the carrier only within this process: a restart
			// forgets it, and a manager continuously busy past every pass never frees
			// at one. The store record is what a turn-boundary drain can find.
			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
			job := newJob()
			carrier.setVerdict(pkg.DeliveryRetry)

			Expect(job.WakeOnce(context.Background())).To(Succeed())
			// The first pass only opens the batch; the window must elapse before a
			// pass attempts delivery and meets the busy composer.
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())

			Expect(store.PutPendingWakeCallCount()).To(BeNumerically(">=", 1))
			_, managerSession, itemID, _ := store.PutPendingWakeArgsForCall(0)
			Expect(managerSession).To(Equal("mgr-1"))
			Expect(itemID).To(Equal(pkg.ItemID("item-1")))
		},
	)

	It(
		"TestSuccessfulDeliveryClearsThePendingWakeQueuedAtCreation — the record is written at creation and cleared on delivery, so the drain cannot re-deliver",
		func() {
			// The wake is queued at card creation so the drain can deliver it at the
			// manager's next POST; a pass delivery clears the record again, so the
			// turn-boundary drain finds nothing for it and the item is delivered
			// exactly once.
			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
			job := newJob()
			carrier.setVerdict(pkg.DeliveryOK)

			Expect(job.WakeOnce(context.Background())).To(Succeed())
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())

			Expect(sink.records).To(HaveLen(1))
			Expect(store.PutPendingWakeCallCount()).To(BeNumerically(">=", 1))
			Expect(store.ClearPendingWakesCallCount()).To(Equal(1))
			_, managerSession, itemIDs := store.ClearPendingWakesArgsForCall(0)
			Expect(managerSession).To(Equal("mgr-1"))
			Expect(itemIDs).To(ConsistOf(pkg.ItemID("item-1")))
		},
	)

	It(
		"TestADeliveredWakeClearsItsPendingRecord — a pass delivery must not leave the record for the drain to re-deliver",
		func() {
			// The reviewer's blocking finding: a record written on a deferral
			// outlived a later successful pass delivery, so the turn-boundary
			// drain returned the still-open item a second time. Exactly-once held
			// within each path but not across them.
			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
			job := newJob()
			carrier.setVerdict(pkg.DeliveryRetry)

			Expect(job.WakeOnce(context.Background())).To(Succeed())
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(store.PutPendingWakeCallCount()).To(BeNumerically(">=", 1))

			// The composer frees; the next pass delivers, and must clear the record.
			carrier.setVerdict(pkg.DeliveryOK)
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())

			Expect(sink.records).To(HaveLen(1))
			Expect(store.ClearPendingWakesCallCount()).To(Equal(1))
			_, managerSession, itemIDs := store.ClearPendingWakesArgsForCall(0)
			Expect(managerSession).To(Equal("mgr-1"))
			Expect(itemIDs).To(ConsistOf(pkg.ItemID("item-1")))
		},
	)

	It(
		"TestNoGoalTaskGoesToTheFleetManagerOnly — a card whose task declares no goal wakes only the Fleet Manager",
		func() {
			// The task EXISTS but declares no `goals:`, so Foreign answers
			// ok=false while SessionResolved is true. Before this change that
			// combination missed the unowned branch, fell through to hop 3b, and
			// was kept by EVERY manager — measured 2026-11-24 as three cards typed
			// to two goal managers in one hour.
			carrier = newWakeRecordingCarrier()
			live["mgr-1"] = true
			live["fleet-1"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-1", "manager", ""),
				ledgerRow("fleet-1", "manager", ""),
			}, nil)
			fleet := &stubFleetRegistry{registrations: []pkg.FleetManagerRegistration{
				{SessionID: "fleet-1", ResolvedAt: "2026-11-21T10:00:00+01:00"},
			}}
			store.ReadReturns(pkg.Items{wakeItem("item-nogoal", "w-nogoal")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(Equal([]string{"fleet-1"}))

			// With no live Fleet Manager it is typed nowhere, rather than into
			// every manager.
			carrier = newWakeRecordingCarrier()
			live["fleet-1"] = false
			store.ReadReturns(pkg.Items{wakeItem("item-nogoal", "w-nogoal")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{}),
				pkg.WithManagerWakeFleetRegistry(&stubFleetRegistry{}),
			))
			Expect(carrier.recorded()).To(BeEmpty())
		},
	)

	It(
		"TestUnownedClassGoesToTheFleetManagerOnly — a card whose producer anchors no task wakes only the Fleet Manager",
		func() {
			twoManagers := func() {
				live["mgr-1"] = true
				live["fleet-1"] = true
				ledger.ListReturns(pkg.SessionLedgerEntries{
					ledgerRow("mgr-1", "manager", ""),
					ledgerRow("fleet-1", "manager", ""),
				}, nil)
			}
			fleet := &stubFleetRegistry{registrations: []pkg.FleetManagerRegistration{
				{SessionID: "fleet-1", ResolvedAt: "2026-11-21T10:00:00+01:00"},
			}}

			// The vault can name no owner (ok false): the unowned class. It goes
			// to the Fleet Manager alone.
			twoManagers()
			store.ReadReturns(pkg.Items{wakeItem("item-cron", "exit-observer-keeper")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{noTask: true}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(Equal([]string{"fleet-1"}))

			// ⚠️ The regression this change exists for: a manager with NO goal
			// page is still a real manager (it has a ledger row), so the unowned
			// card must NOT be kept for it. v0.107.9 gated on `ManagerResolved`
			// and typed the card to `5a44d47d` here.
			carrier = newWakeRecordingCarrier()
			twoManagers()
			store.ReadReturns(pkg.Items{wakeItem("item-cron", "exit-observer-keeper")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{noTask: true}),
				pkg.WithManagerWakeFleetRegistry(&stubFleetRegistry{}),
			))
			Expect(carrier.recorded()).To(BeEmpty())

			// Positive control: the manager's OWN worker is still typed to it even
			// though the worker's task does not resolve — the spawn edge reaches the
			// manager's own goal.
			carrier = newWakeRecordingCarrier()
			live["mgr-1"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-1", "manager", ""),
				ledgerRow("w-own", "agent", "mgr-1"),
			}, nil)
			store.ReadReturns(pkg.Items{wakeItem("item-own", "w-own")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{
					subjects: map[string]stubSubject{"mgr-1": {goal: "Goal mgr-1", ok: true}},
				}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(Equal([]string{"mgr-1"}))

			// With no live Fleet Manager registration the unowned card is typed
			// nowhere rather than into every manager.
			carrier = newWakeRecordingCarrier()
			twoManagers()
			live["fleet-1"] = false
			store.ReadReturns(pkg.Items{wakeItem("item-cron", "exit-observer-keeper")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{noTask: true}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.recorded()).To(BeEmpty())
		},
	)

	It(
		"TestFleetManagerWithoutLedgerRowIsStillWoken — the unowned class reaches a tab-started Fleet Manager",
		func() {
			// ⚠️ The regression this change exists for. `keeps()` routes the
			// unowned and task-with-no-goal classes to the Fleet Manager ALONE,
			// reading the REGISTRY — but `liveManagers()` enumerated the ledger,
			// and a Fleet Manager started in a plain tab writes no ledger row.
			// Measured 2026-11-26: `9564fdf5`, `7f512f18`, `52b0bf3e` and
			// `1b75167a` are all absent from `GET /api/1.0/session-ledger`, and
			// 62 of the 118 operator-answered manager-tier gates were in that
			// class with no wake typed for any of them.
			fleet := &stubFleetRegistry{registrations: []pkg.FleetManagerRegistration{
				{SessionID: "fleet-1", ResolvedAt: "2026-11-21T10:00:00+01:00"},
			}}
			live["mgr-1"] = true
			live["fleet-1"] = true
			// The ledger carries the goal manager ONLY: fleet-1 has no row.
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRow("mgr-1", "manager", ""),
			}, nil)
			store.ReadReturns(pkg.Items{wakeItem("item-cron", "exit-observer-keeper")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{noTask: true}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(Equal([]string{"fleet-1"}))

			// Negative control: the same registration, not live, is still typed
			// nowhere — adding it must never route an unowned card to a dead
			// session.
			carrier = newWakeRecordingCarrier()
			live["fleet-1"] = false
			store.ReadReturns(pkg.Items{wakeItem("item-cron", "exit-observer-keeper")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{noTask: true}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.recorded()).To(BeEmpty())
		},
	)

	It(
		"TestGoalManagerWithoutLedgerRowIsStillWoken — a goal-targeted card reaches a tab-started goal manager",
		func() {
			// ⚠️ The regression this change exists for. `keeps()` routes by the
			// stored target and `ownsTier` compares the manager's own subject —
			// but `liveManagers()` enumerated the ledger, and a goal manager
			// started in a plain tab (or resumed) writes no ledger row, while the
			// goal page's stamp still resolves it. Measured 2026-12-04 on
			// v0.121.0: 204 of 281 produced tier-manager cards targeted a goal
			// whose live manager (`0817a46b`) had a heartbeat and no ledger row,
			// and no wake was typed for any of them.
			scope := &stubGoalScope{
				subjects: map[string]stubSubject{
					"goal-mgr-1": {goal: "Goal G", ok: true},
				},
				goalOwner: map[string]string{"producer-1": "goal-mgr-1"},
			}
			live["goal-mgr-1"] = true
			// The ledger carries NO row for goal-mgr-1.
			ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
			store.ReadReturns(pkg.Items{goalWakeItem("item-1", "producer-1", "Goal G")}, nil)
			flushBatch(newJob(pkg.WithManagerWakeGoalScope(scope)))
			Expect(carrier.sessions()).To(Equal([]string{"goal-mgr-1"}))

			// Negative control: the same owner, not live, is typed nowhere —
			// adding it must never wake a dead goal owner.
			carrier = newWakeRecordingCarrier()
			live["goal-mgr-1"] = false
			store.ReadReturns(pkg.Items{goalWakeItem("item-1", "producer-1", "Goal G")}, nil)
			flushBatch(newJob(pkg.WithManagerWakeGoalScope(scope)))
			Expect(carrier.recorded()).To(BeEmpty())
		},
	)

	It(
		"TestCrossVaultSpawnerStillReachesTheFleetManager — a manager in another vault does not suppress the Fleet Manager",
		func() {
			// ⚠️ The bot's round-2 finding. The own-worker branch confers ownership
			// only when the spawner is live AND both sessions sit in one vault; a
			// cross-vault manager deliberately falls through to the unowned
			// routing. A guard that omitted the vault check would answer "owned
			// elsewhere" for a card the own-worker branch declined, and the card
			// would be woken to NOBODY — the class this change exists to remove.
			fleet := &stubFleetRegistry{registrations: []pkg.FleetManagerRegistration{
				{SessionID: "fleet-1", ResolvedAt: "2026-11-21T10:00:00+01:00"},
			}}
			live["mgr-1"] = true
			live["fleet-1"] = true
			ledger.ListReturns(pkg.SessionLedgerEntries{
				ledgerRowInVault(
					"mgr-1", "manager", "", "/Users/x/vaults/private-personal",
				),
				ledgerRowInVault(
					"w-cross", "agent", "mgr-1", "/Users/x/vaults/seibert-brogrammers",
				),
			}, nil)
			store.ReadReturns(pkg.Items{wakeItem("item-cross", "w-cross")}, nil)
			flushBatch(newJob(
				pkg.WithManagerWakeGoalScope(&stubGoalScope{noTask: true}),
				pkg.WithManagerWakeFleetRegistry(fleet),
			))
			Expect(carrier.sessions()).To(Equal([]string{"fleet-1"}))
		},
	)

	It("TestExpiredItemNeverWakes — the population read drops an expired item", func() {
		oneManager()
		// The store's own Read already excludes the expired card, so the job
		// receives only the live one: it adds no second expiry check, and an
		// expired item therefore never reaches the wake computation.
		expired := wakeItem("item-expired", "w-1")
		expiredAt := libtime.DateTime(now.Add(-stdtime.Hour))
		expired.ExpiresAt = &expiredAt
		store.ReadReturns(pkg.Items{wakeItem("item-live", "w-1")}, nil)

		flushBatch(newJob())
		Expect(carrier.recorded()).To(HaveLen(1))
		Expect(carrier.recorded()[0].item).To(Equal("item-live"))
		Expect(carrier.recorded()[0].item).NotTo(Equal(string(expired.ItemID)))
	})

	It("TestFailOpenOnErrorMalformedDeadline — every read failure emits nothing", func() {
		oneManager()
		items := pkg.Items{wakeItem("item-1", "w-1")}
		store.ReadReturns(items, nil)
		job := newJob()

		store.ReadReturns(nil, errors.New("store is down"))
		Expect(job.WakeOnce(context.Background())).NotTo(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())

		store.ReadReturns(nil, context.DeadlineExceeded)
		Expect(job.WakeOnce(context.Background())).NotTo(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())

		store.ReadReturns(items, nil)
		ledger.ListReturns(nil, errors.New("malformed ledger row"))
		Expect(job.WakeOnce(context.Background())).NotTo(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())

		ledger.ListReturns(nil, context.DeadlineExceeded)
		Expect(job.WakeOnce(context.Background())).NotTo(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())

		// Positive control: the next healthy pass wakes normally, once its
		// batch window closes.
		oneManager()
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
	})

	It("TestWakeTypedIntoManagerPane — the wake is one plain line into the pane", func() {
		oneManager()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
		job := newJob()

		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
		Expect(carrier.recorded()[0].session).To(Equal("mgr-1"))
		Expect(carrier.recorded()[0].text).
			To(Equal(`attention gate: item-1 target="operator" class="unknown": gate item-1`))
		Expect(carrier.recorded()[0].bare).To(BeTrue())
	})

	It("TestWakeNoPaneParks — a no-pane or refused manager is parked, not retried", func() {
		oneManager()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)

		carrier.setVerdict(pkg.DeliveryNoPane)
		job := newJob()
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
		// Parked: the next pass does not retry.
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))

		// A refuse verdict parks the same way.
		carrier = newWakeRecordingCarrier()
		carrier.setVerdict(pkg.DeliveryRefuse)
		refusing := newJob()
		Expect(refusing.WakeOnce(context.Background())).To(Succeed())
		advance(pkg.ManagerWakeBatchWindow)
		Expect(refusing.WakeOnce(context.Background())).To(Succeed())
		Expect(refusing.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))

		// The park clears on liveness, exactly as a delivery park does; the card
		// kept its place in the buffer, so it is typed on the next live pass.
		live["mgr-1"] = false
		Expect(refusing.WakeOnce(context.Background())).To(Succeed())
		live["mgr-1"] = true
		carrier.setVerdict(pkg.DeliveryOK)
		Expect(refusing.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(2))
	})

	It(
		"TestWakeBoundedByManagerWakeInterval — a tick runs a pass, a change short-circuits it",
		func() {
			Expect(pkg.ManagerWakeInterval).To(Equal(10 * stdtime.Second))
			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				_ = newJob(pkg.WithManagerWakeInterval(5 * stdtime.Millisecond)).Run(ctx)
			}()
			Eventually(store.ReadCallCount).Should(BeNumerically(">=", 2))
			// The injected clock never advances, so the batch window never closes and
			// an unchanged store types nothing however many ticks pass.
			Consistently(func() int { return len(carrier.recorded()) }, 50*stdtime.Millisecond).
				Should(Equal(0))
			cancel()
			Eventually(done).Should(BeClosed())

			// A notifier signal runs a pass without advancing the clock, long before
			// the tick could.
			store.ReadCalls(func(context.Context) (pkg.Items, error) {
				return pkg.Items{wakeItem("item-1", "w-1")}, nil
			})
			changes := make(chan struct{}, 1)
			notifier.SubscribeReturns(changes, func() {})
			before := store.ReadCallCount()
			signalledCtx, signalledCancel := context.WithCancel(context.Background())
			signalledDone := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(signalledDone)
				_ = newJob(pkg.WithManagerWakeInterval(stdtime.Hour)).Run(signalledCtx)
			}()
			Consistently(store.ReadCallCount, 50*stdtime.Millisecond).Should(Equal(before))
			changes <- struct{}{}
			Eventually(store.ReadCallCount).Should(Equal(before + 1))
			Expect(now).To(Equal(stdtime.Date(2026, 11, 18, 12, 0, 0, 0, stdtime.UTC)))
			signalledCancel()
			Eventually(signalledDone).Should(BeClosed())
		},
	)

	It("TestChangeSignalsWithinTheFloorCoalesceToOnePass", func() {
		oneManager()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
		changes := make(chan struct{}, 1)
		notifier.SubscribeReturns(changes, func() {})

		runCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			_ = newJob(
				pkg.WithManagerWakeInterval(stdtime.Hour),
				pkg.WithManagerWakeMinPassInterval(300*stdtime.Millisecond),
			).Run(runCtx)
		}()
		Eventually(notifier.SubscribeCallCount).Should(Equal(1))
		changes <- struct{}{}
		Eventually(store.ReadCallCount).Should(Equal(1))

		// A burst of signals inside the floor runs no extra pass immediately.
		changes <- struct{}{}
		changes <- struct{}{}
		Consistently(store.ReadCallCount, 150*stdtime.Millisecond).Should(Equal(1))

		// The deferred pass runs once the floor has passed.
		Eventually(store.ReadCallCount, 1500*stdtime.Millisecond).Should(BeNumerically(">=", 2))
		cancel()
		Eventually(done).Should(BeClosed())
	})

	It("TestChangeSignalAfterFloorDisarmsTheDeferredTimer", func() {
		oneManager()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
		changes := make(chan struct{}, 1)
		notifier.SubscribeReturns(changes, func() {})

		runCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			_ = newJob(
				pkg.WithManagerWakeInterval(stdtime.Hour),
				pkg.WithManagerWakeMinPassInterval(300*stdtime.Millisecond),
			).Run(runCtx)
		}()
		Eventually(notifier.SubscribeCallCount).Should(Equal(1))

		// Signal 1 runs a pass immediately.
		changes <- struct{}{}
		Eventually(store.ReadCallCount).Should(Equal(1))

		// Signal 2 inside the floor arms the deferred timer.
		changes <- struct{}{}
		Consistently(store.ReadCallCount, 120*stdtime.Millisecond).Should(Equal(1))

		// Signal 3 after the floor runs a pass now and must disarm the pending
		// deferred timer: a superseded timer firing would be a duplicate pass.
		advance(400 * stdtime.Millisecond)
		changes <- struct{}{}
		Eventually(store.ReadCallCount).Should(Equal(2))
		Consistently(store.ReadCallCount, 450*stdtime.Millisecond).Should(Equal(2),
			"the superseded deferred timer must not fire a duplicate pass")

		// Signal 4 inside the floor arms a fresh deferred pass: deferredC was
		// disarmed, not left stale, so the deferred wake still runs.
		changes <- struct{}{}
		Eventually(store.ReadCallCount, 1500*stdtime.Millisecond).Should(Equal(3))
		cancel()
		Eventually(done).Should(BeClosed())
	})

	It("TestRestartReTypesOnce — a fresh process re-types the kept set once", func() {
		oneManager()
		store.ReadReturns(pkg.Items{
			wakeItem("item-1", "w-1"),
			wakeItem("item-2", "w-1"),
			wakeItem("item-3", "w-1"),
		}, nil)
		job := newJob()

		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-1"))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-2"))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-3"))
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
	})

	It("TestWakeWritesEmissionRecord — every batched line appends one emission", func() {
		oneManager()
		// Distinct creation stamps: the emission must carry each card's own, so a
		// reader can name the incarnation and not just the (reusable) id.
		itemA := wakeItem("item-1", "w-1")
		itemA.CreatedAt = libtime.NewDateTime(2026, stdtime.December, 8, 10, 0, 0, 0, stdtime.UTC)
		itemB := wakeItem("item-2", "w-1")
		itemB.CreatedAt = libtime.NewDateTime(2026, stdtime.December, 8, 11, 0, 0, 0, stdtime.UTC)
		store.ReadReturns(pkg.Items{itemA, itemB}, nil)
		job := newJob()

		Expect(job.WakeOnce(context.Background())).To(Succeed())
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
		// ONE emission for the ONE delivery, naming every card it carried.
		Expect(sink.records).To(HaveLen(1))
		Expect(sink.records[0]).To(Equal(pkg.ManagerWakeEmission{
			ManagerSession: "mgr-1",
			Carrier:        pkg.WakeCarrierTypedLine,
			EmittedAt:      libtime.DateTime(now),
			ItemIDs:        []pkg.ItemID{"item-1", "item-2"},
			ItemCreatedAt:  []libtime.DateTime{itemA.CreatedAt, itemB.CreatedAt},
		}))
	})

	It(
		"TestBatchDeferredDeliveryBacksOff — a busy pane is re-probed once per window, not per pass",
		func() {
			oneManager()
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
			job := newJob()

			carrier.setVerdict(pkg.DeliveryRetry)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			advance(stdtime.Second)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			// The quiet pass tried and was deferred; the batch keeps its cards.
			Expect(carrier.recorded()).To(HaveLen(1))

			// The deferral restarted the batch's clock, so the next pass does not probe
			// the pane again.
			advance(stdtime.Second)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(1))

			// Once the window has elapsed it is retried, and this time it lands.
			carrier.setVerdict(pkg.DeliveryOK)
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(2))
			Expect(carrier.recorded()[1].text).To(ContainSubstring("item-1"))
		},
	)

	It("TestBatchFlushesOnTheFirstQuietPass — a lone card pays one pass, never the window", func() {
		oneManager()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
		job := newJob()

		// The pass that buffers the card types nothing: the card may be the first
		// of a burst.
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())

		// The next pass sees no new card, so the producer has stopped raising and
		// the line is typed — one tick, not the whole window.
		advance(stdtime.Second)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-1"))
	})

	It(
		"TestBatchWindowCapsAGrowingBatch — a batch that never goes quiet is still typed at the window",
		func() {
			oneManager()
			names := []string{"item-0", "item-1", "item-2", "item-3", "item-4", "item-5", "item-6"}
			items := make(pkg.Items, 0, len(names))
			job := newJob()

			// A card on every pass keeps the batch from ever being quiet, so only the
			// window can close it.
			for i, name := range names {
				items = append(items, wakeItem(name, "w-1"))
				store.ReadReturns(items, nil)
				Expect(job.WakeOnce(context.Background())).To(Succeed())
				if i < len(names)-1 {
					advance(stdtime.Second)
				}
			}

			// Exactly one line, carrying the cards that had accumulated when the window
			// elapsed; the card raised after that opened a fresh batch.
			Expect(carrier.recorded()).To(HaveLen(1))
			Expect(carrier.recorded()[0].text).To(ContainSubstring("item-0"))
			Expect(carrier.recorded()[0].text).To(ContainSubstring("item-5"))
		},
	)

	It("TestBatchJoinsLaterArrival — the window runs from the first card", func() {
		oneManager()
		store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
		job := newJob()

		Expect(job.WakeOnce(context.Background())).To(Succeed())
		advance(pkg.ManagerWakeBatchWindow / 2)
		store.ReadReturns(pkg.Items{
			wakeItem("item-1", "w-1"),
			wakeItem("item-2", "w-1"),
		}, nil)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(BeEmpty())

		// One full window after the FIRST card, both ride one line.
		advance(pkg.ManagerWakeBatchWindow / 2)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(1))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-1"))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-2"))
	})

	It("TestBatchSeparatesProducerSessions — one delivery per producer session", func() {
		live["mgr-1"] = true
		ledger.ListReturns(pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("w-1", "agent", "mgr-1"),
			ledgerRow("w-2", "agent", "mgr-1"),
		}, nil)
		store.ReadReturns(pkg.Items{
			wakeItem("item-a", "w-1"),
			wakeItem("item-b", "w-2"),
		}, nil)
		job := newJob()

		Expect(job.WakeOnce(context.Background())).To(Succeed())
		advance(pkg.ManagerWakeBatchWindow)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(carrier.recorded()).To(HaveLen(2))
		Expect(carrier.recorded()[0].text).To(ContainSubstring("item-a"))
		Expect(carrier.recorded()[0].text).NotTo(ContainSubstring("item-b"))
		Expect(carrier.recorded()[1].text).To(ContainSubstring("item-b"))
		Expect(carrier.recorded()[1].text).NotTo(ContainSubstring("item-a"))
		Expect(sink.records).To(HaveLen(2))
	})

	It(
		"TestBatchSkipsCardAnsweredBeforeFlush — a card gone before the window needs no wake",
		func() {
			oneManager()
			store.ReadReturns(pkg.Items{
				wakeItem("item-1", "w-1"),
				wakeItem("item-2", "w-1"),
			}, nil)
			job := newJob()

			Expect(job.WakeOnce(context.Background())).To(Succeed())
			// item-2 is answered inside the window: it leaves the kept set.
			store.ReadReturns(pkg.Items{wakeItem("item-1", "w-1")}, nil)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			advance(pkg.ManagerWakeBatchWindow)
			Expect(job.WakeOnce(context.Background())).To(Succeed())
			Expect(carrier.recorded()).To(HaveLen(1))
			Expect(carrier.recorded()[0].text).To(ContainSubstring("item-1"))
			Expect(carrier.recorded()[0].text).NotTo(ContainSubstring("item-2"))
		},
	)
})

// stubGoalScope is the vault's answer, scripted. It exists so a spec can pin the
// three outcomes the exclusion must distinguish: foreign, mine, and could-not-answer.
type stubGoalScope struct {
	// subjects scripts Subject per session id: the goal (and optionally the
	// topic) the session's work structurally belongs to.
	subjects map[string]stubSubject
	// noTask scripts SessionResolved. It no longer feeds ownership — the walk
	// falls to the fleet when nothing names a subject — but the interface still
	// carries the method.
	noTask bool
	// goalOwner scripts GoalOwner per session id.
	goalOwner map[string]string
}

// stubSubject is one session's scripted structural subject.
type stubSubject struct {
	goal  string
	topic string
	ok    bool
}

func (s *stubGoalScope) Subject(session string) (string, string, bool) {
	if v, ok := s.subjects[session]; ok {
		return v.goal, v.topic, v.ok
	}
	return "", "", false
}

// Foreign is retained to satisfy the interface. Ownership is resolved through
// Subject now, so no spec scripts it.
func (s *stubGoalScope) Foreign(_, _ string) (string, bool, bool) {
	return "", false, false
}

// TopicOf is unused by the wake job; the escalation specs script their own.
func (s *stubGoalScope) TopicOf(_ string) (string, bool) { return "", false }

// defaultSubjects gives each seeded MANAGER session a goal subject, and leaves
// every worker unresolved — exactly the production shape, where a worker's
// ownership comes from the spawn edge up to its manager's page and the manager
// owns its own goal.
var defaultSubjects = map[string]stubSubject{
	"mgr-1":     {goal: "Goal mgr-1", ok: true},
	"mgr-2":     {goal: "Goal mgr-2", ok: true},
	"mgr-goal":  {goal: "Goal mgr-goal", ok: true},
	"mgr-spawn": {goal: "Goal mgr-spawn", ok: true},
	"fleet-1":   {goal: "Goal fleet-1", ok: true},
}

func (s *stubGoalScope) GoalOwner(session string) (string, bool) {
	if owner, ok := s.goalOwner[session]; ok {
		return owner, true
	}
	return "", false
}

// SessionResolved separates the cron class (no task row) from a real task that
// merely declares no goal. The zero stub answers TRUE, so a spec must opt IN to
// the unowned class rather than land in it by accident.
func (s *stubGoalScope) SessionResolved(_ string) bool {
	return !s.noTask
}

// stubFleetRegistry is the Fleet Manager registration list, scripted.
type stubFleetRegistry struct {
	registrations []pkg.FleetManagerRegistration
}

func (s *stubFleetRegistry) Registrations(_ context.Context) []pkg.FleetManagerRegistration {
	return s.registrations
}

// recordingTranscriptSource records the open-item set the pass hands it, plus
// how many times it was asked and for which sessions.
//
// ⚠️ `calls` is a regression guard, not bookkeeping: `GateStates` re-reads the
// registry and re-globs the whole transcript tree on every call, so the job must
// ask it ONCE per pass and project the answer onto each manager. Asking it per
// manager is the latency defect this seam exists to catch.
type recordingTranscriptSource struct {
	seen       map[string]struct{}
	calls      int
	sessionIDs []string
}

func (r *recordingTranscriptSource) GateStates(
	_ context.Context,
	sessionIDs []string,
	openItems map[string]struct{},
	_ map[string]struct{},
) (pkg.ManagerGateStates, error) {
	r.calls++
	r.seen = openItems
	r.sessionIDs = sessionIDs
	states := make(pkg.ManagerGateStates, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		states = append(states, pkg.ManagerGateState{SessionID: sessionID, Label: sessionID})
	}
	return states, nil
}

// stubGateTracker accepts every pass and emits nothing.
type stubGateTracker struct{}

func (s *stubGateTracker) Observe(
	_ context.Context,
	_ pkg.ManagerGateObserveInput,
) (pkg.ManagerGateOutcome, error) {
	return pkg.ManagerGateOutcome{}, nil
}

var _ = Describe("manager wake transcript source wiring", func() {
	It("OpenItemSetReachesTheTranscriptSource", func() {
		store := &mocks.AttentionStore{}
		ledger := &mocks.SessionLedgerStore{}
		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		notifier := &mocks.AttentionChangeNotifier{}
		notifier.SubscribeReturns(make(chan struct{}), func() {})
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(stdtime.Date(2026, 11, 18, 12, 0, 0, 0, stdtime.UTC))
		})
		store.IsSessionLiveReturns(true)
		ledger.ListReturns(pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("w-1", "agent", "mgr-1"),
		}, nil)
		store.ReadReturns(pkg.Items{
			{ItemID: "i1", ProducerID: "w-1", LivenessRef: "session:w-1", State: pkg.OpenState},
			{ItemID: "i2", State: pkg.OpenState},
		}, nil)

		source := &recordingTranscriptSource{}
		job := pkg.NewManagerWakeJob(
			store, ledger, provenance, newWakeRecordingCarrier(), notifier, clock,
			&recordingEmissionSink{},
			pkg.WithManagerWakeTranscriptSource(source, &stubGateTracker{}),
		)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(source.seen).To(HaveKey("w-1"))
		Expect(source.seen).NotTo(HaveKey(""))
	})

	// ⚠️ One call per pass, covering every manager's tracked sessions. The source
	// re-reads the registry and re-globs the transcript tree on each call, so a
	// per-manager call is managers × whole-tree-glob for one answer — the latency
	// defect measured 2026-12-11 at 112–135 ms per manager on a flat curve.
	It("GateStatesIsAskedOncePerPassForEveryManager", func() {
		store := &mocks.AttentionStore{}
		ledger := &mocks.SessionLedgerStore{}
		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		notifier := &mocks.AttentionChangeNotifier{}
		notifier.SubscribeReturns(make(chan struct{}), func() {})
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(stdtime.Date(2026, 11, 18, 12, 0, 0, 0, stdtime.UTC))
		})
		store.IsSessionLiveReturns(true)
		ledger.ListReturns(pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("w-1", "agent", "mgr-1"),
			ledgerRow("mgr-2", "manager", ""),
			ledgerRow("w-2", "agent", "mgr-2"),
		}, nil)
		store.ReadReturns(pkg.Items{}, nil)

		source := &recordingTranscriptSource{}
		job := pkg.NewManagerWakeJob(
			store, ledger, provenance, newWakeRecordingCarrier(), notifier, clock,
			&recordingEmissionSink{},
			pkg.WithManagerWakeTranscriptSource(source, &stubGateTracker{}),
		)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(source.calls).To(Equal(1))
		Expect(source.sessionIDs).To(ConsistOf("mgr-1", "w-1", "mgr-2", "w-2"))
	})
})

// openItemStateSource computes a tracked session's gate decision FROM the open
// set the pass hands it: gated when the session holds an open item, cleared
// otherwise. It is the seam the two arms exercise — the store item reaching the
// source as `openItems` is what must change the typed line.
type openItemStateSource struct {
	seen map[string]struct{}
}

func (s *openItemStateSource) GateStates(
	_ context.Context,
	sessionIDs []string,
	openItems map[string]struct{},
	_ map[string]struct{},
) (pkg.ManagerGateStates, error) {
	s.seen = openItems
	states := make(pkg.ManagerGateStates, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		state := pkg.ManagerGateState{SessionID: id, Label: id, Decision: pkg.ManagerGateCleared}
		if _, open := openItems[id]; open {
			state.Decision = pkg.ManagerGateGated
			state.Reason = "store:open-item"
		}
		states = append(states, state)
	}
	return states, nil
}

// clearedOnlyTracker is the real tracker's CLEARED-only-on-Cleared rule reduced
// to the emit seam these arms exercise: it emits a CLEARED record for a cleared
// state and nothing for a gated one. The real tracker's multi-pass stability and
// persistence are covered by its own specs.
type clearedOnlyTracker struct{}

func (t *clearedOnlyTracker) Observe(
	_ context.Context,
	in pkg.ManagerGateObserveInput,
) (pkg.ManagerGateOutcome, error) {
	records := make([]pkg.ManagerGateRecord, 0, len(in.States))
	for _, state := range in.States {
		if state.Decision != pkg.ManagerGateCleared {
			continue
		}
		records = append(records, pkg.ManagerGateRecord{
			Kind:    pkg.ManagerGateRecordCleared,
			Session: state.SessionID,
			Label:   state.Label,
			Detail:  "left the gated set",
		})
	}
	return pkg.ManagerGateOutcome{Records: records}, nil
}

// hasClearedLine reports whether any recorded call typed the cleared line for
// the given manager.
func hasClearedLine(calls []wakeCall, manager string) bool {
	const prefix = "attention cleared: "
	for _, call := range calls {
		if call.session == manager && len(call.text) >= len(prefix) &&
			call.text[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

var _ = Describe("GateArmsOpenItemSuppressesClear", func() {
	var (
		store      *mocks.AttentionStore
		ledger     *mocks.SessionLedgerStore
		provenance *mocks.ProvenanceResolver
		notifier   *mocks.AttentionChangeNotifier
		carrier    *wakeRecordingCarrier
		source     *openItemStateSource
		job        pkg.ManagerWakeJob
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		ledger = &mocks.SessionLedgerStore{}
		provenance = &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		notifier = &mocks.AttentionChangeNotifier{}
		notifier.SubscribeReturns(make(chan struct{}), func() {})
		carrier = newWakeRecordingCarrier()
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(stdtime.Date(2026, 11, 18, 12, 0, 0, 0, stdtime.UTC))
		})
		store.IsSessionLiveReturns(true)
		ledger.ListReturns(pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("w-1", "agent", "mgr-1"),
		}, nil)
		source = &openItemStateSource{}
		job = pkg.NewManagerWakeJob(
			store, ledger, provenance, carrier, notifier, clock,
			&recordingEmissionSink{},
			pkg.WithManagerWakeTranscriptSource(source, &clearedOnlyTracker{}),
		)
	})

	It("types the cleared line for a parked session holding no open item", func() {
		store.ReadReturns(pkg.Items{}, nil)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(hasClearedLine(carrier.recorded(), "mgr-1")).To(BeTrue())
	})

	It("types no cleared line for a parked session holding an open item", func() {
		store.ReadReturns(pkg.Items{
			{ItemID: "i1", ProducerID: "w-1", LivenessRef: "session:w-1", State: pkg.OpenState},
		}, nil)
		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(source.seen).To(HaveKey("w-1"))
		Expect(hasClearedLine(carrier.recorded(), "mgr-1")).To(BeFalse())
	})
})
