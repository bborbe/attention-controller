// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("delivered attempt settles a held menu answer", func() {
	const sessionID = "11111111-2222-4333-8444-555555555555"

	var ctx context.Context
	var store pkg.AttentionStore

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	pushMenu := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:        pkg.ProducerID(sessionID),
			ProducerKind:      pkg.SessionProducerKind,
			ProvenanceClass:   pkg.HookProvenanceClass,
			LivenessRef:       pkg.LivenessRef("session:" + sessionID),
			DedupKey:          dedupKey,
			InterruptClass:    "pick",
			Payload:           "Pick a color?",
			AnswerMechanism:   pkg.MessageAnswerMechanism,
			Options:           pkg.AnswerOptions{{Label: "red"}, {Label: "green"}},
			AnswerCardinality: pkg.SingleAnswerCardinality,
			AskTool:           pkg.AskUserQuestionTool,
		})
		Expect(err).To(BeNil())
		return item
	}

	answer := func(itemID pkg.ItemID, value string) *pkg.Item {
		answered, err := store.Answer(
			ctx, itemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: value}, nil, nil,
		)
		Expect(err).To(BeNil())
		return answered
	}

	It("settles an open answered card on the menu hook's delivered attempt", func() {
		item := pushMenu("menu-delivered-settle")
		first := answer(item.ItemID, "red")

		attempt, err := store.RecordAttemptForAnswer(
			ctx,
			item.ItemID,
			"supervisor:menu-answer-hook",
			pkg.DeliveredOutcome,
			"",
			sessionID,
			first.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(attempt.Outcome).To(Equal(pkg.DeliveredOutcome))

		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState))
		Expect(settled.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))

		pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingDelivered))

		receipt, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(receipt).NotTo(BeNil())
		Expect(receipt.Carrier).To(Equal(pkg.AnswerConsumedByDelivery))
	})

	It("refuses a delivered attempt for a superseded answer and settles nothing", func() {
		item := pushMenu("menu-delivered-superseded")
		first := answer(item.ItemID, "red")
		Expect(first.AnsweredAt).NotTo(BeNil())

		_, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "", "delivery bound exceeded", first.AnsweredAt,
		)
		Expect(err).To(BeNil())
		second := answer(item.ItemID, "green")
		Expect(second.AnsweredAt).NotTo(BeNil())
		Expect(second.AnsweredAt.Time().Equal(first.AnsweredAt.Time())).To(BeFalse())

		_, err = store.RecordAttemptForAnswer(
			ctx, item.ItemID, "supervisor:menu-answer-hook", pkg.DeliveredOutcome, "", sessionID,
			first.AnsweredAt,
		)
		Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))

		still, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(still.State).To(Equal(pkg.OpenState))
		Expect(still.AnswerDelivery).To(BeEmpty())

		receipt, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(receipt).To(BeNil())
	})

	It("leaves an open answered card unchanged for another carrier's delivered attempt", func() {
		item := pushMenu("menu-other-carrier-delivered")
		first := answer(item.ItemID, "red")

		_, err := store.RecordAttemptForAnswer(
			ctx, item.ItemID, "supervisor:other", pkg.DeliveredOutcome, "", sessionID,
			first.AnsweredAt,
		)
		Expect(err).To(BeNil())

		still, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(still.State).To(Equal(pkg.OpenState))
		Expect(still.AnswerDelivery).To(BeEmpty())

		pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting))

		receipt, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(receipt).To(BeNil())
	})

	It(
		"leaves an open answered card unchanged when the hook's attempt names no generation",
		func() {
			item := pushMenu("menu-hook-no-generation")
			answer(item.ItemID, "red")

			_, err := store.RecordAttemptForAnswer(
				ctx,
				item.ItemID,
				"supervisor:menu-answer-hook",
				pkg.DeliveredOutcome,
				"",
				sessionID,
				nil,
			)
			Expect(err).To(BeNil())

			still, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(still.State).To(Equal(pkg.OpenState))
			Expect(still.AnswerDelivery).To(BeEmpty())

			receipt, err := store.AnswerConsumptionFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(receipt).To(BeNil())
		},
	)

	It("settles nothing on a failed attempt", func() {
		item := pushMenu("menu-failed-no-settle")
		answer(item.ItemID, "red")

		_, err := store.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			"supervisor:menu-answer-hook",
			pkg.FailedOutcome,
			"menu closed",
			sessionID,
		)
		Expect(err).To(BeNil())

		still, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(still.State).To(Equal(pkg.OpenState))
		Expect(still.AnswerDelivery).To(BeEmpty())

		receipt, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(receipt).To(BeNil())
	})
})
