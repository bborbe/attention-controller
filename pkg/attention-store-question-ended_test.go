// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// These specs pin CloseUndeliveredQuestionEnded on the REAL store: a held card
// (answered, undelivered) whose question provably ended is closed as
// `failed_closed` with the answer preserved, instead of retrying to the
// delivery bound and reopening a card nobody can ever answer. Measured
// 2026-12-16 on item 7fb12c2e… (pane 32 showed no open menu after the
// question's deadline passed).

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("CloseUndeliveredQuestionEnded", func() {
	var ctx context.Context
	var db libkv.DB
	var clock libtime.CurrentDateTime
	var store pkg.AttentionStore

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	pushHeld := func(dedupKey pkg.DedupKey) *pkg.Item {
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
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.State).To(Equal(pkg.OpenState), "the answer is held, not settled")
		Expect(answered.AnsweredAt).NotTo(BeNil())
		return answered
	}

	It("closes a held card as failed_closed and preserves the answer", func() {
		held := pushHeld("question-ended-1")

		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.QuestionClosedCloseReason))
		Expect(closed.AnswerDelivery).To(Equal(pkg.FailedClosedAnswerDelivery))
		Expect(closed.Decision).To(Equal(pkg.AllowDecision), "the answer stays on the closed card")
		Expect(closed.AnsweredAt).NotTo(BeNil())

		report, err := store.Delivery(ctx, held.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.FailedStatus))
		Expect(report.Carrier).To(Equal(pkg.QuestionEndedCarrier))

		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(board).NotTo(ContainElement(HaveField("ItemID", held.ItemID)))
	})

	It("is idempotent on an already-closed card", func() {
		held := pushHeld("question-ended-2")
		_, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		again, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(again.State).To(Equal(pkg.ClosedState))
	})

	It("never closes a card whose answer already delivered", func() {
		held := pushHeld("question-ended-3")
		_, err := store.RecordAttempt(
			ctx, held.ItemID, pkg.AttentionWatcherCarrier, pkg.DeliveredOutcome, "session-a",
		)
		Expect(err).To(BeNil())

		got, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState), "a delivered answer is not undelivered")
		Expect(got.AnswerDelivery).NotTo(Equal(pkg.FailedClosedAnswerDelivery))
	})

	// The second direction of the gate-already-resolved fix: an answer that never
	// reached the worker still records a loss. A `held` attempt is not a delivery
	// (the probe's LOSS_STATUSES includes `held`), so the question-ended close
	// still closes the card as failed_closed under watcher:question-ended.
	It("still records a loss when a held answer never reached the worker", func() {
		held := pushHeld("question-ended-held")
		_, err := store.RecordAttempt(
			ctx, held.ItemID, pkg.AttentionWatcherCarrier, pkg.HeldOutcome, "session-a",
		)
		Expect(err).To(BeNil())

		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.AnswerDelivery).To(Equal(pkg.FailedClosedAnswerDelivery))
		report, err := store.Delivery(ctx, held.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.FailedStatus))
		Expect(report.Carrier).To(Equal(pkg.QuestionEndedCarrier))
	})

	It("never closes a card whose answer the wrapper accepted", func() {
		held := pushHeld("question-ended-accepted")
		_, err := store.RecordAcceptance(
			ctx, held.ItemID, "headless", "req-1", "accepted", "",
		)
		Expect(err).To(BeNil())

		got, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState), "an accepted answer is inside the wrapper")
		Expect(got.AnswerDelivery).NotTo(Equal(pkg.FailedClosedAnswerDelivery))
	})

	It("never marks an ambiguous sent_unrecorded answer as failed", func() {
		held := pushHeld("question-ended-4")
		_, err := store.MarkSentUnrecorded(ctx, held.ItemID, held.AnsweredAt)
		Expect(err).To(BeNil())

		got, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(got.AnswerDelivery).To(Equal(pkg.SentUnrecordedAnswerDelivery))
	})

	It("refuses to close on a stale answered_at snapshot", func() {
		held := pushHeld("question-ended-5")
		stale := held.AnsweredAt.Add(libtime.Duration(-time.Second))

		got, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, &stale,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(got.AnswerDelivery).NotTo(Equal(pkg.FailedClosedAnswerDelivery))
	})

	It("leaves an unanswered open card for the plain close path", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "question-ended-6",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())

		got, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, nil,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("records the lost-answer candidate for a held card no arm ever looked at", func() {
		// ⚠️ countLostAnswer returns early while ClosedAt is nil, so calling it
		// before the close fields are set silently records no candidate. A held
		// card with no prior attempt record is exactly the lost-answer shape:
		// after the grace, the maintenance pass must count it.
		held := pushHeld("question-ended-lost-candidate")
		_, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, pkg.QuestionClosedCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		clock.SetNow(clock.Now().Add(libtime.Duration(2 * time.Hour)))
		_, err = store.SweepAnswered(ctx, libtime.Duration(2*time.Hour))
		Expect(err).To(BeNil())

		total, err := pkg.LoadLostAnswersTotal(ctx, db)
		Expect(err).To(BeNil())
		Expect(total).To(Equal(uint64(1)),
			"the question-ended close itself is not evidence an arm looked")
	})
})
