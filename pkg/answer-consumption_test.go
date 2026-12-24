// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// These specs pin SC2 and SC4 of [[A Board Answer Is Consumed Once Whether the
// Session Polls It or Has It Pushed]]: a producer claims the item's current
// answer generation and gets a lease (concurrent claims yield one lease), a
// consume records the durable receipt and settles the card in one transaction,
// and a concurrent claim/consume and pane delivery converge on exactly one
// consumption receipt and one settled card.

import (
	"context"
	"errors"
	"sync"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("AnswerConsumption", func() {
	const sessionID = "5537e816-a008-4c6a-896e-fb2b3a8d11ea"

	var ctx context.Context
	var store pkg.AttentionStore
	var now libtime.DateTime

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		now = libtime.NewCurrentDateTime().Now()
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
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
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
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

	It("yields one lease under concurrent claims from the same session", func() {
		item := pushPick("consume-concurrent-same")
		answered := answer(item.ItemID, "the board")

		const workers = 8
		claims := make([]*pkg.AnswerClaimGrant, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				claims[idx], errs[idx] = store.ClaimAnswer(
					ctx, item.ItemID, answered.AnswerID, sessionID,
				)
			}(i)
		}
		wg.Wait()

		tokens := make(map[string]struct{})
		for i := 0; i < workers; i++ {
			Expect(errs[i]).To(BeNil())
			Expect(claims[i]).NotTo(BeNil())
			tokens[claims[i].Claim.ClaimToken] = struct{}{}
		}
		Expect(tokens).To(HaveLen(1), "concurrent claims must yield exactly one lease")
	})

	It("refuses every loser when different sessions race for the claim", func() {
		item := pushPick("consume-concurrent-other")
		answered := answer(item.ItemID, "the board")

		// A second session is not the answer's target, so it is refused on the
		// session check before the lease race is even relevant.
		claim, err := store.ClaimAnswer(
			ctx, item.ItemID, answered.AnswerID, "11111111-1111-4111-8111-111111111111",
		)
		Expect(err).To(MatchError(pkg.ErrAnswerClaimSession))
		Expect(claim).To(BeNil())
	})

	It("records the receipt and settles the card on consume", func() {
		item := pushPick("consume-settle")
		answered := answer(item.ItemID, "the board")

		claim, err := store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(BeNil())
		Expect(claim.Claim.ClaimToken).NotTo(BeEmpty())

		receipt, err := store.ConsumeAnswer(
			ctx, item.ItemID, answered.AnswerID, claim.Claim.ClaimToken,
		)
		Expect(err).To(BeNil())
		Expect(receipt.AnswerID).To(Equal(answered.AnswerID))
		Expect(receipt.SessionID).To(Equal(sessionID))
		Expect(receipt.Carrier).To(Equal(pkg.AnswerConsumedByClaim))

		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState))
		Expect(settled.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))

		pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingDelivered))

		stored, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored).NotTo(BeNil())
		Expect(stored.AnswerID).To(Equal(answered.AnswerID))

		// A repeat consume returns the previous receipt and changes nothing.
		repeat, err := store.ConsumeAnswer(
			ctx, item.ItemID, answered.AnswerID, claim.Claim.ClaimToken,
		)
		Expect(err).To(BeNil())
		Expect(repeat.AnswerID).To(Equal(receipt.AnswerID))
		Expect(repeat.Carrier).To(Equal(receipt.Carrier))
		Expect(repeat.ConsumedAt.Time().Equal(receipt.ConsumedAt.Time())).To(BeTrue())
	})

	// SC2: the receipt and the settlement commit TOGETHER. A settlement step
	// that aborts inside the consume transaction rolls the whole transaction
	// back — no receipt, card still unsettled — and a later consume records both.
	It("writes no receipt and leaves the card unsettled when the settlement step aborts", func() {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		failSettle := true
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithConsumeSettleWriteHook(func() error {
				if failSettle {
					return errors.New("injected settlement failure")
				}
				return nil
			}),
		)

		item := pushPick("consume-settle-failure")
		answered := answer(item.ItemID, "the board")
		claim, err := store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(BeNil())

		_, err = store.ConsumeAnswer(
			ctx, item.ItemID, answered.AnswerID, claim.Claim.ClaimToken,
		)
		Expect(err).To(HaveOccurred())

		receipt, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(receipt).To(BeNil(),
			"the receipt must roll back with the aborted consume transaction")
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState), "the card stays held, not settled")
		Expect(got.AnswerDelivery).To(BeEmpty())
		pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting),
			"the pending-delivery entry is not marked delivered")

		// The same claim is still live (the abort rolled back the claim removal),
		// and a succeeding consume records the receipt and the settlement together.
		failSettle = false
		receipt, err = store.ConsumeAnswer(
			ctx, item.ItemID, answered.AnswerID, claim.Claim.ClaimToken,
		)
		Expect(err).To(BeNil())
		Expect(receipt.AnswerID).To(Equal(answered.AnswerID))
		stored, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored).NotTo(BeNil())
		Expect(stored.AnswerID).To(Equal(answered.AnswerID))
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState))
		Expect(settled.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))
		pending, err = store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingDelivered))
	})

	It("refuses a consume with a wrong token and leaves the card unsettled", func() {
		item := pushPick("consume-wrong-token")
		answered := answer(item.ItemID, "the board")
		_, err := store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(BeNil())

		_, err = store.ConsumeAnswer(ctx, item.ItemID, answered.AnswerID, "not-the-token")
		Expect(err).To(MatchError(pkg.ErrAnswerClaimMismatch))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(got.AnsweredAt).NotTo(BeNil())
		stored, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored).To(BeNil())
	})

	It("refuses a stale receipt against a revised answer", func() {
		item := pushPick("consume-revised")
		answered := answer(item.ItemID, "the board")
		claim, err := store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(BeNil())

		// Reopen and re-answer: a fresh generation with a new answer id.
		_, err = store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "attempt-1", "delivery failed", answered.AnsweredAt,
		)
		Expect(err).To(BeNil())
		revised := answer(item.ItemID, "the tab")
		Expect(revised.AnswerID).NotTo(Equal(answered.AnswerID))

		// The old receipt cannot settle the revised answer.
		_, err = store.ConsumeAnswer(ctx, item.ItemID, answered.AnswerID, claim.Claim.ClaimToken)
		Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))
		// Nor can a claim name the superseded generation.
		_, err = store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))

		// The revised answer can be claimed and consumed with a new token.
		revisedClaim, err := store.ClaimAnswer(ctx, item.ItemID, revised.AnswerID, sessionID)
		Expect(err).To(BeNil())
		Expect(revisedClaim.Claim.ClaimToken).NotTo(Equal(claim.Claim.ClaimToken))
		receipt, err := store.ConsumeAnswer(
			ctx, item.ItemID, revised.AnswerID, revisedClaim.Claim.ClaimToken,
		)
		Expect(err).To(BeNil())
		Expect(receipt.AnswerID).To(Equal(revised.AnswerID))
	})

	It("refuses an expired lease and lets a fresh claim take over", func() {
		item := pushPick("consume-expired")
		answered := answer(item.ItemID, "the board")
		first, err := store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(BeNil())

		now = libtime.DateTime(now.Time().Add(10 * time.Minute))

		_, err = store.ConsumeAnswer(ctx, item.ItemID, answered.AnswerID, first.Claim.ClaimToken)
		Expect(err).To(MatchError(pkg.ErrAnswerClaimExpired))

		second, err := store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(BeNil())
		Expect(second.Claim.ClaimToken).NotTo(Equal(first.Claim.ClaimToken))
		receipt, err := store.ConsumeAnswer(
			ctx, item.ItemID, answered.AnswerID, second.Claim.ClaimToken,
		)
		Expect(err).To(BeNil())
		Expect(receipt.AnswerID).To(Equal(answered.AnswerID))
	})

	It("records one receipt when a pane delivery settles the card", func() {
		item := pushPick("consume-pane-delivery")
		answered := answer(item.ItemID, "the board")

		settled, err := store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState))

		receipt, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(receipt).NotTo(BeNil())
		Expect(receipt.AnswerID).To(Equal(answered.AnswerID))
		Expect(receipt.Carrier).To(Equal(pkg.AnswerConsumedByDelivery))
	})

	It("converges on one receipt under concurrent claim/consume and pane delivery", func() {
		item := pushPick("consume-race")
		answered := answer(item.ItemID, "the board")
		claim, err := store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(BeNil())

		var wg sync.WaitGroup
		var consumeErr, settleErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, consumeErr = store.ConsumeAnswer(
				ctx, item.ItemID, answered.AnswerID, claim.Claim.ClaimToken,
			)
		}()
		go func() {
			defer wg.Done()
			_, settleErr = store.SettleAnswer(ctx, item.ItemID)
		}()
		wg.Wait()
		Expect(consumeErr).To(BeNil())
		Expect(settleErr).To(BeNil())

		receipt, err := store.AnswerConsumptionFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(receipt).NotTo(BeNil())
		Expect(receipt.AnswerID).To(Equal(answered.AnswerID))

		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState))
	})
})
