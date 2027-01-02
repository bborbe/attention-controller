// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"strings"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/windows"
)

// scriptedGoalScope is the vault's structural answer, scripted per session.
type scriptedGoalScope struct {
	subjects map[string]scriptedSubject
	// topics maps a goal to the topic page that declares it, for the escalation
	// chain's goal → topic hop.
	topics map[string]string
}

type scriptedSubject struct {
	goal  string
	topic string
	ok    bool
}

func (s *scriptedGoalScope) Subject(session string) (string, string, bool) {
	if v, ok := s.subjects[session]; ok {
		return v.goal, v.topic, v.ok
	}
	return "", "", false
}

func (s *scriptedGoalScope) Foreign(_, _ string) (string, bool, bool) {
	return "", false, false
}

func (s *scriptedGoalScope) SessionResolved(_ string) bool { return true }

func (s *scriptedGoalScope) GoalOwner(_ string) (string, bool) { return "", false }

func (s *scriptedGoalScope) TopicOf(goal string) (string, bool) {
	topic, ok := s.topics[goal]
	return topic, ok
}

// fakeOwnerTier is the store-side resolver, scripted per session.
type fakeOwnerTier struct {
	targets map[string]pkg.Target
}

func (f fakeOwnerTier) OwnerTier(_ context.Context, session string) (pkg.Target, bool) {
	target, ok := f.targets[session]
	if !ok {
		return pkg.OperatorTarget, false
	}
	return target, true
}

