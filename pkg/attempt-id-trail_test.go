// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// Per-attempt diagnosability on delivery writes: every attempt carries its own
// id, and a write refused as superseded leaves one durable trail naming the
// attempt that lost and the answer that survived.
//
// ⚠️ The safety outcome is NOT under test here — pkg/answer-superseded-orders_test.go
// and pkg/answer-reopen_test.go pin it unchanged. These specs cover the additive
// trail only: a refusal that recorded nothing would still refuse correctly, so
// the refusal specs cannot see this defect.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("per-attempt id trail on delivery writes", func() {
	var ctx context.Context
	var store pkg.AttentionStore

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	pushPermission := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        dedupKey,
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	answerItem := func(item *pkg.Item, decision pkg.Decision) *libtime.DateTime {
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", decision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		answered, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(answered.AnsweredAt).NotTo(BeNil())
		return answered.AnsweredAt
	}

	It("gives every recorded attempt its own durable id", func() {
		item := pushPermission("gate-attempt-id")
		answeredAt := answerItem(item, pkg.AllowDecision)

		attempt, err := store.RecordAttemptForAnswer(
			ctx, item.ItemID, "approve-run:client", pkg.DeliveredOutcome, "", "",
			answeredAt,
		)
		Expect(err).To(BeNil())
		Expect(attempt.AttemptID).NotTo(BeEmpty())

		// A later write is a DIFFERENT attempt and carries a different id; the id
		// names a write, not the card.
		second, err := store.RecordAttemptForAnswer(
			ctx, item.ItemID, "supervisor:client", pkg.RetriedOutcome, "", "",
			answeredAt,
		)
		Expect(err).To(BeNil())
		Expect(second.AttemptID).NotTo(BeEmpty())
		Expect(second.AttemptID).NotTo(Equal(attempt.AttemptID))
	})

	It("leaves a refusal trail naming the attempt and the surviving answer", func() {
		item := pushPermission("gate-refusal-after-reanswer")
		firstAnsweredAt := answerItem(item, pkg.AllowDecision)

		_, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "", "delivery bound exceeded", firstAnsweredAt,
		)
		Expect(err).To(BeNil())

		secondAnsweredAt := answerItem(item, pkg.DenyDecision)
		Expect(secondAnsweredAt.Time().Equal(firstAnsweredAt.Time())).To(BeFalse())

		// The FIRST attempt's late confirmation lands, bound to the first answer.
		_, err = store.RecordAttemptForAnswer(
			ctx, item.ItemID, "approve-run:client", pkg.DeliveredOutcome, "", "",
			firstAnsweredAt,
		)
		Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))

		// The trail names both ids: which attempt was refused, and against what.
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Refused).To(HaveLen(1))
		refused := report.Refused[0]
		Expect(refused.AttemptID).NotTo(BeEmpty())
		Expect(refused.Carrier).To(Equal("approve-run:client"))
		Expect(refused.SupersededAnsweredAt).NotTo(BeNil())
		Expect(
			refused.SupersededAnsweredAt.Time().Equal(firstAnsweredAt.Time()),
		).To(BeTrue())
		Expect(refused.SurvivingAnsweredAt).NotTo(BeNil())
		Expect(
			refused.SurvivingAnsweredAt.Time().Equal(secondAnsweredAt.Time()),
		).To(BeTrue())

		// And the safety outcome is unchanged: the fresh answer survives.
		after, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(after.AnsweredAt).To(Equal(secondAnsweredAt))
		Expect(after.Decision).To(Equal(pkg.DenyDecision))
	})

	It("names no surviving answer when the refusal lands on a reopened card", func() {
		item := pushPermission("gate-refusal-after-reopen")
		firstAnsweredAt := answerItem(item, pkg.AllowDecision)

		_, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "", "delivery bound exceeded", firstAnsweredAt,
		)
		Expect(err).To(BeNil())

		_, err = store.RecordAttemptForAnswer(
			ctx, item.ItemID, "approve-run:client", pkg.DeliveredOutcome, "", "",
			firstAnsweredAt,
		)
		Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Refused).To(HaveLen(1))
		Expect(report.Refused[0].SurvivingAnsweredAt).To(BeNil())
		Expect(report.Refused[0].SupersededAnsweredAt).NotTo(BeNil())
	})

	It("keeps one record per refusal instead of overwriting the previous one", func() {
		item := pushPermission("gate-refusal-twice")
		firstAnsweredAt := answerItem(item, pkg.AllowDecision)

		_, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "", "delivery bound exceeded", firstAnsweredAt,
		)
		Expect(err).To(BeNil())

		_, err = store.RecordAttemptForAnswer(
			ctx, item.ItemID, "approve-run:client", pkg.DeliveredOutcome, "", "",
			firstAnsweredAt,
		)
		Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))
		_, err = store.RecordAttemptForAnswer(
			ctx, item.ItemID, "supervisor:client", pkg.DeliveredOutcome, "", "",
			firstAnsweredAt,
		)
		Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Refused).To(HaveLen(2))
		Expect(report.Refused[0].AttemptID).NotTo(Equal(report.Refused[1].AttemptID))
	})

	It("still validates an attempt record written before the id field existed", func() {
		legacy := pkg.DeliveryAttempt{
			ItemID:  pkg.ItemID("legacy-item"),
			Carrier: "approve-run:client",
			Outcome: pkg.DeliveredOutcome,
		}
		Expect(legacy.AttemptID).To(BeEmpty())
		Expect(legacy.Validate(ctx)).To(Succeed())
	})
})
