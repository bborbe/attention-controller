// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("attention watcher delivery job — unchanged store skip", func() {
	It("re-reads nothing on a tick whose store generation has not moved", func() {
		store := &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.ReadBoardReturns(pkg.Items{}, nil)
		notifier := pkg.NewAttentionChangeNotifier()
		carrier := &recordingCarrier{verdict: pkg.DeliveryOK}
		job := pkg.NewAttentionWatcherJob(
			store, carrier, &fakeHeadlessDeliverer{}, time.Hour, libtime.NewCurrentDateTime(),
			pkg.WithAttentionWatcherNotifier(notifier),
		)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(store.ReadBoardCallCount()).To(Equal(1))
		Expect(store.DeliveryReportsCallCount()).To(Equal(1))
		Expect(store.DeliveryAttemptCountsCallCount()).To(Equal(1))
		Expect(store.DeliveryParksCallCount()).To(Equal(1))
		Expect(store.PendingDeliveriesForCallCount()).To(Equal(1))

		// A tick with unchanged input performs zero re-reads of the store data.
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(store.ReadBoardCallCount()).To(Equal(1), "unchanged tick re-read the board")
		Expect(store.DeliveryReportsCallCount()).To(Equal(1), "unchanged tick re-read the reports")
		Expect(store.DeliveryAttemptCountsCallCount()).To(Equal(1))
		Expect(store.DeliveryParksCallCount()).To(Equal(1))
		Expect(store.PendingDeliveriesForCallCount()).To(Equal(1))

		// A changed input (a store write) is reflected on the next tick exactly as
		// before: the board is re-read and the new card is delivered.
		store.ReadBoardReturns(pkg.Items{
			answeredItem("item-2", "operator", pkg.Decision("allow")),
		}, nil)
		notifier.Notify()
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(store.ReadBoardCallCount()).To(Equal(2))
		Expect(store.DeliveryReportsCallCount()).To(Equal(2))
		Expect(carrier.calls).To(ConsistOf("item-2=allow"))
	})
})