var _ = Describe("OwnerTier", func() {
	var (
		ctx    context.Context
		ledger *mocks.SessionLedgerStore
		scope  *scriptedGoalScope
		tiers  pkg.OwnerTier
	)

	BeforeEach(func() {
		ctx = context.Background()
		ledger = &mocks.SessionLedgerStore{}
		scope = &scriptedGoalScope{subjects: map[string]scriptedSubject{}}
	})

	build := func(records pkg.SessionRecordStore) {
		tiers = pkg.NewOwnerTier(ledger, scope, records)
	}

	It("returns the goal for a spawned worker", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "mgr-1", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "mgr-1"},
		}, nil)
		scope.subjects["w-1"] = scriptedSubject{goal: "Fix the Board", ok: true}
		build(sessionRecordStoreWith(
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "goal:Fix the Board"),
		))

		target, ok := tiers.OwnerTier(ctx, "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("goal:Fix the Board")))
	})

	It("returns the topic for a goal-less task", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "topic-mgr", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "topic-mgr"},
		}, nil)
		scope.subjects["topic-mgr"] = scriptedSubject{topic: "Attention Board", ok: true}
		build(sessionRecordStoreWith(
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "topic:Attention Board"),
		))

		target, ok := tiers.OwnerTier(ctx, "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("topic:Attention Board")))
	})

	It("returns the producing task's goal when the record owner is a topic", func() {
		// Ownership resolves from the LIVENESS ref, which here names the topic
		// manager; the producer is the worker that raised the card, and its task
		// declares a goal. A topic manager cannot answer a card targeted at its
		// own topic, so the producing task's goal wins.
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "topic-mgr", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "topic-mgr"},
		}, nil)
		scope.subjects["topic-mgr"] = scriptedSubject{topic: "Attention Board", ok: true}
		scope.subjects["w-1"] = scriptedSubject{
			goal:  "Fix the Board",
			topic: "Attention Board",
			ok:    true,
		}
		build(sessionRecordStoreWith(
			sessionRecord("topic-mgr", pkg.ManagerSessionRecordRole, "topic:Attention Board"),
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "goal:Fix the Board"),
		))

		aware, isAware := tiers.(pkg.ProducerAwareOwnerTier)
		Expect(
			isAware,
		).To(BeTrue(), "the concrete owner tier must implement ProducerAwareOwnerTier")
		target, ok := aware.OwnerTierFor(ctx, "topic-mgr", "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("goal:Fix the Board")))
	})

	It("keeps the topic when the producing task declares no goal", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "topic-mgr", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "topic-mgr"},
		}, nil)
		scope.subjects["topic-mgr"] = scriptedSubject{topic: "Attention Board", ok: true}
		build(sessionRecordStoreWith(
			sessionRecord("topic-mgr", pkg.ManagerSessionRecordRole, "topic:Attention Board"),
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "topic:Attention Board"),
		))

		aware, isAware := tiers.(pkg.ProducerAwareOwnerTier)
		Expect(
			isAware,
		).To(BeTrue(), "the concrete owner tier must implement ProducerAwareOwnerTier")
		target, ok := aware.OwnerTierFor(ctx, "topic-mgr", "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("topic:Attention Board")))
	})

	It("returns the fleet for an unowned session", func() {
		// No task, no subject, no spawner: the fleet owns it.
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
		build(sessionRecordStoreWith(
			sessionRecord("exit-observer-keeper", pkg.WorkerSessionRecordRole, "fleet"),
		))

		target, ok := tiers.OwnerTier(ctx, "exit-observer-keeper")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.FleetTarget))
	})

	It("returns the fleet for a producer with no session", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
		build(sessionRecordStoreWith())

		// "No session" is not "no producer": a cron job, a dark-factory run and a
		// k8s agent all have a producer and no session, and they are unowned work
		// — the fleet's, not the operator's.
		target, ok := tiers.OwnerTier(ctx, "")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.FleetTarget))
	})

	It("resolves the producer's goal when the ledger read fails", func() {
		// ⚠️ A ledger read failure must not make an answerable card terminal. The
		// session record is still readable and names the goal.
		ledger.ListReturns(nil, errors.New("bbolt: timeout"))
		scope.subjects["w-1"] = scriptedSubject{goal: "Fix the Board", ok: true}
		build(sessionRecordStoreWith(
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "goal:Fix the Board"),
		))

		target, ok := tiers.OwnerTier(ctx, "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("goal:Fix the Board")))
	})

	It("falls back to the fleet when the ledger read fails and nothing resolves", func() {
		ledger.ListReturns(nil, errors.New("bbolt: timeout"))
		build(sessionRecordStoreWith(
			sessionRecord("exit-observer-keeper", pkg.WorkerSessionRecordRole, "fleet"),
		))

		target, ok := tiers.OwnerTier(ctx, "exit-observer-keeper")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.FleetTarget))
	})

	It("returns the operator for nothing", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "w-1", Role: "agent"},
		}, nil)
		// A vault-less host cannot resolve any structural fact, so the answer is
		// the operator's — never nobody's.
		tiers = pkg.NewOwnerTier(ledger, nil, nil)

		target, ok := tiers.OwnerTier(ctx, "w-1")
		Expect(ok).To(BeFalse())
		Expect(target.IsOperator()).To(BeTrue())
	})
})

