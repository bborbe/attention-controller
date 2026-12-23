// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// These specs pin SC1 of [[A Board Answer Is Consumed Once Whether the Session
// Polls It or Has It Pushed]]: an answer carries an immutable answer id that is
// stable across delivery retries and differs after a revision, so a receipt
// naming the id names exactly one decision.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("AnswerID", func() {
	var ctx context.Context
	var store pkg.AttentionStore
	var clock libtime.CurrentDateTimeGetter

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		clock = libtime.NewCurrentDateTime()
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	pushPick := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			DedupKey:        dedupKey,
			InterruptClass:  "pick",
			Payload:         "Which surface should the answer land on?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "the board", Recommended: true},
				{Label: "the tab"},
			},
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

	It("generates an immutable answer id that survives a retry and changes on a revision", func() {
		item := pushPick("answer-id-stable")
		answered := answer(item.ItemID, "the board")
		Expect(answered.AnswerID).NotTo(BeEmpty())
		firstID := answered.AnswerID

		pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.AnswerID).To(Equal(firstID))

		// A delivery retry resets the schedule and must keep the same answer id.
		now := clock.Now()
		Expect(store.SetPendingDeliveryWaiting(
			ctx, item.ItemID, pkg.PendingReasonDelivering, "", &now,
		)).To(BeNil())
		retried, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(retried.AnswerID).To(Equal(firstID))
		pending, err = store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending.AnswerID).To(Equal(firstID))

		// A revision (reopen + re-answer) is a fresh answer generation and gets a
		// new answer id, so a stale receipt cannot settle the revised answer.
		reopened, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "attempt-1", "delivery failed", retried.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(reopened.FailedAnswer).NotTo(BeNil())
		Expect(reopened.FailedAnswer.AnswerID).To(Equal(firstID))

		revised := answer(item.ItemID, "the tab")
		Expect(revised.AnswerID).NotTo(BeEmpty())
		Expect(revised.AnswerID).NotTo(Equal(firstID))

		revisedPending, err := store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(revisedPending.AnswerID).To(Equal(revised.AnswerID))
	})

	It("keeps the stored answer id on a permission card's settle", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "answer-id-permission",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		answered, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(answered.AnswerID).NotTo(BeEmpty())

		settled, err := store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.AnswerID).To(Equal(answered.AnswerID))
	})
})
