// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"sync"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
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

	// SC7: one lucky ordering must not pass the race. The read and the write share
	// one transaction, so every round must grant exactly one racer and leave the
	// durable count AT the cap — never above it, never below.
	It("grants one racer at the last allowance every time, and lands exactly on the cap", func() {
		// Six rounds: enough that a lucky ordering cannot survive them, cheap
		// enough that each round's transactions do not dominate the suite — every
		// reservation is a fsynced bbolt write.
		const rounds = 6
		for round := 0; round < rounds; round++ {
			card := push(fmt.Sprintf("race-round-%d", round))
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
					// The error is captured, not discarded: it travels on errs and is
					// asserted after the wait. The rule that flags a bare call here is
					// reading the multi-line call's closing paren, not its handling.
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
			Expect(granted).To(Equal(1), "round %d granted %d", round, granted)

			// The durable count is derived from the events, not from a return value.
			used := 0
			for _, event := range wakeEvents(ctx, store, card) {
				switch event.Kind {
				case WakeReserved:
					used++
				case WakeReleased:
					used--
				}
			}
			Expect(used).To(Equal(WakeBudgetCap), "round %d durable count", round)
		}
	})

	// SC8: a crash AFTER the send but BEFORE the outcome is recorded. The
	// reservation stays spent and the typed line stays on record, so the restarted
	// process can neither refund the allowance nor retype the line.
	It(
		"counts a reservation whose send was attempted but never recorded, across a restart",
		func() {
			card := push("crash-after-send")
			Expect(reserve(card, "mgr-1")).To(BeTrue())
			Expect(store.AppendWakeEvent(ctx, WakeEvent{
				ItemID: card, ManagerSession: "mgr-1", Carrier: WakeCarrierTypedLine,
				Kind: WakeAttempted, Line: "attention gate: crash", At: clock.Now(),
			})).To(Succeed())

			restarted := NewAttentionStore(
				db, NewItemIDGenerator(), fakeLiveness{},
				clock, libtime.Duration(15*60*1e9),
			)
			// Only the cap minus the crashed reservation is still available.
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
			Expect(granted).To(BeFalse(), "the crashed reservation was refunded")

			// The line is still replayable, so a restart cannot type it a second time.
			line, ok, err := restarted.WakeReplayLine(ctx, card, "mgr-1")
			Expect(err).To(BeNil())
			Expect(ok).To(BeTrue())
			Expect(line).To(Equal("attention gate: crash"))
		},
	)

	// SC10: the count is rebuilt from the EVENTS, so a reopen that rewrites the
	// card's own timestamps cannot change it.
	It("rebuilds a card's count from the events alone after a reopen rewrites it", func() {
		card := push("reopen")
		Expect(reserve(card, "mgr-1")).To(BeTrue())
		Expect(reserve(card, "mgr-1")).To(BeTrue())

		_, err := store.Answer(ctx, card, "operator", "", "", nil, nil, nil)
		Expect(err).To(BeNil())
		reopened, err := store.ReopenAfterFailedDelivery(
			ctx, card, "attempt-1", "delivery failed", nil,
		)
		Expect(err).To(BeNil())
		Expect(reopened.AnsweredAt).To(BeNil(), "the reopen must clear the answer")

		events := wakeEvents(ctx, store, card)
		Expect(events).To(HaveLen(2), "the reopen must not rewrite the wake record")
		used := 0
		for _, event := range events {
			if event.Kind == WakeReserved {
				used++
			}
		}
		Expect(used).To(Equal(2))
	})

	// SC11's reopen rule, as re-scoped by the operator on the sibling task
	// (2026-12-08): a reopened card is an ORDINARY open card under the same
	// per-(card,target) cap — it stays silent until the window rolls, with no
	// exempt allowance. The old default ("a reopen reserves one further wake")
	// was declined in #392; this pins the rule that ships.
	It("keeps a reopened card silent at its cap, with no exempt allowance", func() {
		card := push("reopen-at-cap")
		for i := 0; i < WakeBudgetCap; i++ {
			Expect(reserve(card, "mgr-1")).To(BeTrue())
		}

		_, err := store.Answer(ctx, card, "operator", "", "", nil, nil, nil)
		Expect(err).To(BeNil())
		reopened, err := store.ReopenAfterFailedDelivery(
			ctx, card, "attempt-1", "delivery failed", nil,
		)
		Expect(err).To(BeNil())
		Expect(reopened.State).To(Equal(OpenState), "the card is open again")
		Expect(reopened.AnsweredAt).To(BeNil())

		// ⚠️ The reopen grants NOTHING. A granted reservation here is the exempt
		// allowance the re-scoped rule forbids — the card would gain a fifth wake
		// per reopen cycle, and the reopen loop is exactly where the bound matters.
		granted, err := store.ReserveWake(
			ctx, card, "mgr-1", WakeCarrierTypedLine, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		Expect(granted).To(BeFalse(), "the reopen granted an exempt allowance")
	})

	// SC9: the escalation opens a fresh budget for the new target while the old
	// target's spent budget stays spent and gets nothing more.
	It("wakes the new target once after the old target's budget is spent", func() {
		climbStore, _ := newWakeSpecStore(ctx)
		item := newWakeSpecItem(ctx, climbStore)
		for i := 0; i < WakeBudgetCap; i++ {
			granted, err := climbStore.ReserveWake(
				ctx, item.ItemID, "mgr-1", WakeCarrierTypedLine, "open", clock.Now(),
			)
			Expect(err).To(BeNil())
			Expect(granted).To(BeTrue())
		}
		spent, err := climbStore.ReserveWake(
			ctx, item.ItemID, "mgr-1", WakeCarrierTypedLine, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		Expect(spent).To(BeFalse(), "the old target's budget is spent")

		moved, err := climbStore.AdvanceTarget(ctx, item.ItemID, item.Target, FleetTarget, nil)
		Expect(err).To(BeNil())
		Expect(moved).To(BeTrue())

		// The new target's own count starts at one.
		first, err := climbStore.ReserveWake(
			ctx, item.ItemID, string(FleetTarget), WakeCarrierTypedLine, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		Expect(first).To(BeTrue(), "the new target gets its first wake")

		// And the old target still gets nothing after the escalation.
		again, err := climbStore.ReserveWake(
			ctx, item.ItemID, "mgr-1", WakeCarrierTypedLine, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		Expect(again).To(BeFalse(), "the old target woke after the escalation")
	})
})

// wakeEvents reads one card's wake record, failing the spec on a read error.
func wakeEvents(ctx context.Context, store AttentionStore, itemID ItemID) []WakeEvent {
	events, err := store.WakeEvents(ctx, itemID)
	Expect(err).To(BeNil())
	return events
}

var _ = Describe("wake events prefix isolation", func() {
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

	appendEvent := func(itemID ItemID, kind WakeEventKind, line string) {
		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: itemID, ManagerSession: "mgr-1", Carrier: WakeCarrierTypedLine,
			Kind: kind, Line: line, At: clock.Now(),
		})).To(BeNil())
	}

	It("answers for its own prefix when another item holds a far larger record", func() {
		mine := push("mine")
		other := push("other")

		// Fifty events for another item: a whole-bucket walk pays for every one
		// of them before the prefix filter runs.
		for i := 0; i < 50; i++ {
			appendEvent(other, WakeDelivered, "")
		}
		appendEvent(mine, WakeAttempted, "the line")

		delivered, err := store.WakeDeliveredSince(ctx, mine, "mgr-1", clock.Now())
		Expect(err).To(BeNil())
		Expect(delivered).To(BeFalse(), "another item's deliveries leaked into this item's answer")

		line, ok, err := store.WakeReplayLine(ctx, mine, "mgr-1")
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(line).To(Equal("the line"))

		Expect(wakeEvents(ctx, store, mine)).To(HaveLen(1))

		deliveredOther, err := store.WakeDeliveredSince(ctx, other, "mgr-1", clock.Now())
		Expect(err).To(BeNil())
		Expect(deliveredOther).To(BeTrue())
	})

	It("never decodes a value outside its prefix — a corrupt one there fails nothing", func() {
		mine := push("mine")
		other := push("other")
		appendEvent(mine, WakeAttempted, "the line")

		// A value the decoder cannot read, written under another item's prefix. A
		// Map over the bucket fails the whole read on it; a prefix scan never
		// reaches it, which is what proves the read stopped at its own prefix.
		err := db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			bucket, err := tx.Bucket(ctx, wakeEventBucketName)
			if err != nil {
				return err
			}
			return bucket.Put(
				ctx,
				[]byte(other.String()+"/mgr-1/0000000000000000001/000000000001/delivered"),
				[]byte("not a wake event"),
			)
		})
		Expect(err).To(BeNil())

		line, ok, err := store.WakeReplayLine(ctx, mine, "mgr-1")
		Expect(err).To(BeNil(), "the read decoded a value outside its prefix")
		Expect(ok).To(BeTrue())
		Expect(line).To(Equal("the line"))
	})
})

