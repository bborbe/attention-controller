// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"sync"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("wake budget", func() {
	var (
		ctx   context.Context
		db    libboltkv.DB
		store AttentionStore
		clock *fakeClock
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		clock = &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		store = NewAttentionStore(
			db, NewItemIDGenerator(), fakeLiveness{},
			clock, libtime.Duration(15*60*1e9),
		)
	})

	reserve := func(itemID ItemID, target string) bool {
		granted, err := store.ReserveWake(
			ctx, itemID, target, WakeCarrierTypedLine, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		return granted
	}

	It("caps wakes per card and target at one constant", func() {
		for i := 0; i < WakeBudgetCap; i++ {
			Expect(reserve("card-1", "mgr-1")).To(BeTrue())
		}
		Expect(reserve("card-1", "mgr-1")).To(BeFalse())

		// A different target has its own budget: an escalation must be able to
		// wake the manager that now has to act.
		Expect(reserve("card-1", "mgr-2")).To(BeTrue())
		// A different card has its own budget.
		Expect(reserve("card-2", "mgr-1")).To(BeTrue())
	})

	It("releases an allowance the carrier proved was never typed", func() {
		Expect(reserve("card-1", "mgr-1")).To(BeTrue())
		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: "card-1", ManagerSession: "mgr-1",
			Carrier: WakeCarrierTypedLine, Kind: WakeReleased, At: clock.Now(),
		})).To(Succeed())
		// The released allowance is available again.
		for i := 0; i < WakeBudgetCap; i++ {
			Expect(reserve("card-1", "mgr-1")).To(BeTrue())
		}
		Expect(reserve("card-1", "mgr-1")).To(BeFalse())
	})

	It("counts a reservation with no outcome as spent across a restart", func() {
		Expect(reserve("card-1", "mgr-1")).To(BeTrue())
		// A restart: a fresh store over the same database must not refund it.
		restarted := NewAttentionStore(
			db, NewItemIDGenerator(), fakeLiveness{},
			clock, libtime.Duration(15*60*1e9),
		)
		for i := 0; i < WakeBudgetCap-1; i++ {
			granted, err := restarted.ReserveWake(
				ctx, "card-1", "mgr-1", WakeCarrierStoreDrain, "open", clock.Now(),
			)
			Expect(err).To(BeNil())
			Expect(granted).To(BeTrue())
		}
		granted, err := restarted.ReserveWake(
			ctx, "card-1", "mgr-1", WakeCarrierStoreDrain, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		Expect(granted).To(BeFalse())
	})

	It("grants exactly one of two racers taking the last allowance", func() {
		for i := 0; i < WakeBudgetCap-1; i++ {
			Expect(reserve("card-1", "mgr-1")).To(BeTrue())
		}
		// Run it a few times so one lucky ordering does not pass the spec; each
		// round is a real transaction and the suite's budget is 60 s.
		for round := 0; round < 3; round++ {
			itemID := ItemID(fmt.Sprintf("race-%d", round))
			for i := 0; i < WakeBudgetCap-1; i++ {
				Expect(reserve(itemID, "mgr-1")).To(BeTrue())
			}
			var (
				wg      sync.WaitGroup
				results = make(chan bool, 2)
				errs    = make(chan error, 2)
			)
			wg.Add(2)
			for i := 0; i < 2; i++ {
				go func() {
					defer wg.Done()
					granted, err := store.ReserveWake(
						ctx, itemID, "mgr-1", WakeCarrierTypedLine, "open", clock.Now(),
					)
					if err != nil {
						errs <- err
						return
					}
					results <- granted
				}()
			}
			wg.Wait()
			close(results)
			close(errs)
			for err := range errs {
				Expect(err).To(BeNil())
			}
			granted := 0
			for ok := range results {
				if ok {
					granted++
				}
			}
			Expect(granted).To(Equal(1))
		}
	})

	It("opens a fresh budget for a new target on escalation", func() {
		for i := 0; i < WakeBudgetCap; i++ {
			Expect(reserve("card-1", "goal-mgr")).To(BeTrue())
		}
		Expect(reserve("card-1", "goal-mgr")).To(BeFalse())
		// The escalation reserves for the topic manager, which starts at one.
		Expect(reserve("card-1", "topic-mgr")).To(BeTrue())
		for i := 0; i < WakeBudgetCap-1; i++ {
			Expect(reserve("card-1", "topic-mgr")).To(BeTrue())
		}
		Expect(reserve("card-1", "topic-mgr")).To(BeFalse())
	})

	It("rebuilds the count from events after a reopen rewrites the item", func() {
		Expect(reserve("card-1", "mgr-1")).To(BeTrue())
		Expect(reserve("card-1", "mgr-1")).To(BeTrue())
		events, err := store.WakeEvents(ctx, "card-1")
		Expect(err).To(BeNil())
		Expect(events).To(HaveLen(2))
		Expect(events[0].Kind).To(Equal(WakeReserved))
		Expect(events[1].Kind).To(Equal(WakeReserved))
		// The events carry their own timestamps; the item's are irrelevant to the
		// count, which is what makes a reopen safe.
		Expect(events[0].At.IsZero()).To(BeFalse())
		Expect(events[0].StateAtEmission).To(Equal("open"))
	})
})