var _ = Describe("Push computes target and escalate_at", func() {
	var (
		ctx     context.Context
		db      libboltkv.DB
		now     libtime.DateTime
		request pkg.PushRequest
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })

		now = libtime.NewCurrentDateTime().Now()
		request = pkg.PushRequest{
			ProducerID:      "w-1",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:w-1",
			DedupKey:        "gate-1",
			InterruptClass:  "pick",
			Payload:         "which file should the batch write to?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		}
	})

	build := func(tier pkg.OwnerTier) pkg.AttentionStore {
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			&mocks.SessionLivenessChecker{},
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(tier),
		)
	}

	It("targets the operator and leaves escalate_at absent for operator_only", func() {
		store := build(fakeOwnerTier{targets: map[string]pkg.Target{
			"w-1": pkg.Target("goal:Some Goal"),
		}})
		request.OperatorOnly = true

		item, err := store.Push(ctx, request)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.EscalateAt).To(BeNil())
	})

	It("targets the owner and seeds escalate_at from its tier", func() {
		store := build(fakeOwnerTier{targets: map[string]pkg.Target{
			"w-1": pkg.Target("goal:Some Goal"),
		}})

		item, err := store.Push(ctx, request)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(item.EscalateAt).ToNot(BeNil())
		Expect(item.EscalateAt.Time()).To(Equal(now.Time().Add(pkg.GoalTierWindow)))
	})

	It("uses each tier's own window and leaves the operator terminal", func() {
		goalAfter, goalEscalates := pkg.Target("goal:G").EscalateAfter()
		Expect(goalEscalates).To(BeTrue())
		Expect(goalAfter).To(Equal(libtime.Duration(pkg.GoalTierWindow)))

		topicAfter, topicEscalates := pkg.Target("topic:T").EscalateAfter()
		Expect(topicEscalates).To(BeTrue())
		Expect(topicAfter).To(Equal(libtime.Duration(pkg.TopicTierWindow)))

		fleetAfter, fleetEscalates := pkg.FleetTarget.EscalateAfter()
		Expect(fleetEscalates).To(BeTrue())
		Expect(fleetAfter).To(Equal(libtime.Duration(pkg.FleetTierWindow)))

		_, escalates := pkg.OperatorTarget.EscalateAfter()
		Expect(escalates).To(BeFalse())

		// The table is the operator's own numbers, not the manager round's median.
		// ⚠️ Asserted against the DEFINITION, never a literal: a test that hardcodes
		// both sides passes on the pre-fix tree and proves nothing.
		Expect(pkg.GoalTierWindow).To(Equal(windows.Default.Goal()))
		Expect(pkg.TopicTierWindow).To(Equal(windows.Default.Topic()))
		Expect(pkg.FleetTierWindow).To(Equal(windows.Default.Fleet()))
	})

	It("keeps a manager-targeted item open and targeted across a store restart", func() {
		// ⚠️ No book holds this card: the target and the open state live on the
		// item, so a second store over the same database — what a process
		// restart leaves behind — reads it back exactly as it was written.
		store := build(fakeOwnerTier{targets: map[string]pkg.Target{
			"w-1": pkg.Target("goal:Some Goal"),
		}})
		pushed, err := store.Push(ctx, request)
		Expect(err).To(BeNil())

		restarted := build(fakeOwnerTier{targets: map[string]pkg.Target{
			"w-1": pkg.Target("goal:Some Goal"),
		}})
		items, err := restarted.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(1))
		Expect(items[0].ItemID).To(Equal(pushed.ItemID))
		Expect(items[0].State).To(Equal(pkg.OpenState))
		Expect(items[0].Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(items[0].EscalateAt).ToNot(BeNil())
	})
})

// managerScope is the vault for the own-tier specs: `stubGoalScope` answers the
// structural subject, and `IsManagerOf` answers whether the session IS the
// tier's manager — the distinction the lift needs. `unknown` makes the scope
// answer "the page could not be read", which the lift must treat as a lift.
type managerScope struct {
	*stubGoalScope
	managers map[string][]pkg.Target
	topics   map[string]string
	unknown  map[string]bool
}

func (s *managerScope) IsManagerOf(session string, target pkg.Target) (bool, bool) {
	if s.unknown[session] {
		return false, false
	}
	for _, candidate := range s.managers[session] {
		if candidate == target {
			return true, true
		}
	}
	return false, true
}

func (s *managerScope) TopicOf(goal string) (string, bool) {
	topic, ok := s.topics[goal]
	return topic, ok
}

// fleetRegistry is the Fleet Manager registration list, scripted.
type fleetRegistry struct{ sessions []string }

func (f fleetRegistry) Registrations(context.Context) []pkg.FleetManagerRegistration {
	out := make([]pkg.FleetManagerRegistration, 0, len(f.sessions))
	for _, id := range f.sessions {
		out = append(out, pkg.FleetManagerRegistration{SessionID: id})
	}
	return out
}

