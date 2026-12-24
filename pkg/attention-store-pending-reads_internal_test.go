// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the pending-delivery read methods: unchanged input is
// served from the cached pending-delivery population with zero read
// transactions, and a committed pending write is reflected on the next read.

import (
	"context"
	"strconv"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("pending-delivery reads", func() {
	const sessionID = "11111111-2222-4333-8444-666666666666"

	var (
		ctx   context.Context
		db    *countingTxnDB
		store AttentionStore
		seq   int
	)

	BeforeEach(func() {
		ctx = context.Background()
		raw, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(raw.Close()).To(BeNil())
		})
		db = &countingTxnDB{DB: raw}
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	answerCard := func() ItemID {
		seq++
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        DedupKey("pending-reads-" + strconv.Itoa(seq)),
			InterruptClass:  InterruptClass("pick"),
			Payload:         "pending reads spec card",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "yes", Recommended: true},
				{Label: "no"},
			},
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "yes"}, nil, nil,
		)
		Expect(err).To(BeNil())
		return pushed.ItemID
	}

	It("serves the three reads from the cache with zero read transactions", func() {
		itemID := answerCard()
		item, err := store.Get(ctx, itemID)
		Expect(err).To(BeNil())

		// First read builds the cached population.
		first, err := store.PendingDeliveriesFor(ctx, Items{*item})
		Expect(err).To(BeNil())
		Expect(first).To(HaveKey(itemID))
		Expect(first[itemID].Status).To(Equal(PendingWaiting))
		views := db.views

		again, err := store.PendingDeliveriesFor(ctx, Items{*item})
		Expect(err).To(BeNil())
		Expect(again[itemID].Status).To(Equal(PendingWaiting))
		Expect(db.views).To(Equal(views),
			"an unchanged PendingDeliveriesFor must open no read transaction")

		one, err := store.PendingDeliveryFor(ctx, itemID)
		Expect(err).To(BeNil())
		Expect(one).NotTo(BeNil())
		Expect(one.Status).To(Equal(PendingWaiting))
		Expect(db.views).To(Equal(views),
			"PendingDeliveryFor must be served from the cached population")

		bySession, err := store.ListPendingBySession(ctx, sessionID)
		Expect(err).To(BeNil())
		Expect(bySession).To(HaveLen(1))
		Expect(bySession[0].ItemID).To(Equal(itemID))
		Expect(db.views).To(Equal(views),
			"ListPendingBySession must be served from the cached population")

		absent, err := store.PendingDeliveriesFor(ctx, Items{Item{ItemID: "no-such-item"}})
		Expect(err).To(BeNil())
		Expect(absent).To(BeEmpty())
		missing, err := store.PendingDeliveryFor(ctx, "no-such-item")
		Expect(err).To(BeNil())
		Expect(missing).To(BeNil())
	})

	It("reflects a committed pending write on the next read", func() {
		itemID := answerCard()
		item, err := store.Get(ctx, itemID)
		Expect(err).To(BeNil())
		first, err := store.PendingDeliveriesFor(ctx, Items{*item})
		Expect(err).To(BeNil())
		Expect(first[itemID].Status).To(Equal(PendingWaiting))

		Expect(store.MarkPendingDeliveryExpired(ctx, itemID)).To(BeNil())

		after, err := store.PendingDeliveriesFor(ctx, Items{*item})
		Expect(err).To(BeNil())
		Expect(after[itemID].Status).To(Equal(PendingExpiredBeforeDelivery),
			"the committed pending write must invalidate the cache")
	})
})
