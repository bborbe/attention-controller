// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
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

	build := func() {
		tiers = pkg.NewOwnerTier(ledger, scope)
	}

	It("returns the goal for a spawned worker", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "mgr-1", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "mgr-1"},
		}, nil)
		scope.subjects["w-1"] = scriptedSubject{goal: "Fix the Board", ok: true}
		build()

		target, ok := tiers.OwnerTier(ctx, "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("goal:Fix the Board")))
	})

	It("returns the topic for a goal-less task", func() {
		// The task resolves no goal of its own, so the walk follows the spawn
		// edge to its spawner — a topic manager, whose subject is the topic page
		// it is stamped on.
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "topic-mgr", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "topic-mgr"},
		}, nil)
		scope.subjects["topic-mgr"] = scriptedSubject{topic: "Attention Board", ok: true}
		build()

		target, ok := tiers.OwnerTier(ctx, "w-1")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.Target("topic:Attention Board")))
	})

	It("returns the fleet for an unowned session", func() {
		// No task, no subject, no spawner: the fleet owns it.
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
		build()

		target, ok := tiers.OwnerTier(ctx, "exit-observer-keeper")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.FleetTarget))
	})

	It("returns the fleet for a producer with no session", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{}, nil)
		build()

		// "No session" is not "no producer": a cron job, a dark-factory run and a
		// k8s agent all have a producer and no session, and they are unowned work
		// — the fleet's, not the operator's.
		target, ok := tiers.OwnerTier(ctx, "")
		Expect(ok).To(BeTrue())
		Expect(target).To(Equal(pkg.FleetTarget))
	})

	It("returns the operator for nothing", func() {
		ledger.ListReturns(pkg.SessionLedgerEntries{
			{SessionID: "w-1", Role: "agent"},
		}, nil)
		// A vault-less host cannot resolve any structural fact, so the answer is
		// the operator's — never nobody's.
		tiers = pkg.NewOwnerTier(ledger, nil)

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
		Expect(pkg.GoalTierWindow).To(Equal(120 * stdtime.Second))
		Expect(pkg.TopicTierWindow).To(Equal(300 * stdtime.Second))
		Expect(pkg.FleetTierWindow).To(Equal(600 * stdtime.Second))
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
