// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// ⚠️ The unbounded-retry defect measured 2026-12-04 lived on the HEADLESS path:
// two `answered` cards re-attempted every ~2 s after a resume 404 (79→91
// attempts in 25 s). The bound is a TIME floor (AttentionDeliveryBound), and the
// arm STOPS only when the session is PROVEN GONE (resume 404/410). A session
// that is merely transient — or resumable — is marked lost once so the operator
// sees it, but keeps retrying, so a live session still receives the answer.

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("the headless bound", func() {
	var (
		store    *mocks.AttentionStore
		wrapper  *fakeMessageWrapper
		clock    libtime.CurrentDateTime
		delivery pkg.HeadlessAnswerDeliverer
		item     pkg.Item
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		wrapper = &fakeMessageWrapper{verdicts: []pkg.DeliveryVerdict{pkg.DeliveryRetry}}
		contexts := &fakeAnswerContext{context: pkg.AnswerContext{Cwd: "/workspace"}}
		clock = libtime.NewCurrentDateTime()
		delivery = pkg.NewHeadlessAnswerDelivery(
			store, wrapper, contexts, clock,
			pkg.ResumeEvidenceOptions(GinkgoT(), headlessSessionID)...,
		)
		item = headlessItem("item-1")
	})

	It("keeps retrying inside the bound", func() {
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeFalse())
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeFalse())
	})

	It(
		"marks the answer lost past the bound but keeps retrying when the session is not proven gone",
		func() {
			wrapper.reasons = []string{"wrapper answered 503 to the message"}
			clock.SetNow(libtime.DateTime(
				item.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
			))
			Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeFalse(),
				"a transient failure must not end automatic delivery")

			found := false
			for i := 0; i < store.RecordAttemptWithReasonCallCount(); i++ {
				_, _, carrier, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(i)
				if carrier == pkg.AttentionWatcherUndeliverableCarrier &&
					outcome == pkg.FailedOutcome {
					found = true
				}
			}
			Expect(found).To(BeTrue(), "the operator must be told the answer is late")

			// A live session can still receive it.
			wrapper.verdicts = []pkg.DeliveryVerdict{pkg.DeliveryOK}
			Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		},
	)

	It("stops when the session is proven gone", func() {
		wrapper.reasons = []string{"resume refused with 404"}
		clock.SetNow(libtime.DateTime(
			item.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
		))
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		before := len(wrapper.delivered)
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(wrapper.delivered).To(HaveLen(before), "a gone session is not retried")
	})

	It("resets the state when the card is answered again", func() {
		wrapper.reasons = []string{"resume refused with 404"}
		clock.SetNow(libtime.DateTime(
			item.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
		))
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())

		newAt := libtime.DateTime(item.AnsweredAt.Time().Add(2 * pkg.AttentionDeliveryBound))
		reanswered := item
		reanswered.AnsweredAt = &newAt
		wrapper.verdicts = []pkg.DeliveryVerdict{pkg.DeliveryOK}
		Expect(delivery.DeliverHeadless(context.Background(), reanswered).Terminal).To(BeTrue())
		Expect(wrapper.delivered).To(HaveLen(2),
			"the new answer must be sent, not blocked by the old terminal state")
	})
})

var _ = Describe("a resumable refuse park re-opens", func() {
	It("marks the loss past the bound, then delivers when the session comes back", func() {
		ctx := context.Background()
		store := &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		store.IsSessionLiveReturns(true)
		store.DeliveryParksReturns(map[pkg.ItemID]pkg.DeliveryPark{}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.DeliveryReturns(&pkg.DeliveryReport{
			ItemID: pkg.ItemID("item-1"), Status: pkg.NeverAttemptedStatus,
		}, nil)

		item := answeredItem("item-1", "attention-board", pkg.AllowDecision)
		answeredAt := libtime.DateTime(time.Now().Add(-2 * pkg.AttentionDeliveryBound))
		item.AnsweredAt = &answeredAt
		store.ReadBoardReturns(pkg.Items{item}, nil)

		// The session can be resumed (CanResume true) but the wrapper is failing
		// transiently.
		wrapper := &fakeMessageWrapper{
			verdicts: []pkg.DeliveryVerdict{pkg.DeliveryRetry},
			reasons:  []string{"wrapper answered 503 to the message"},
		}
		headless := pkg.NewHeadlessAnswerDelivery(
			store, wrapper,
			&fakeAnswerContext{context: pkg.AnswerContext{Cwd: "/ws"}},
			libtime.NewCurrentDateTime(),
			pkg.ResumeEvidenceOptions(GinkgoT(), headlessSessionID)...,
		)
		carrier := &recordingCarrier{verdict: pkg.DeliveryRefuse}
		job := pkg.NewAttentionWatcherJob(
			store, carrier, headless, time.Hour, libtime.NewCurrentDateTime(),
		)

		// Tick 1 past the bound: the loss is marked, but the card is NOT terminal.
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		marked := false
		for i := 0; i < store.RecordAttemptWithReasonCallCount(); i++ {
			_, _, c, o, _, _ := store.RecordAttemptWithReasonArgsForCall(i)
			if c == pkg.AttentionWatcherUndeliverableCarrier && o == pkg.FailedOutcome {
				marked = true
			}
		}
		Expect(marked).To(BeTrue(), "the operator must see the answer is late")

		// The session comes back and the wrapper delivers. A park is cleared.
		store.DeliveryParksReturns(map[pkg.ItemID]pkg.DeliveryPark{
			"item-1": {ItemID: "item-1", Attempts: pkg.DeliveryAttemptParkThreshold},
		}, nil)
		wrapper.verdicts = []pkg.DeliveryVerdict{pkg.DeliveryOK}
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		delivered := false
		for i := 0; i < store.RecordAttemptWithReasonCallCount(); i++ {
			_, _, _, o, _, _ := store.RecordAttemptWithReasonArgsForCall(i)
			if o == pkg.DeliveredOutcome {
				delivered = true
			}
		}
		Expect(delivered).To(BeTrue(), "a live resumable session must still receive the answer")
		Expect(store.ClearDeliveryParkCallCount()).To(BeNumerically(">=", 1),
			"the park must be cleared so the card is not stuck")
	})
})