var _ = Describe("wake event retention", func() {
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

	appendAt := func(itemID ItemID, kind WakeEventKind, line string, at libtime.DateTime) {
		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: itemID, ManagerSession: "mgr-1", Carrier: WakeCarrierTypedLine,
			Kind: kind, Line: line, At: at,
		})).To(BeNil())
	}

	hoursAgo := func(hours int) libtime.DateTime {
		return clock.Now().Add(libtime.Duration(-stdtime.Duration(hours) * stdtime.Hour))
	}

	It("keeps the retention at two budget windows, so no live window is pruned", func() {
		Expect(WakeEventRetention).To(Equal(2 * WakeBudgetWindow))
	})

	It("prunes only what is older than the retention", func() {
		item := push("retention")
		appendAt(item, WakeDelivered, "", hoursAgo(49))
		appendAt(item, WakeAttempted, "the line", hoursAgo(47))

		pruned, err := store.PruneWakeEvents(ctx, clock.Now())
		Expect(err).To(BeNil())
		Expect(pruned).To(Equal(1))

		events := wakeEvents(ctx, store, item)
		Expect(events).To(HaveLen(1))
		Expect(events[0].Kind).To(Equal(WakeAttempted))
	})

	It("cannot change a live verdict — an event outside every window answers the same", func() {
		item := push("verdict")
		appendAt(item, WakeDelivered, "", hoursAgo(49))

		before, err := store.WakeDeliveredSince(ctx, item, "mgr-1", hoursAgo(24))
		Expect(err).To(BeNil())
		Expect(before).To(BeFalse(), "a 49 h-old delivery was inside a 24 h window")

		pruned, err := store.PruneWakeEvents(ctx, clock.Now())
		Expect(err).To(BeNil())
		Expect(pruned).To(Equal(1))

		after, err := store.WakeDeliveredSince(ctx, item, "mgr-1", hoursAgo(24))
		Expect(err).To(BeNil())
		Expect(after).To(Equal(before), "the prune changed a live verdict")
	})

	It(
		"reads the key's timestamp from the end, so a slash in the id or target cannot shift it",
		func() {
			at := clock.Now()
			key := "item/with/slash/mgr/1" + fmt.Sprintf(
				"/%019d/%012d/%s", stdtime.Time(at).UnixNano(), 1, WakeDelivered,
			)

			got, ok := wakeEventAtFromKey(key)
			Expect(ok).To(BeTrue())
			Expect(stdtime.Time(got).UnixNano()).To(Equal(stdtime.Time(at).UnixNano()))
		},
	)
})

