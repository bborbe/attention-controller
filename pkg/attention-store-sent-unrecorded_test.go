// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// These specs pin MarkSentUnrecorded on the REAL store: an answer that was typed
// (and may have submitted) but whose outcome is unrecorded is marked
// `sent_unrecorded` and stays answerable — it is NOT reopened as failed. This is
// the store half of SC2; the watcher half (isUncertainDelivery → the mark) lives
// in attention-watcher-sent-unrecorded_test.go.
//
// See [[Attention Item Schema]] § Delivery attempts → The reopen contract.

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("MarkSentUnrecorded", func() {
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

	answerHeld := func(item *pkg.Item) *pkg.Item {
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.AnsweredAt).NotTo(BeNil())
		return answered
	}

	It("marks a held answer sent_unrecorded and does not reopen it", func() {
		item := pushPermission("gate-sent-unrecorded")
		answered := answerHeld(item)

		marked, err := store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())

		Expect(marked.AnswerDelivery).To(Equal(pkg.SentUnrecordedAnswerDelivery))
		// ⚠️ NOT reopened: answered_at is preserved, so the card still reads as
		// answered (held) and no second answer is invited before reconciliation.
		Expect(marked.AnsweredAt).NotTo(BeNil())
		Expect(marked.State).To(Equal(pkg.OpenState))
		Expect(marked.AnsweredBy).To(Equal("attention-board"))
	})

	It("is a no-op on a card with no answer", func() {
		item := pushPermission("gate-no-answer")
		marked, err := store.MarkSentUnrecorded(ctx, item.ItemID, nil)
		Expect(err).To(BeNil())
		Expect(marked.AnswerDelivery).To(BeEmpty())
	})

	It("is a compare-and-set: a stale answered_at is a no-op", func() {
		item := pushPermission("gate-stale")
		answered := answerHeld(item)
		stale := libtime.DateTime(answered.AnsweredAt.Time().Add(-time.Minute))

		marked, err := store.MarkSentUnrecorded(ctx, item.ItemID, &stale)
		Expect(err).To(BeNil())
		Expect(marked.AnswerDelivery).To(BeEmpty())
	})

	It("never downgrades a delivered card", func() {
		item := pushPermission("gate-delivered")
		answerHeld(item)
		_, err := store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())
		answered, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(answered.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))

		marked, err := store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())
		Expect(marked.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))
	})

	It("is idempotent", func() {
		item := pushPermission("gate-idempotent")
		answered := answerHeld(item)
		first, err := store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())
		second, err := store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())
		Expect(second.AnswerDelivery).To(Equal(pkg.SentUnrecordedAnswerDelivery))
		Expect(second.AnsweredAt).To(Equal(first.AnsweredAt))
	})
})
