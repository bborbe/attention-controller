// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// These specs pin the watcher half of SC2: the carrier's ambiguous
// "delivery uncertain" verdict (typed, may have submitted, no proof) is marked
// `sent_unrecorded` and NOT reopened as failed, while a "no keystroke sent"
// reason is a genuine non-delivery and still reopens. The store half lives in
// attention-store-sent-unrecorded_test.go.

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("attention watcher sent_unrecorded", func() {
	var (
		store   *mocks.AttentionStore
		carrier *recordingCarrier
		job     pkg.AttentionWatcherJob
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		// A `failed` report under the undeliverable carrier is what the reopen
		// predicate accepts for a genuine non-delivery; a `retrying` report is a
		// recoverable blocker under SC5 and never reopens, so the control spec
		// could not tell a working reopen from a broken one with it.
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				Status:  pkg.FailedStatus,
				Carrier: pkg.AttentionWatcherUndeliverableCarrier,
			},
		}, nil)
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		carrier = &recordingCarrier{verdict: pkg.DeliveryRetry}
		job = pkg.NewAttentionWatcherJob(
			store, carrier, &fakeHeadlessDeliverer{}, time.Hour, libtime.NewCurrentDateTime(),
		)
	})

	// oldAnsweredItem is an answered card whose answer is past AttentionDeliveryBound,
	// so the reopen half of the bound is reachable.
	oldAnsweredItem := func() pkg.Item {
		item := answeredItem("item-1", "attention-board", pkg.Decision("allow"))
		old := libtime.DateTime(item.AnsweredAt.Time().Add(-10 * time.Minute))
		item.AnsweredAt = &old
		return item
	}

	It(
		"marks an ambiguous 'delivery uncertain' reason sent_unrecorded and does NOT reopen",
		func() {
			carrier.reason = "pane 693 no longer holds the typed line and the transcript does not show it — delivery uncertain"
			store.ReadBoardReturns(pkg.Items{oldAnsweredItem()}, nil)

			Expect(job.DeliverOnce(context.Background())).To(Succeed())

			Expect(store.MarkSentUnrecordedCallCount()).To(Equal(1))
			_, itemID, _ := store.MarkSentUnrecordedArgsForCall(0)
			Expect(itemID).To(Equal(pkg.ItemID("item-1")))
			// ⚠️ The ambiguous delivery must NOT be reopened as failed.
			Expect(store.ReopenAfterFailedDeliveryCallCount()).To(Equal(0))
		},
	)

	It("reopens a 'no keystroke sent' reason as a genuine non-delivery", func() {
		carrier.reason = "pane 693 holds this answer unsubmitted — delivery uncertain, no keystroke sent"
		store.ReadBoardReturns(pkg.Items{oldAnsweredItem()}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		// ⚠️ A provable non-delivery is not "sent_unrecorded" — it reopens.
		Expect(store.MarkSentUnrecordedCallCount()).To(Equal(0))
		Expect(store.ReopenAfterFailedDeliveryCallCount()).To(Equal(1))
	})

	It("never reopens a card already marked sent_unrecorded, even past the bound", func() {
		item := oldAnsweredItem()
		item.AnswerDelivery = pkg.SentUnrecordedAnswerDelivery
		carrier.reason = "pane 693 no longer holds the typed line and the transcript does not show it — delivery uncertain"
		store.ReadBoardReturns(pkg.Items{item}, nil)
		store.DeliveryReturns(&pkg.DeliveryReport{Status: pkg.RetryingStatus}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		// ⚠️ The bound must not reopen a card whose answer may have arrived.
		Expect(store.ReopenAfterFailedDeliveryCallCount()).To(Equal(0))
	})
})
