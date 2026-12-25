// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal spec for the attempt-count cache invalidation: a close writer that
// updates the count record must invalidate the cached population so
// DeliveryAttemptCounts and DeliveryReports see the new reason.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attemptCountsCache invalidation by close writers", func() {
	const sessionID = "11111111-2222-4333-8444-555555555555"

	var (
		ctx   context.Context
		clock libtime.CurrentDateTime
		store AttentionStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		raw, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(raw.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		store = NewAttentionStore(
			raw,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	It("reflects the question-ended close writer's new reason on the next read", func() {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        "attempt-counts-cache-1",
			InterruptClass:  "pick",
			Payload:         "cache invalidation spec",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "yes", Recommended: true},
				{Label: "no"},
			},
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "yes"}, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptCount(
			ctx, pushed.ItemID, DeliveryRetry, "old reason",
		)
		Expect(err).To(BeNil())

		// Prime the cache through the same read DeliveryReports uses.
		counts, err := store.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts[pushed.ItemID].LastReason).To(Equal("old reason"))

		// RecordAttemptCount invalidates the cache after its own commit.
		_, err = store.RecordAttemptCount(
			ctx, pushed.ItemID, DeliveryRetry, "newer reason",
		)
		Expect(err).To(BeNil())
		updated, err := store.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(updated[pushed.ItemID].LastReason).To(Equal("newer reason"))
		Expect(updated[pushed.ItemID].Count).To(Equal(2))

		// The close writer updates the count record inside its own transaction.
		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, pushed.ItemID, NotOpenQuestionCloseReason, answered.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(ClosedState))

		after, err := store.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(after[pushed.ItemID].LastReason).To(
			ContainSubstring("question ended before the answer was delivered"),
			"the close writer invalidated the cached attempt-count population",
		)

		reports, err := store.DeliveryReports(ctx, Items{*closed})
		Expect(err).To(BeNil())
		Expect(reports[pushed.ItemID].Reason).To(
			ContainSubstring("question ended before the answer was delivered"),
		)
	})

	It("folds a committed count write and removal into the cache with no read transaction", func() {
		raw, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(raw.Close()).To(BeNil())
		})
		db := &countingTxnDB{DB: raw}
		countStore := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		)
		pushed, err := countStore.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        "attempt-counts-cache-delta",
			InterruptClass:  "pick",
			Payload:         "delta spec",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "yes", Recommended: true},
				{Label: "no"},
			},
		})
		Expect(err).To(BeNil())

		// Prime the cache, then write a count: the delta is applied, no View.
		_, err = countStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		views := db.views
		_, err = countStore.RecordAttemptCount(ctx, pushed.ItemID, DeliveryRetry, "first")
		Expect(err).To(BeNil())
		counts, err := countStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(db.views).To(Equal(views),
			"a committed count write is folded into the cached map with no read transaction")
		Expect(counts[pushed.ItemID].Count).To(Equal(1))

		// A removal (the park clear removes the count) is applied the same way.
		_, err = countStore.RecordAttemptCount(ctx, pushed.ItemID, DeliveryRetry, "second")
		Expect(err).To(BeNil())
		views = db.views
		Expect(countStore.ClearDeliveryPark(ctx, pushed.ItemID)).To(BeNil())
		after, err := countStore.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(db.views).To(Equal(views),
			"a committed count removal is folded into the cached map with no read transaction")
		Expect(after).NotTo(HaveKey(pushed.ItemID))
	})

	It("reflects the operator-dismissal close writer's new reason on the next read", func() {
		gate, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        "attempt-counts-cache-dismissal",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		// Prime the cache before the dismissal writes the count reason.
		_, err = store.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())

		closed, err := store.Close(ctx, gate.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(ClosedState))

		after, err := store.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(after[gate.ItemID].LastReason).To(
			ContainSubstring("operator dismissed a permission gate"),
			"the dismissal close writer invalidated the cached attempt-count population",
		)
	})
})
