// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the delivery-park population cache: unchanged input
// reuses the cached map with zero extra read transactions, and a park write
// invalidates it so the next read reflects the change.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("deliveryParksCache", func() {
	var (
		ctx   context.Context
		clock libtime.CurrentDateTime
		db    *countingTxnDB
		store AttentionStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		raw, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(raw.Close()).To(BeNil())
		})
		db = &countingTxnDB{DB: raw}
		clock = libtime.NewCurrentDateTime()
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	It(
		"reuses the cached population when unchanged and reflects a park write on the next read",
		func() {
			first, err := store.DeliveryParks(ctx)
			Expect(err).To(BeNil())
			Expect(first).To(BeEmpty())
			views := db.views
			again, err := store.DeliveryParks(ctx)
			Expect(err).To(BeNil())
			Expect(again).To(BeEmpty())
			Expect(db.views).To(Equal(views),
				"an unchanged park population must not open another read transaction")

			itemID := ItemID("park-cache-item-1")
			Expect(store.ParkDelivery(ctx, DeliveryPark{
				ItemID:   itemID,
				Verdict:  DeliveryRetry,
				Reason:   "pane busy",
				ParkedAt: clock.Now(),
			})).To(Succeed())

			after, err := store.DeliveryParks(ctx)
			Expect(err).To(BeNil())
			Expect(after).To(HaveKey(itemID),
				"the committed park write invalidated the cache and the next read sees it")

			views = db.views
			cached, err := store.DeliveryParks(ctx)
			Expect(err).To(BeNil())
			Expect(cached).To(HaveKey(itemID))
			Expect(db.views).To(Equal(views))

			Expect(store.ClearDeliveryPark(ctx, itemID)).To(Succeed())
			cleared, err := store.DeliveryParks(ctx)
			Expect(err).To(BeNil())
			Expect(cleared).NotTo(HaveKey(itemID),
				"clearing a park invalidated the cache")
		},
	)
})