// The own-tier defect: a card produced BY a manager must never be stored on that
// manager's own tier — nobody can answer it there, and the wake pass drops a
// card for the session that produced it (`wakePass.keeps`). The store's
// structural resolution returns the producer's OWN subject, so the lift has to
// happen on the push path.
var _ = Describe("Push lifts a manager's own card off its own tier", func() {
	var (
		ctx context.Context
		db  libboltkv.DB
		now libtime.DateTime
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		now = libtime.NewCurrentDateTime().Now()
	})

	build := func(
		entries pkg.SessionLedgerEntries,
		scope pkg.GoalScope,
		_ pkg.FleetManagerRegistry,
		records pkg.SessionRecordStore,
	) pkg.AttentionStore {
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		ledger := &mocks.SessionLedgerStore{}
		ledger.ListReturns(entries, nil)
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			&mocks.SessionLivenessChecker{},
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(pkg.NewOwnerTier(ledger, scope, records)),
			// ⚠️ A permission card reaches its structural owner only on a
			// manager-tier verdict; without this the store sends it to the
			// operator and every lift below asserts nothing.
			pkg.WithPermissionTier(managerTier()),
		)
	}

	// push is a PERMISSION gate: `operatorTier()` returns true for approve, so an
	// approve push targets the operator before ownership is consulted and the
	// routing specs would assert nothing.
	push := func(producer string, kind pkg.ProducerKind, dedup string) pkg.PushRequest {
		return pkg.PushRequest{
			ProducerID:      pkg.ProducerID(producer),
			ProducerKind:    kind,
			LivenessRef:     pkg.LivenessRef("session:" + producer),
			DedupKey:        pkg.DedupKey(dedup),
			InterruptClass:  "permission",
			Payload:         "which file should the batch write to?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		}
	}

	It("lifts a goal manager's card to its declaring topic", func() {
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"goal-mgr": {goal: "G", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T"},
		}
		store := build(
			pkg.SessionLedgerEntries{{SessionID: "goal-mgr", Role: "manager"}},
			scope,
			nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
			),
		)

		item, err := store.Push(ctx, push("goal-mgr", pkg.SessionProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("topic:T")),
			"a goal manager's own card must not land on its own goal tier")
		Expect(item.EscalateAt).ToNot(BeNil())
		Expect(item.EscalateAt.Time()).To(Equal(now.Time().Add(pkg.TopicTierWindow)))
	})

	It("lifts a goal manager's card raised under a worker's liveness ref", func() {
		// ⚠️ The lift keys on the PRODUCER, not the liveness subject. The wake
		// pass drops a self-produced card by `item.ProducerID`; keying the lift on
		// the liveness session let a manager raise a card under a worker's ref and
		// still land on its own tier.
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"worker-1": {goal: "G", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T"},
		}
		store := build(
			pkg.SessionLedgerEntries{
				{SessionID: "goal-mgr", Role: "manager"},
				{SessionID: "worker-1", Role: "agent", SpawnerSessionID: "goal-mgr"},
			},
			scope, nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
				sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:G"),
			),
		)

		raised := push("goal-mgr", pkg.SessionProducerKind, "d1")
		raised.LivenessRef = "session:worker-1"

		item, err := store.Push(ctx, raised)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("topic:T")))
	})

	It("keeps a scanner's card about a manager on that manager's tier", func() {
		// ⚠️ The inverse case: the scanner is the producer, the manager is the
		// liveness subject. The manager CAN answer it, so it must not be lifted —
		// the unforwarded-closer scanner has exactly this shape in production.
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"goal-mgr": {goal: "G", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T"},
		}
		store := build(
			pkg.SessionLedgerEntries{{SessionID: "goal-mgr", Role: "manager"}},
			scope,
			nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
			),
		)

		scanner := push("unforwarded-closers", pkg.SessionProducerKind, "d1")
		scanner.LivenessRef = "session:goal-mgr"

		item, err := store.Push(ctx, scanner)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("goal:G")))
	})

	It("does not lift a manager's card whose target is another tier", func() {
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"goal-mgr": {goal: "G", ok: true},
				"worker-1": {goal: "Other", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T", "Other": "T2"},
		}
		store := build(
			pkg.SessionLedgerEntries{
				{SessionID: "goal-mgr", Role: "manager"},
				{SessionID: "worker-1", Role: "agent", SpawnerSessionID: "goal-mgr"},
			},
			scope, nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
				sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:Other"),
			),
		)

		raised := push("goal-mgr", pkg.SessionProducerKind, "d-other")
		raised.LivenessRef = "session:worker-1"
		item, err := store.Push(ctx, raised)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("goal:Other")),
			"a manager lifts only its own tier's card")
	})

	It("lifts a goal manager's card straight to the fleet when no topic declares the goal", func() {
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"goal-mgr": {goal: "G", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{},
		}
		store := build(
			pkg.SessionLedgerEntries{{SessionID: "goal-mgr", Role: "manager"}},
			scope,
			nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
			),
		)

		item, err := store.Push(ctx, push("goal-mgr", pkg.SessionProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.FleetTarget))
		Expect(item.EscalateAt.Time()).To(Equal(now.Time().Add(pkg.FleetTierWindow)))
	})

	It("lifts a topic manager's card to the fleet", func() {
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"topic-mgr": {topic: "T", ok: true},
			}},
			managers: map[string][]pkg.Target{"topic-mgr": {pkg.Target("topic:T")}},
			topics:   map[string]string{},
		}
		store := build(
			pkg.SessionLedgerEntries{{SessionID: "topic-mgr", Role: "manager"}},
			scope,
			nil,
			sessionRecordStoreWith(
				sessionRecord("topic-mgr", pkg.ManagerSessionRecordRole, "topic:T"),
			),
		)

		item, err := store.Push(ctx, push("topic-mgr", pkg.SessionProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.FleetTarget))
		Expect(item.EscalateAt.Time()).To(Equal(now.Time().Add(pkg.FleetTierWindow)))
	})

	It("lifts a fleet manager's card to the operator", func() {
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{}},
			managers:      map[string][]pkg.Target{},
			topics:        map[string]string{},
		}
		store := build(
			pkg.SessionLedgerEntries{{SessionID: "fleet-mgr", Role: "manager"}},
			scope,
			fleetRegistry{sessions: []string{"fleet-mgr"}},
			sessionRecordStoreWith(
				sessionRecord("fleet-mgr", pkg.ManagerSessionRecordRole, "fleet"),
			),
		)

		item, err := store.Push(ctx, push("fleet-mgr", pkg.ManagerProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.EscalateAt).To(BeNil(), "the operator is terminal")
	})

	It("does not lower a manager's lifted card on a re-push", func() {
		// ⚠️ Pins today's re-push behaviour for the next change to
		// `pkg/attention-store-repush.go`: the recomputed target is the lift
		// (topic:T), but the stored card has already escalated to the fleet, and
		// the raise-only guard must keep it there. A re-push also rewrites
		// `CreatedAt` — pre-existing, and the reason SC1/SC3 treat a re-pushed
		// card's first target as unknown unless the escalation log proves it.
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"goal-mgr": {goal: "G", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T"},
		}
		store := build(
			pkg.SessionLedgerEntries{{SessionID: "goal-mgr", Role: "manager"}},
			scope,
			nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
			),
		)

		first, err := store.Push(ctx, push("goal-mgr", pkg.SessionProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(first.Target).To(Equal(pkg.Target("topic:T")))

		moved, err := store.AdvanceTarget(
			ctx, first.ItemID, pkg.Target("topic:T"), pkg.FleetTarget, nil,
		)
		Expect(err).To(BeNil())
		Expect(moved).To(BeTrue())

		updated, err := store.Push(ctx, push("goal-mgr", pkg.SessionProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(updated.ItemID).To(Equal(first.ItemID))
		Expect(updated.Target).To(Equal(pkg.FleetTarget), "a re-push must not descend")
	})

	It("lifts a manager's card when the goal page cannot be read", func() {
		// ⚠️ The live residual this spec pins: the producer's own subject resolved
		// from the IN-MEMORY task index while the goal page on disk could not be
		// read (macOS `operation not permitted` on the vault, 35k+ log lines on the
		// running board). Treating an unreadable page as "not the manager" stored a
		// goal manager's card on its own tier, where the wake pass drops it —
		// measured 2026-12-06T23:29:12Z, item c20dbaf3214ba30bbf9baf01ab380cc4.
		dir := GinkgoT().TempDir()
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"goal-mgr": {GoalName: "G", Goals: []string{"G"}},
		}}
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks)
		store := build(
			pkg.SessionLedgerEntries{{SessionID: "goal-mgr", Role: "manager"}},
			scope,
			nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
			),
		)

		item, err := store.Push(ctx, push("goal-mgr", pkg.SessionProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(item.Target).ToNot(Equal(pkg.Target("goal:G")),
			"an unreadable goal page must not leave a manager's card on its own tier")
		Expect(item.Target).To(Equal(pkg.FleetTarget))
		Expect(item.EscalateAt.Time()).To(Equal(now.Time().Add(pkg.FleetTierWindow)))
	})

	It("keeps a worker's card on its goal tier", func() {
		// CONTROL: the lift must not touch a worker. Its card belongs to the goal
		// manager, and sending it up a rung would starve the manager it is for.
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"worker-1": {goal: "G", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T"},
		}
		store := build(
			pkg.SessionLedgerEntries{
				{SessionID: "goal-mgr", Role: "manager"},
				{SessionID: "worker-1", Role: "agent", SpawnerSessionID: "goal-mgr"},
			},
			scope, nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
				sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:G"),
			),
		)

		item, err := store.Push(ctx, push("worker-1", pkg.SessionProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("goal:G")))
		Expect(item.EscalateAt.Time()).To(Equal(now.Time().Add(pkg.GoalTierWindow)))
	})

	It("leaves the manager's own structural tier unchanged for the wake pass", func() {
		// CONTROL: `ownerTierOf` is shared with the wake job's `ownsTier`, which
		// compares a manager's own OwnerTier with a card's target. Changing it
		// would stop every manager owning any card.
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"goal-mgr": {goal: "G", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T"},
		}
		ledger := &mocks.SessionLedgerStore{}
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "goal-mgr", Role: "manager"},
		}, nil)

		target, ok := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith(
			sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
		)).OwnerTier(ctx, "goal-mgr")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("goal:G")))
	})

	It("falls back to the fleet for an ordinary worker with no goal or topic", func() {
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{}},
			managers:      map[string][]pkg.Target{},
			topics:        map[string]string{},
		}
		store := build(
			pkg.SessionLedgerEntries{}, scope, nil,
			sessionRecordStoreWith(sessionRecord("worker-2", pkg.WorkerSessionRecordRole, "fleet")),
		)

		item, err := store.Push(ctx, push("worker-2", pkg.SessionProducerKind, "d1"))
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.FleetTarget))
	})

	It("keeps a manager's closer pick on the operator", func() {
		// The operator-tier rule wins over the next rung: a manager's `pick` is
		// operator-tier before ownership is ever consulted.
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{
				"goal-mgr": {goal: "G", ok: true},
			}},
			managers: map[string][]pkg.Target{"goal-mgr": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T"},
		}
		store := build(
			pkg.SessionLedgerEntries{{SessionID: "goal-mgr", Role: "manager"}},
			scope,
			nil,
			sessionRecordStoreWith(
				sessionRecord("goal-mgr", pkg.ManagerSessionRecordRole, "goal:G"),
			),
		)

		closer := push("goal-mgr", pkg.ManagerProducerKind, "d1")
		closer.InterruptClass = "pick"
		closer.AnswerMechanism = pkg.MessageAnswerMechanism
		// ⚠️ Options are load-bearing: `normalizeInterruptClass` downgrades an
		// optionless pick to `ack`, which is not operator-tier, and the spec would
		// then assert the lift instead of the operator rule.
		closer.Options = pkg.AnswerOptions{
			{Label: "take it"},
			{Label: "leave it"},
		}

		item, err := store.Push(ctx, closer)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.EscalateAt).To(BeNil())
	})
})