// countingUpdateDB counts Update transactions so a spec can assert an empty
// prune opens none.
type countingUpdateDB struct {
	libkv.DB
	updates int
}

func (c *countingUpdateDB) Update(
	ctx context.Context,
	fn func(ctx context.Context, tx libkv.Tx) error,
) error {
	c.updates++
	return c.DB.Update(ctx, fn)
}

var _ = Describe("wake event prune write cost", func() {
	It("SkipsTheWriteTransactionWhenNothingIsExpired", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		counting := &countingUpdateDB{DB: db}
		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		store := NewAttentionStore(
			counting, NewItemIDGenerator(), fakeLiveness{},
			clock, libtime.Duration(15*60*1e9),
		)
		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: "item-live", ManagerSession: "mgr-1",
			Carrier: WakeCarrierTypedLine, Kind: WakeDelivered,
			At: clock.Now().Add(libtime.Duration(-stdtime.Hour)),
		})).To(BeNil())
		before := counting.updates

		pruned, err := store.PruneWakeEvents(ctx, clock.Now())
		Expect(err).To(BeNil())
		Expect(pruned).To(Equal(0))
		Expect(counting.updates).To(Equal(before), "an empty prune opened a write transaction")

		Expect(store.AppendWakeEvent(ctx, WakeEvent{
			ItemID: "item-old", ManagerSession: "mgr-1",
			Carrier: WakeCarrierTypedLine, Kind: WakeDelivered,
			At: clock.Now().Add(libtime.Duration(-49 * stdtime.Hour)),
		})).To(BeNil())
		before = counting.updates
		pruned, err = store.PruneWakeEvents(ctx, clock.Now())
		Expect(err).To(BeNil())
		Expect(pruned).To(Equal(1))
		Expect(counting.updates).To(Equal(before + 1))
	})
})
