// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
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

	push := func(key string) ItemID {
		item, err := store.Push(ctx, PushRequest{
			ProducerID: "w1", ProducerKind: SessionProducerKind,
			LivenessRef: "session:w1", DedupKey: DedupKey(key),
			InterruptClass: "permission", Payload: Payload(key),
			AnswerMechanism: PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item.ItemID
	}

	reserve := func(itemID ItemID, target string) bool {
		granted, err := store.ReserveWake(
			ctx, itemID, target, WakeCarrierTypedLine, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		return granted
	}

	It("refuses a card that is answered or closed at reservation time", func() {
		answered := push("answered")
		_, err := store.Answer(ctx, answered, "operator", "", "", nil, nil, nil)
		Expect(err).To(BeNil())
		Expect(reserve(answered, "mgr-1")).To(BeFalse())

		closed := push("closed")
		_, err = store.Close(ctx, closed, "", nil)
		Expect(err).To(BeNil())
		Expect(reserve(closed, "mgr-1")).To(BeFalse())

		// Positive control: a card that is still open is wakeable.
		Expect(reserve(push("open"), "mgr-1")).To(BeTrue())
	})

	It("caps, releases and re-budgets per target", func() {
		card := push("card")
		for i := 0; i < WakeBudgetCap; i++ {
			Expect(reserve(card, "mgr-1")).To(BeTrue())
		}
		Expect(reserve(card, "mgr-1")).To(BeFalse())
		// An escalation opens a fresh budget for the new target.
		Expect(reserve(card, "mgr-2")).To(BeTrue())
		// A proven-unsent allowance is returned.
		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: card, ManagerSession: "mgr-2",
			Carrier: WakeCarrierTypedLine, Kind: WakeReleased, At: clock.Now(),
		})).To(Succeed())
		for i := 0; i < WakeBudgetCap; i++ {
			Expect(reserve(card, "mgr-2")).To(BeTrue())
		}
		Expect(reserve(card, "mgr-2")).To(BeFalse())
	})

	It("counts a reservation with no outcome as spent across a restart", func() {
		card := push("card")
		Expect(reserve(card, "mgr-1")).To(BeTrue())
		restarted := NewAttentionStore(
			db, NewItemIDGenerator(), fakeLiveness{},
			clock, libtime.Duration(15*60*1e9),
		)
		for i := 0; i < WakeBudgetCap-1; i++ {
			granted, err := restarted.ReserveWake(
				ctx, card, "mgr-1", WakeCarrierStoreDrain, "open", clock.Now(),
			)
			Expect(err).To(BeNil())
			Expect(granted).To(BeTrue())
		}
		granted, err := restarted.ReserveWake(
			ctx, card, "mgr-1", WakeCarrierStoreDrain, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		Expect(granted).To(BeFalse())
	})

	It("grants exactly one of two racers taking the last allowance", func() {
		card := push("race")
		for i := 0; i < WakeBudgetCap-1; i++ {
			Expect(reserve(card, "mgr-1")).To(BeTrue())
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
					ctx, card, "mgr-1", WakeCarrierTypedLine, "open", clock.Now(),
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
	})

	It("keeps raw events after the card is rewritten", func() {
		card := push("card")
		Expect(reserve(card, "mgr-1")).To(BeTrue())
		Expect(reserve(card, "mgr-1")).To(BeTrue())
		_, err := store.Answer(ctx, card, "operator", "", "", nil, nil, nil)
		Expect(err).To(BeNil())
		events, err := store.WakeEvents(ctx, card)
		Expect(err).To(BeNil())
		Expect(events).To(HaveLen(2))
		Expect(events[0].Kind).To(Equal(WakeReserved))
		Expect(events[0].StateAtEmission).To(Equal("open"))
	})

	It("remembers an unsettled attempt's line and forgets it once settled", func() {
		card := push("replay")
		const line = "attention gate: abc (producer): a label"
		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: card, ManagerSession: "mgr-1", Carrier: WakeCarrierTypedLine,
			Kind: WakeAttempted, Line: line, At: clock.Now(),
		})).To(Succeed())

		recorded, ok, err := store.WakeReplayLine(ctx, card, "mgr-1")
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(recorded).To(Equal(line))

		// An outcome settles the question: there is nothing left to re-prove.
		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: card, ManagerSession: "mgr-1", Carrier: WakeCarrierTypedLine,
			Kind: WakeDelivered, Line: line, At: clock.Now(),
		})).To(Succeed())
		_, ok, err = store.WakeReplayLine(ctx, card, "mgr-1")
		Expect(err).To(BeNil())
		Expect(ok).To(BeFalse())
	})

	It("refuses to re-create a pending row the drain already delivered", func() {
		card := push("guard")
		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: card, ManagerSession: "mgr-1", Carrier: WakeCarrierStoreDrain,
			Kind: WakeDelivered, At: clock.Now(),
		})).To(Succeed())

		Expect(store.PutPendingWake(
			ctx, "mgr-1", card, clock.Now().Add(libtime.Duration(-60*1e9)),
		)).To(Succeed())
		owed, err := store.PendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(owed).To(BeEmpty())
	})

	It("drops the old target's queued wake when the card climbs a tier", func() {
		// ⚠️ Its own store: a card pushed without an owner resolver stores the
		// operator target, and the operator is the top tier — nothing climbs off it.
		climbStore, _ := newWakeSpecStore(ctx)
		item := newWakeSpecItem(ctx, climbStore)
		Expect(climbStore.PutPendingWake(ctx, "mgr-1", item.ItemID, clock.Now())).To(Succeed())

		moved, err := climbStore.AdvanceTarget(ctx, item.ItemID, item.Target, FleetTarget, nil)
		Expect(err).To(BeNil())
		Expect(moved).To(BeTrue())

		owed, err := climbStore.PendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(owed).To(BeEmpty())
		drained, err := climbStore.DrainPendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(drained).To(BeEmpty())
	})
})
