// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// ⚠️ The unbounded-retry defect measured 2026-12-04 lived on the HEADLESS path:
// two `answered` cards re-attempted every ~2 s after a resume 404 (79→91
// attempts in 25 s). `headlessAnswerDelivery.retry` has no backoff and a 404 is
// never terminal, so the loop ran until the process ended. These specs drive
// that real path — a wrapper answering `retry` — over several ticks, and pin
// the sticky-park clause on the watcher arm.

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("the headless attempt cap", func() {
	var (
		store    *mocks.AttentionStore
		wrapper  *fakeMessageWrapper
		delivery pkg.HeadlessAnswerDeliverer
		item     pkg.Item
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.RecordAttemptReturns(&pkg.DeliveryAttempt{}, nil)
		// A resume 404: DeliverMessage returns retry, never terminal.
		wrapper = &fakeMessageWrapper{verdicts: []pkg.DeliveryVerdict{pkg.DeliveryRetry}}
		contexts := &fakeAnswerContext{context: pkg.AnswerContext{Cwd: "/workspace"}}
		delivery = pkg.NewHeadlessAnswerDelivery(
			store, wrapper, contexts,
			fakeClock(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)),
		)
		item = headlessItem("item-1")
	})

	It("stops at the cap and marks the answer lost with its reason", func() {
		// Below the cap: every tick retries and is not terminal.
		for i := 0; i < pkg.HeadlessDeliveryRetryCap-1; i++ {
			Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeFalse())
		}
		// The cap tick is terminal.
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())

		// No further attempt after terminal.
		before := len(wrapper.delivered)
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(wrapper.delivered).To(HaveLen(before), "a terminal card must not be re-attempted")

		// The card is marked lost under the undeliverable carrier.
		found := false
		for i := 0; i < store.RecordAttemptCallCount(); i++ {
			_, _, carrier, outcome, _ := store.RecordAttemptArgsForCall(i)
			if carrier == pkg.AttentionWatcherUndeliverableCarrier &&
				outcome == pkg.FailedOutcome {
				found = true
			}
		}
		Expect(found).To(BeTrue(), "the answer must be marked lost at the cap")

		// ...and the arm's reason is on the record, not a bare marker.
		Expect(store.NoteAttemptReasonCallCount()).To(BeNumerically(">=", 1))
	})
})

var _ = Describe("the sticky park clause", func() {
	var (
		store   *mocks.AttentionStore
		carrier *recordingCarrier
		job     pkg.AttentionWatcherJob
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.RecordAttemptReturns(&pkg.DeliveryAttempt{}, nil)
		store.IsSessionLiveReturns(true)
		store.DeliveryParksReturns(map[pkg.ItemID]pkg.DeliveryPark{
			"item-1": {
				ItemID:   "item-1",
				Attempts: pkg.DeliveryAttemptParkThreshold,
				// Parked AFTER the answer, so the sticky clause reads it as the
				// park that ended THIS answer.
				ParkedAt: libtime.DateTime(time.Now().Add(time.Hour)),
			},
		}, nil)
		store.ReadBoardReturns(pkg.Items{
			answeredItem("item-1", "attention-board", pkg.AllowDecision),
		}, nil)
		carrier = &recordingCarrier{verdict: pkg.DeliveryOK}
		job = pkg.NewAttentionWatcherJob(
			store, carrier, &fakeHeadlessDeliverer{}, time.Hour, libtime.NewCurrentDateTime(),
		)
	})

	It("keeps a marker-carrying park sticky on a live session", func() {
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				ItemID:  pkg.ItemID("item-1"),
				Status:  pkg.FailedStatus,
				Carrier: pkg.AttentionWatcherUndeliverableCarrier,
			},
		}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		Expect(carrier.calls).To(BeEmpty(),
			"a park carrying the undeliverable marker must not revive on a live session")
	})

	It("re-opens a park without the marker when the session is live", func() {
		// A transient `refuse`/`no-pane` park: no undeliverable marker on record.
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				ItemID:  pkg.ItemID("item-1"),
				Status:  pkg.RetryingStatus,
				Carrier: pkg.AttentionWatcherCarrier,
			},
		}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		Expect(carrier.calls).To(HaveLen(1),
			"a transient park must still re-open on a live session (SC2)")
	})
})
