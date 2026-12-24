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

// notifyingAttentionStore wraps a mock store and notifies the job's notifier
// on the writes a delivery cycle performs, so a spec can model the production
// notifying store's generation bump.
type notifyingAttentionStore struct {
	*mocks.AttentionStore
	notifier pkg.AttentionChangeNotifier
}

func (s *notifyingAttentionStore) RecordAttemptCount(
	ctx context.Context,
	itemID pkg.ItemID,
	verdict pkg.DeliveryVerdict,
	reason string,
) (int, error) {
	count, err := s.AttentionStore.RecordAttemptCount(ctx, itemID, verdict, reason)
	if err == nil {
		s.notifier.Notify()
	}
	return count, err
}

func (s *notifyingAttentionStore) RecordAttemptWithReason(
	ctx context.Context,
	itemID pkg.ItemID,
	carrier string,
	outcome pkg.DeliveryOutcome,
	reason string,
	targetSession string,
) (*pkg.DeliveryAttempt, error) {
	attempt, err := s.AttentionStore.RecordAttemptWithReason(
		ctx, itemID, carrier, outcome, reason, targetSession,
	)
	if err == nil {
		s.notifier.Notify()
	}
	return attempt, err
}

func (s *notifyingAttentionStore) SettleAnswer(
	ctx context.Context,
	itemID pkg.ItemID,
) (*pkg.Item, error) {
	item, err := s.AttentionStore.SettleAnswer(ctx, itemID)
	if err == nil {
		s.notifier.Notify()
	}
	return item, err
}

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

	It(
		"judges an overdue held card delivered this cycle by the fresh report, not the snapshot",
		func() {
			store := &mocks.AttentionStore{}
			notifier := pkg.NewAttentionChangeNotifier()
			ns := &notifyingAttentionStore{AttentionStore: store, notifier: notifier}
			held := answeredItem("item-1", "operator", pkg.Decision("allow"))
			held.State = pkg.OpenState
			old := libtime.DateTime(time.Now().Add(-10 * time.Minute))
			held.AnsweredAt = &old
			store.ReadBoardReturns(pkg.Items{held}, nil)
			// The pre-cycle report reads never-attempted (the card is overdue).
			store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
				"item-1": {ItemID: "item-1", Status: pkg.NeverAttemptedStatus},
			}, nil)
			// After this cycle's delivery the live report reads delivered.
			store.DeliveryReturns(&pkg.DeliveryReport{
				ItemID: "item-1", Status: pkg.DeliveredStatus,
			}, nil)
			carrier := &recordingCarrier{verdict: pkg.DeliveryOK}
			job := pkg.NewAttentionWatcherJob(
				ns, carrier, &fakeHeadlessDeliverer{}, time.Hour, libtime.NewCurrentDateTime(),
				pkg.WithAttentionWatcherNotifier(notifier),
			)

			Expect(job.DeliverOnce(context.Background())).To(Succeed())

			Expect(carrier.calls).To(ConsistOf("item-1=allow"))
			Expect(store.ReopenAfterFailedDeliveryCallCount()).To(Equal(0),
				"an overdue held card delivered this cycle must not be reopened from the pre-cycle report")
			failed := false
			for i := 0; i < store.RecordAttemptWithReasonCallCount(); i++ {
				_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(i)
				if outcome == pkg.FailedOutcome {
					failed = true
				}
			}
			Expect(failed).To(BeFalse(), "a delivered card must not be marked failed")
		},
	)

	It(
		"judges an overdue held card delivered this cycle by the fresh report without a notifier",
		func() {
			store := &mocks.AttentionStore{}
			held := answeredItem("item-1", "operator", pkg.Decision("allow"))
			held.State = pkg.OpenState
			old := libtime.DateTime(time.Now().Add(-10 * time.Minute))
			held.AnsweredAt = &old
			store.ReadBoardReturns(pkg.Items{held}, nil)
			store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
				"item-1": {ItemID: "item-1", Status: pkg.NeverAttemptedStatus},
			}, nil)
			store.DeliveryReturns(&pkg.DeliveryReport{
				ItemID: "item-1", Status: pkg.DeliveredStatus,
			}, nil)
			carrier := &recordingCarrier{verdict: pkg.DeliveryOK}
			job := pkg.NewAttentionWatcherJob(
				store, carrier, &fakeHeadlessDeliverer{}, time.Hour, libtime.NewCurrentDateTime(),
			)

			Expect(job.DeliverOnce(context.Background())).To(Succeed())

			Expect(carrier.calls).To(ConsistOf("item-1=allow"))
			Expect(store.ReopenAfterFailedDeliveryCallCount()).To(Equal(0),
				"without a notifier the snapshot is never trusted after the cycle's writes")
		},
	)
})
