// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// These specs pin the reopen contract on the REAL store: an answer whose
// delivery failed while the question was still open returns the card to the
// answerable set, keeps the failed answer, and can be answered again. They are
// the store half of SC1/SC2/SC3; the watcher half lives in
// attention-watcher-job_test.go, and the arm-close path (unchanged) lives in
// attention-store-close_test.go.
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

var _ = Describe("ReopenAfterFailedDelivery", func() {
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

	It("returns an answered card to the answerable set and keeps the failed answer", func() {
		item := pushPermission("gate-answered")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		// Settle it so the starting state is `answered`, not held.
		_, err = store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())
		answered, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(answered.AnsweredAt).NotTo(BeNil())
		Expect(answered.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))

		reopened, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "attempt-1", "pane 693 composer is unknown", answered.AnsweredAt,
		)
		Expect(err).To(BeNil())

		// The card is open and answerable again.
		Expect(reopened.State).To(Equal(pkg.OpenState))
		Expect(reopened.AnsweredAt).To(BeNil())
		Expect(reopened.AnsweredBy).To(BeEmpty())
		Expect(reopened.Decision).To(BeEmpty())

		// The failure field and the preserved answer say what happened.
		Expect(reopened.AnswerDelivery).To(Equal(pkg.FailedReturnedAnswerDelivery))
		Expect(reopened.FailedAnswer).NotTo(BeNil())
		Expect(reopened.FailedAnswer.Value).To(Equal("allow"))
		Expect(reopened.FailedAnswer.AnsweredBy).To(Equal("attention-board"))
		Expect(reopened.FailedAnswer.AttemptID).To(Equal("attempt-1"))
		Expect(reopened.FailedAnswer.Reason).To(Equal("pane 693 composer is unknown"))

		// The card is back in the open view.
		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(board).To(ContainElement(HaveField("ItemID", item.ItemID)))
	})

	It("returns a held card to the answerable set", func() {
		item := pushPermission("gate-held")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.State).To(Equal(pkg.OpenState))
		Expect(held.AnsweredAt).NotTo(BeNil())

		reopened, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "attempt-2", "delivery bound exceeded", held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(reopened.State).To(Equal(pkg.OpenState))
		Expect(reopened.AnsweredAt).To(BeNil())
		Expect(reopened.AnswerDelivery).To(Equal(pkg.FailedReturnedAnswerDelivery))
		Expect(reopened.FailedAnswer).NotTo(BeNil())
		Expect(reopened.FailedAnswer.Value).To(Equal("allow"))
	})

	It("lets a reopened card be answered again", func() {
		item := pushPermission("gate-reanswer")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		_, err = store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "attempt-3", "retry bound", held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		// A second answer starts a fresh delivery: a new answered_at.
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.DenyDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.State).To(Equal(pkg.OpenState))
		Expect(answered.AnsweredAt).NotTo(BeNil())
		Expect(answered.Decision).To(Equal(pkg.DenyDecision))
		// The reopen's failure record is CLEARED by the fresh answer, so the card
		// does not stay flagged undeliverable with a stale reason.
		Expect(answered.AnswerDelivery).To(BeEmpty())
		Expect(answered.FailedAnswer).To(BeNil())
	})

	It("clears the attempt count and park so the second answer starts fresh (SC3)", func() {
		item := pushPermission("gate-fresh-attempt")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())

		// The first answer accumulated retries and a park.
		_, err = store.RecordAttemptCount(ctx, item.ItemID, pkg.DeliveryRetry, "composer busy")
		Expect(err).To(BeNil())
		Expect(store.ParkDelivery(ctx, pkg.DeliveryPark{
			ItemID:   item.ItemID,
			Verdict:  pkg.DeliveryRetry,
			Reason:   "composer busy",
			Attempts: 1,
		})).To(Succeed())

		_, err = store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "attempt-3", "retry bound", held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		counts, err := store.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		_, hasCount := counts[item.ItemID]
		Expect(hasCount).To(BeFalse(), "the reopened card must not inherit the attempt count")
		parks, err := store.DeliveryParks(ctx)
		Expect(err).To(BeNil())
		_, hasPark := parks[item.ItemID]
		Expect(hasPark).To(BeFalse(), "the reopened card must not inherit the park")
	})

	It("refuses to clear an answer when the observed answered_at does not match", func() {
		item := pushPermission("gate-stale")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.AnsweredAt).NotTo(BeNil())

		// A stale snapshot carries an OLDER answered_at than the stored one — the
		// shape a delivery cycle that raced a fresher answer would pass.
		stale := libtime.DateTime(held.AnsweredAt.Time().Add(-time.Minute))
		result, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "attempt-stale", "stale", &stale,
		)
		Expect(err).To(BeNil())
		Expect(result.State).To(Equal(pkg.OpenState))
		Expect(result.AnsweredAt).NotTo(BeNil(), "the fresher answer must survive a stale reopen")
		Expect(result.Decision).To(Equal(pkg.AllowDecision))
	})

	It("is a no-op on an open card that carries no answer", func() {
		item := pushPermission("gate-unanswered")
		result, err := store.ReopenAfterFailedDelivery(ctx, item.ItemID, "", "noop", nil)
		Expect(err).To(BeNil())
		Expect(result.State).To(Equal(pkg.OpenState))
		Expect(result.AnsweredAt).To(BeNil())
		Expect(result.AnswerDelivery).To(BeEmpty())
		Expect(result.FailedAnswer).To(BeNil())
	})

	It("never reopens a closed card", func() {
		item := pushPermission("gate-closed")
		_, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())

		result, err := store.ReopenAfterFailedDelivery(ctx, item.ItemID, "", "noop", nil)
		Expect(err).To(BeNil())
		Expect(result.State).To(Equal(pkg.ClosedState))
		Expect(result.AnswerDelivery).To(BeEmpty())
	})

	It("never reopens a card whose answer already delivered", func() {
		// The incident: the arm that ran the command records `delivered`, and the
		// delivery arm's later reopen must not clear the answer and re-offer an
		// already-run command (measured 2026-12-04 on card 2eda8418).
		item := pushPermission("gate-delivered")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.AnsweredAt).NotTo(BeNil())
		_, err = store.RecordAttempt(
			ctx, item.ItemID, "approve-run:client", pkg.DeliveredOutcome, "",
		)
		Expect(err).To(BeNil())

		result, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "", "delivery bound exceeded", held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		// The card is NOT reopened: it keeps its answer and its hold.
		Expect(result.State).To(Equal(pkg.OpenState))
		Expect(
			result.AnsweredAt,
		).NotTo(BeNil(), "the delivered answer must survive the reopen attempt")
		Expect(result.AnswerDelivery).To(BeEmpty())
		Expect(result.FailedAnswer).To(BeNil())
	})

	It("refuses a receipt bound to an answer the card no longer carries", func() {
		item := pushPermission("gate-superseded")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.AnsweredAt).NotTo(BeNil())

		// The card is reopened (its answer cleared) before the receipt commits.
		_, err = store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "", "delivery bound exceeded", held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		// A receipt bound to the now-cleared answer must not settle the card.
		_, err = store.RecordAttemptForAnswer(
			ctx, item.ItemID, "approve-run:client", pkg.DeliveredOutcome, "", "",
			held.AnsweredAt,
		)
		Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))
	})
})