var _ = Describe("OwnerTier reads the session record", func() {
	var (
		ctx    context.Context
		ledger *mocks.SessionLedgerStore
		scope  *scriptedGoalScope
	)

	BeforeEach(func() {
		ctx = context.Background()
		ledger = &mocks.SessionLedgerStore{}
		scope = &scriptedGoalScope{subjects: map[string]scriptedSubject{}}
	})

	It("follows the record's owner over a ledger that says otherwise", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "mgr-other", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "mgr-other"},
		}, nil)
		scope.subjects["w-1"] = scriptedSubject{goal: "Ledger Goal", ok: true}
		scope.subjects["mgr-other"] = scriptedSubject{goal: "Ledger Goal", ok: true}
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith(
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "goal:Record Goal"),
		))

		target, ok := tiers.OwnerTier(ctx, "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("goal:Record Goal")))
	})

	It("routes a record missing role to the operator and writes one line", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith(
			sessionRecord("w-1", "", "goal:Record Goal"),
		))

		var target pkg.Target
		output := captureGlog(func() {
			target, _ = tiers.OwnerTier(ctx, "w-1")
		})
		Expect(target).To(Equal(pkg.OperatorTarget))
		lines := incompleteLines(output)
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).To(ContainSubstring("w-1"))
		Expect(lines[0]).To(ContainSubstring("missing=role"))
		Expect(lines[0]).NotTo(ContainSubstring("missing=role,owner"))
	})

	It("routes a record missing owner to the operator and writes one line", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith(
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, ""),
		))

		var target pkg.Target
		output := captureGlog(func() {
			target, _ = tiers.OwnerTier(ctx, "w-1")
		})
		Expect(target).To(Equal(pkg.OperatorTarget))
		lines := incompleteLines(output)
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).To(ContainSubstring("w-1"))
		Expect(lines[0]).To(ContainSubstring("missing=owner"))
	})

	It("writes no incomplete line for a complete record (control)", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith(
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "goal:Record Goal"),
		))

		var target pkg.Target
		output := captureGlog(func() {
			target, _ = tiers.OwnerTier(ctx, "w-1")
		})
		Expect(target).To(Equal(pkg.Target("goal:Record Goal")))
		Expect(incompleteLines(output)).To(BeEmpty())
	})

	It("degrades to the ledger walk when the session has no record", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "w-1", Role: "agent"},
		}, nil)
		scope.subjects["w-1"] = scriptedSubject{goal: "Goal One", ok: true}
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith())

		var target pkg.Target
		output := captureGlog(func() {
			target, _ = tiers.OwnerTier(ctx, "w-1")
		})
		Expect(target).To(Equal(pkg.Target("goal:Goal One")))
		Expect(incompleteLines(output)).To(BeEmpty())
	})

	It("degrades to the ledger walk when the record read fails and logs it", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "w-1", Role: "agent"},
		}, nil)
		scope.subjects["w-1"] = scriptedSubject{goal: "Goal One", ok: true}
		records := &mocks.SessionRecordStore{}
		records.GetReturns(pkg.SessionRecord{}, false, errors.New("bbolt: timeout"))
		tiers := pkg.NewOwnerTier(ledger, scope, records)

		var target pkg.Target
		output := captureGlog(func() {
			target, _ = tiers.OwnerTier(ctx, "w-1")
		})
		Expect(target).To(Equal(pkg.Target("goal:Goal One")))
		Expect(output).To(ContainSubstring("action=owner_tier_record_unreadable"))
		Expect(incompleteLines(output)).To(BeEmpty())
	})

	It("degrades to the ledger walk when no record store is wired", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "w-1", Role: "agent"},
		}, nil)
		scope.subjects["w-1"] = scriptedSubject{goal: "Goal One", ok: true}
		tiers := pkg.NewOwnerTier(ledger, scope, nil)

		target, ok := tiers.OwnerTier(ctx, "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("goal:Goal One")))
	})

	It("lifts a manager's own-tier card when the record read fails (unknown lifts)", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
		scope.subjects["mgr-1"] = scriptedSubject{goal: "Goal One", ok: true}
		records := &mocks.SessionRecordStore{}
		records.GetReturns(pkg.SessionRecord{}, false, errors.New("bbolt: timeout"))
		tiers := pkg.NewOwnerTier(ledger, scope, records)

		aware, isAware := tiers.(interface {
			NextTier(context.Context, string, pkg.Target) (pkg.Target, bool)
		})
		Expect(isAware).To(BeTrue(), "the concrete owner tier must implement NextTier")
		next, ok := aware.NextTier(ctx, "mgr-1", pkg.Target("goal:Goal One"))
		Expect(ok).To(BeTrue())
		Expect(next).To(Equal(pkg.FleetTarget))
	})

	It("still logs the ledger read error", func() {
		ledger.ListReturns(nil, errors.New("ledger down"))
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith(
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "goal:Record Goal"),
		))

		output := captureGlog(func() {
			_, _ = tiers.OwnerTier(ctx, "w-1")
		})
		Expect(output).To(ContainSubstring("action=owner_tier_ledger_unreadable"))
	})

	It("reports the ledger read error even when the record names a non-operator target", func() {
		ledger.ListReturns(nil, errors.New("ledger down"))
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith(
			sessionRecord("w-1", pkg.WorkerSessionRecordRole, "goal:Record Goal"),
		))
		reasoner, ok := tiers.(pkg.OwnershipReasoner)
		Expect(ok).To(BeTrue())

		target, resolved, reason := reasoner.OwnerTierReason(ctx, "w-1", "")
		Expect(resolved).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("goal:Record Goal")))
		Expect(reason).To(Equal(pkg.RoutingReasonOwnershipLedgerError))
	})
})

