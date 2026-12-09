// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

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

// The accepted phase and the attempt reason are the two facts a card needs to
// explain a delivery that has not settled: one stops the answer being posted
// twice, the other tells the operator WHY it did not land.
var _ = Describe("delivery acceptance and reason", func() {
	var ctx context.Context
	var db libkv.DB
	var now stdtime.Time

	store := func() pkg.AttentionStore {
		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
				return libtime.DateTime(now)
			}),
			libtime.Duration(15*60*1e9),
		)
	}

	push := func(attentionStore pkg.AttentionStore, dedupKey string) *pkg.Item {
		item, err := attentionStore.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("session-a"),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	BeforeEach(func() {
		ctx = context.Background()
		now = pkg.DeliveryTrailEpoch.Add(stdtime.Hour)
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	It("keeps the first acceptance across later writes", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		_, err := attentionStore.RecordAcceptance(
			ctx, item.ItemID, "headless", "req-1", "accepted", "",
		)
		Expect(err).To(BeNil())
		// A later acceptance naming a different request must not re-bind the
		// answer: the first write names the gate the answer was actually bound to.
		_, err = attentionStore.RecordAcceptance(
			ctx, item.ItemID, "headless", "req-2", "accepted again", "",
		)
		Expect(err).To(BeNil())

		report, err := attentionStore.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Accepted).NotTo(BeNil())
		Expect(report.Accepted.RequestID).To(Equal("req-1"))
	})

	It("reports an accepted answer as accepted, not as retrying or failed", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		_, err := attentionStore.RecordAcceptance(
			ctx, item.ItemID, "headless", "req-1", "accepted", "",
		)
		Expect(err).To(BeNil())

		report, err := attentionStore.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.AcceptedStatus))
	})

	It("still reports delivered once the release is confirmed", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		_, err := attentionStore.RecordAcceptance(
			ctx, item.ItemID, "headless", "req-1", "accepted", "",
		)
		Expect(err).To(BeNil())
		_, err = attentionStore.RecordAttempt(
			ctx, item.ItemID, "headless", pkg.DeliveredOutcome, "",
		)
		Expect(err).To(BeNil())

		report, err := attentionStore.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.DeliveredStatus))
		Expect(report.Accepted).NotTo(BeNil(), "the acceptance stays as evidence")
	})

	It("surfaces the attempt's own reason on the report", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		_, err := attentionStore.RecordAttemptWithReason(
			ctx, item.ItemID, "headless", pkg.FailedOutcome,
			"wrapper refused the answer (tier)", "",
		)
		Expect(err).To(BeNil())

		report, err := attentionStore.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Reason).To(Equal("wrapper refused the answer (tier)"))
	})

	It("falls back to the count record's reason when the attempt has none", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		// A failed attempt can no longer be stored without a reason, so the
		// fallback is exercised with a retried attempt, which may carry none.
		_, err := attentionStore.RecordAttempt(
			ctx, item.ItemID, "watcher", pkg.RetriedOutcome, "",
		)
		Expect(err).To(BeNil())
		_, err = attentionStore.RecordAttemptCount(
			ctx, item.ItemID, pkg.DeliveryRefuse, "no live process with a tty",
		)
		Expect(err).To(BeNil())

		report, err := attentionStore.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Reason).To(Equal("no live process with a tty"))
	})

	It("annotates the reason without incrementing the attempt count", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		count, err := attentionStore.RecordAttemptCount(
			ctx, item.ItemID, pkg.DeliveryNoPane, "no pane",
		)
		Expect(err).To(BeNil())
		Expect(count).To(Equal(1))

		Expect(attentionStore.NoteAttemptReason(
			ctx, item.ItemID, "wrapper refused the answer (tier)",
		)).To(Succeed())

		counts, err := attentionStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts[item.ItemID].Count).To(Equal(1),
			"annotating a reason must not look like another attempt")
		Expect(counts[item.ItemID].LastReason).To(Equal("wrapper refused the answer (tier)"))
	})

	It("serves the counts it returns and rebuilds after every write", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		// Prime the cache with the empty population.
		counts, err := attentionStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts).NotTo(HaveKey(item.ItemID))

		count, err := attentionStore.RecordAttemptCount(
			ctx, item.ItemID, pkg.DeliveryNoPane, "no pane",
		)
		Expect(err).To(BeNil())
		Expect(count).To(Equal(1))

		counts, err = attentionStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts[item.ItemID].Count).To(Equal(1),
			"the write that changed the count must drop the cached population")

		count, err = attentionStore.RecordAttemptCount(
			ctx, item.ItemID, pkg.DeliveryRetry, "retry",
		)
		Expect(err).To(BeNil())
		Expect(count).To(Equal(2))

		counts, err = attentionStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts[item.ItemID].Count).To(Equal(2),
			"a stale cache would still report the first attempt here")
	})

	It("drops the cache when a reason write or a park clear changes the counts", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		_, err := attentionStore.RecordAttemptCount(
			ctx, item.ItemID, pkg.DeliveryNoPane, "no pane",
		)
		Expect(err).To(BeNil())

		counts, err := attentionStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts[item.ItemID].LastReason).To(Equal("no pane"))

		Expect(attentionStore.NoteAttemptReason(
			ctx, item.ItemID, "wrapper refused the answer",
		)).To(Succeed())

		counts, err = attentionStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts[item.ItemID].LastReason).To(Equal("wrapper refused the answer"),
			"the reason write must drop the cached population")

		Expect(attentionStore.ClearDeliveryPark(ctx, item.ItemID)).To(Succeed())

		counts, err = attentionStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts).NotTo(HaveKey(item.ItemID),
			"clearing the park removes the count and must drop the cache")
	})
})
