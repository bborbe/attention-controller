// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"
	"sync"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

type endedQuestionChecker struct {
	reason pkg.CloseReason
	ended  bool
}

func (c endedQuestionChecker) QuestionEnded(_ context.Context, _ pkg.Item) (pkg.CloseReason, bool) {
	return c.reason, c.ended
}

type switchableEndedChecker struct {
	mu     sync.Mutex
	reason pkg.CloseReason
	ended  bool
}

func (c *switchableEndedChecker) set(reason pkg.CloseReason, ended bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reason = reason
	c.ended = ended
}

func (c *switchableEndedChecker) QuestionEnded(_ context.Context, _ pkg.Item) (pkg.CloseReason, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reason, c.ended
}

var _ = Describe("Answer on a question that already ended", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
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
			pkg.WithQuestionEndedChecker(endedQuestionChecker{
				reason: pkg.QuestionTimedOutCloseReason,
				ended:  true,
			}),
		)
	})

	pushQuestion := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        "question-1",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "Pick a color?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
			QuestionID:      "tu-1",
			Options:         pkg.AnswerOptions{{Label: "Red"}, {Label: "Green"}},
		})
		Expect(err).To(BeNil())
		return item
	}

	It("does not deliver the answer and closes failed_closed with the reason", func() {
		item := pushQuestion()

		answered, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Red"},
			nil,
			nil,
		)
		Expect(stderrors.Is(err, pkg.ErrQuestionEnded)).To(BeTrue())
		var endedErr *pkg.QuestionEndedError
		Expect(stderrors.As(err, &endedErr)).To(BeTrue())
		Expect(endedErr.Reason).To(Equal(pkg.QuestionTimedOutCloseReason))
		Expect(answered.State).To(Equal(pkg.ClosedState))
		Expect(answered.AnswerDelivery).To(Equal(pkg.FailedClosedAnswerDelivery))
		Expect(answered.CloseReason).To(Equal(pkg.QuestionTimedOutCloseReason))

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.FailedStatus))
		Expect(report.Carrier).To(Equal(pkg.AnswerQuestionEndedCarrier))
		Expect(report.Reason).To(ContainSubstring("question_timed_out"))
	})

	It("accepts the answer normally when the question is still open", func() {
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		db2, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db2.Close()).To(BeNil())
		})
		openStore := pkg.NewAttentionStore(
			db2,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithQuestionEndedChecker(endedQuestionChecker{ended: false}),
		)
		item, err := openStore.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        "question-2",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "Pick a color?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
			QuestionID:      "tu-2",
			Options:         pkg.AnswerOptions{{Label: "Red"}, {Label: "Green"}},
		})
		Expect(err).To(BeNil())

		answered, err := openStore.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Red"},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		Expect(
			answered.State,
		).To(Equal(pkg.OpenState), "a live question holds the answer for delivery")
		Expect(answered.AnsweredAt).NotTo(BeNil())
	})

	It("keeps an already-answered card unchanged and refuses a second answer", func() {
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		db2, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db2.Close()).To(BeNil())
		})
		checker := &switchableEndedChecker{}
		guardStore := pkg.NewAttentionStore(
			db2,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithQuestionEndedChecker(checker),
		)
		item, err := guardStore.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        "question-guard",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "Pick a color?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
			QuestionID:      "tu-guard",
			Options:         pkg.AnswerOptions{{Label: "Red"}, {Label: "Green"}},
		})
		Expect(err).To(BeNil())

		first, err := guardStore.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Red"}, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(first.AnsweredAt).NotTo(BeNil())

		checker.set(pkg.QuestionTimedOutCloseReason, true)
		_, err = guardStore.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Green"}, nil, nil,
		)
		Expect(err).NotTo(BeNil(), "a second answer must not overwrite the first")

		stored, err := guardStore.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
		Expect(stored.AnsweredAt).NotTo(BeNil())
		Expect(stored.Answer).NotTo(BeNil())
		Expect(stored.Answer.Value).To(Equal("Red"))
		Expect(stored.AnswerDelivery).NotTo(Equal(pkg.FailedClosedAnswerDelivery))
		Expect(stored.CloseReason).To(BeEmpty())
	})
})