var _ = Describe("NextTier with an absent record", func() {
	var (
		ctx    context.Context
		ledger *mocks.SessionLedgerStore
	)
	BeforeEach(func() {
		ctx = context.Background()
		ledger = &mocks.SessionLedgerStore{}
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
	})

	nextTierOf := func(tiers pkg.OwnerTier) interface {
		NextTier(context.Context, string, pkg.Target) (pkg.Target, bool)
	} {
		aware, ok := tiers.(interface {
			NextTier(context.Context, string, pkg.Target) (pkg.Target, bool)
		})
		Expect(ok).To(BeTrue(), "the concrete owner tier must implement NextTier")
		return aware
	}

	It("lifts a manager's own-tier card via the vault check when the record is absent", func() {
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{
				subjects: map[string]stubSubject{"mgr-1": {goal: "G", ok: true}},
			},
			managers: map[string][]pkg.Target{"mgr-1": {pkg.Target("goal:G")}},
			topics:   map[string]string{"G": "T"},
		}
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith())

		next, lifted := nextTierOf(tiers).NextTier(ctx, "mgr-1", pkg.Target("goal:G"))
		Expect(lifted).To(BeTrue())
		Expect(next).To(Equal(pkg.Target("topic:T")))
	})

	It("does not lift a worker's card when the record is absent", func() {
		scope := &managerScope{
			stubGoalScope: &stubGoalScope{
				subjects: map[string]stubSubject{"w-1": {goal: "G", ok: true}},
			},
			managers: map[string][]pkg.Target{},
			topics:   map[string]string{"G": "T"},
		}
		tiers := pkg.NewOwnerTier(ledger, scope, sessionRecordStoreWith())

		_, lifted := nextTierOf(tiers).NextTier(ctx, "w-1", pkg.Target("goal:G"))
		Expect(lifted).To(BeFalse())
	})

	It(
		"lifts a fleet manager's fleet-target card via the registry when the record is absent",
		func() {
			scope := &managerScope{
				stubGoalScope: &stubGoalScope{subjects: map[string]stubSubject{}},
				managers:      map[string][]pkg.Target{},
				topics:        map[string]string{},
			}
			tiers := pkg.NewOwnerTier(
				ledger, scope, sessionRecordStoreWith(),
				fleetRegistry{sessions: []string{"fleet-mgr"}},
			)

			next, lifted := nextTierOf(tiers).NextTier(ctx, "fleet-mgr", pkg.FleetTarget)
			Expect(lifted).To(BeTrue())
			Expect(next).To(Equal(pkg.OperatorTarget))
		},
	)
})

// incompleteLines returns the log lines naming an incomplete record.
func incompleteLines(output string) []string {
	var lines []string
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "action=owner_tier_record_incomplete") {
			lines = append(lines, line)
		}
	}
	return lines
}
