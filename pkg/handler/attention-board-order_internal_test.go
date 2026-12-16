// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// ⚠️ The board's order is a contract, not an accident of the store's key layout.
// A card must keep its place while the operator works the queue, so these specs
// pin the key — (first_seen_at, item_id) — and each one is written to fail on a
// plausible WRONG implementation rather than merely to exercise the code:
//
//   - sorting by item_id passes "reverse arrival order" and fails "arrival, not
//     item_id";
//   - sorting by created_at passes SC1 and fails SC2, because the re-push
//     rewrites created_at and would move the card;
//   - zero-filling a nil first_seen_at passes SC1 and fails SC4.
var _ = Describe("board ordering", func() {
	var (
		ctx    context.Context
		db     libkv.DB
		store  pkg.AttentionStore
		claims pkg.ClaimStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())

		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		claims = pkg.NewClaimStore(db, libtime.NewCurrentDateTime())
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// at builds a pinned instant so the specs never depend on the wall clock.
	at := func(hour int) libtime.DateTime {
		return libtime.DateTime(stdtime.Date(2026, 12, 13, hour, 0, 0, 0, stdtime.UTC))
	}
	ptr := func(value libtime.DateTime) *libtime.DateTime { return &value }

	// idsOf renders the population through the real board path and returns the
	// sequence the page will show.
	idsOf := func(items pkg.Items) []string {
		board := boardItemsOf(ctx, store, claims, staticProvenance{}, items, false, "", nil, nil)
		ids := make([]string, 0, len(board))
		for _, entry := range board {
			ids = append(ids, string(entry.ItemID))
		}
		return ids
	}

	// card is a minimal renderable item with an explicit id and arrival.
	card := func(id string, created libtime.DateTime, firstSeen *libtime.DateTime) pkg.Item {
		return pkg.Item{
			ItemID:          pkg.ItemID(id),
			State:           pkg.OpenState,
			Payload:         pkg.Payload("question " + id),
			InterruptClass:  "approve",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			CreatedAt:       created,
			FirstSeenAt:     firstSeen,
		}
	}

	push := func(dedup string, mechanism pkg.AnswerMechanism) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        pkg.DedupKey(dedup),
			InterruptClass:  "approve",
			Payload:         pkg.Payload("question " + dedup),
			AnswerMechanism: mechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	DescribeTable("SC1 — the board is ordered by (first_seen_at, item_id), not by input order",
		func(input pkg.Items, expected []string) {
			Expect(idsOf(input)).To(Equal(expected))
		},
		Entry("input in reverse arrival order is sorted oldest-first",
			pkg.Items{
				card("c", at(3), ptr(at(3))),
				card("b", at(2), ptr(at(2))),
				card("a", at(1), ptr(at(1))),
			},
			[]string{"a", "b", "c"},
		),
		// ⚠️ The item_id order deliberately DISAGREES with the arrival order, so an
		// implementation sorting by id alone fails here while passing the entry above.
		Entry("the sort key is arrival, not item_id",
			pkg.Items{
				card("a", at(3), ptr(at(3))),
				card("b", at(2), ptr(at(2))),
				card("c", at(1), ptr(at(1))),
			},
			[]string{"c", "b", "a"},
		),
		// ⚠️ The batch-push case: one shared instant is not a total order on arrival
		// alone, so the id breaks the tie and the sequence cannot shuffle between reads.
		Entry("a shared instant is broken by item_id",
			pkg.Items{
				card("b", at(1), ptr(at(1))),
				card("a", at(1), ptr(at(1))),
			},
			[]string{"a", "b"},
		),
	)

	DescribeTable("SC4 — a pre-field row orders by its created_at fallback",
		func(input pkg.Items, expected []string) {
			Expect(idsOf(input)).To(Equal(expected))
		},
		Entry("a nil first_seen_at takes its created_at position",
			pkg.Items{
				card("a", at(2), ptr(at(2))),
				card("legacy", at(1), nil),
				card("c", at(3), ptr(at(3))),
			},
			[]string{"legacy", "a", "c"},
		),
		// ⚠️ The failure this entry pins: a zero-filled nil sorts ahead of every real
		// arrival, which would put the whole legacy population at the top of the board.
		Entry("a nil first_seen_at is not zero-filled ahead of an earlier arrival",
			pkg.Items{
				card("legacy", at(5), nil),
				card("a", at(1), ptr(at(1))),
			},
			[]string{"a", "legacy"},
		),
	)

	It("SC2 — a dedup re-push leaves the card's board position unchanged", func() {
		first := push("one", pkg.MessageAnswerMechanism)
		middle := push("two", pkg.MessageAnswerMechanism)
		last := push("three", pkg.MessageAnswerMechanism)

		before := idsOf(pkg.Items{*first, *middle, *last})
		Expect(before).To(Equal([]string{
			string(first.ItemID), string(middle.ItemID), string(last.ItemID),
		}))

		// The re-push is a re-ask: it rewrites created_at. It must not move the card.
		repushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        "two",
			InterruptClass:  "approve",
			Payload:         "question two, re-asked",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		Expect(repushed.ItemID).To(Equal(middle.ItemID))

		// created_at moved forward …
		Expect(repushed.CreatedAt.Time()).To(BeTemporally(">", middle.CreatedAt.Time()))
		// … while first_seen_at kept the PRIOR created_at, which is what freezes a
		// pre-field row on its first re-push instead of jumping it to the bottom.
		// ⚠️ BeTemporally, not Equal: both values carry a monotonic reading and
		// reflect.DeepEqual on time.Time compares that too.
		Expect(repushed.FirstSeenAt).NotTo(BeNil())
		Expect(repushed.FirstSeenAt.Time()).To(BeTemporally("==", middle.CreatedAt.Time()))

		Expect(idsOf(pkg.Items{*repushed, *first, *last})).To(Equal(before))
	})

	It("SC3 — a newly pushed card lands last and leaves the others in place", func() {
		first := push("one", pkg.MessageAnswerMechanism)
		second := push("two", pkg.MessageAnswerMechanism)
		third := push("three", pkg.MessageAnswerMechanism)

		before := idsOf(pkg.Items{*first, *second, *third})
		Expect(before).To(HaveLen(3))

		fourth := push("four", pkg.MessageAnswerMechanism)
		after := idsOf(pkg.Items{*first, *second, *third, *fourth})

		Expect(after).To(HaveLen(4))
		Expect(after[:3]).To(Equal(before))
		Expect(after[3]).To(Equal(string(fourth.ItemID)))
	})

	// ⚠️ Answered records stay interleaved by the same key. Grouping them below the
	// open rows would make every answer a visible jump — the defect this task exists
	// to remove, reintroduced at the moment the operator acts.
	It("DoD5 — an answered card keeps its position among the open ones", func() {
		first := push("one", pkg.PermissionAnswerMechanism)
		middle := push("two", pkg.PermissionAnswerMechanism)
		last := push("three", pkg.PermissionAnswerMechanism)

		before := idsOf(pkg.Items{*first, *middle, *last})

		_, err := store.Answer(
			ctx,
			middle.ItemID,
			"attention-board",
			"",
			pkg.AllowDecision,
			nil,
			nil,
			nil,
			pkg.AnswerRoute{},
		)
		Expect(err).To(BeNil())

		answered, err := store.Get(ctx, middle.ItemID)
		Expect(err).To(BeNil())
		// ⚠️ An answered card is HELD, not `answered`: it stays open until delivery,
		// which is the record the board renders dimmed. The state assertion that
		// belongs here is the answer, not the lifecycle label.
		Expect(answered.AnsweredAt).NotTo(BeNil())

		Expect(idsOf(pkg.Items{*first, *answered, *last})).To(Equal(before))
	})
})
