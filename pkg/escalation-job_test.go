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

var _ = Describe("EscalationJob", func() {
	var (
		ctx    context.Context
		db     libboltkv.DB
		store  pkg.AttentionStore
		scope  *scriptedGoalScope
		now    libtime.DateTime
		clock  libtime.CurrentDateTimeGetter
		job    pkg.EscalationJob
		itemID pkg.ItemID
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })

		now = libtime.NewCurrentDateTime().Now()
		clock = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		scope = &scriptedGoalScope{
			subjects: map[string]scriptedSubject{},
			topics:   map[string]string{"G": "T"},
		}
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			&mocks.SessionLivenessChecker{},
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(fakeOwnerTier{targets: map[string]pkg.Target{
				"w-1": pkg.Target("goal:G"),
			}}),
		)
		job = pkg.NewEscalationJob(store, scope, clock)

		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "w-1",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:w-1",
			DedupKey:        "gate-1",
			InterruptClass:  "pick",
			Payload:         "which file should the batch write to?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		itemID = item.ItemID
	})

	advance := func(d stdtime.Duration) { now = now.Add(libtime.Duration(d)) }

	current := func() pkg.Item {
		item, err := store.Get(ctx, itemID)
		Expect(err).To(BeNil())
		return *item
	}

	It("climbs one tier per deadline across the whole chain and stops at the operator", func() {
		// Before the deadline: nothing moves.
		Expect(job.EscalateOnce(ctx)).To(Succeed())
		Expect(current().Target).To(Equal(pkg.Target("goal:G")))

		// goal → topic, exactly one rung.
		advance(pkg.GoalTierWindow)
		Expect(job.EscalateOnce(ctx)).To(Succeed())
		Expect(current().Target).To(Equal(pkg.Target("topic:T")))
		Expect(current().EscalateAt).ToNot(BeNil())
		Expect(
			current().EscalateAt.Time(),
		).To(BeTemporally("==", now.Time().Add(pkg.TopicTierWindow)))

		// topic → fleet.
		advance(pkg.TopicTierWindow)
		Expect(job.EscalateOnce(ctx)).To(Succeed())
		Expect(current().Target).To(Equal(pkg.FleetTarget))
		Expect(
			current().EscalateAt.Time(),
		).To(BeTemporally("==", now.Time().Add(pkg.FleetTierWindow)))

		// fleet → operator, and the chain terminates there.
		advance(pkg.FleetTierWindow)
		Expect(job.EscalateOnce(ctx)).To(Succeed())
		Expect(current().Target.IsOperator()).To(BeTrue())
		Expect(current().EscalateAt).To(BeNil())

		// Nothing climbs past the operator, and the item is still open. The clock
		// stays inside the item's own 24 h expiry, so the read below is the
		// store's, not a prune.
		advance(stdtime.Hour)
		Expect(job.EscalateOnce(ctx)).To(Succeed())
		Expect(current().Target.IsOperator()).To(BeTrue())
		Expect(current().State).To(Equal(pkg.OpenState))
	})

	It("climbs a goal with no declaring topic straight to the fleet", func() {
		scope.topics = map[string]string{}

		advance(pkg.GoalTierWindow)
		Expect(job.EscalateOnce(ctx)).To(Succeed())
		Expect(current().Target).To(Equal(pkg.FleetTarget))
	})

	It("never moves a card that is no longer at the target it read", func() {
		// The compare-and-set is what stops a racing answer or a second arm from
		// clobbering an item that moved in between.
		advance(pkg.GoalTierWindow)
		moved, err := store.AdvanceTarget(
			ctx, itemID, pkg.Target("goal:Some Other Goal"), pkg.FleetTarget, nil,
		)
		Expect(err).To(BeNil())
		Expect(moved).To(BeFalse())
		Expect(current().Target).To(Equal(pkg.Target("goal:G")))
	})
})
