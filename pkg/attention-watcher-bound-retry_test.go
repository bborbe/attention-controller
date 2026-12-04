// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// ⚠️ The unbounded-retry defect measured 2026-12-04: two `answered` cards sat
// at `retrying`, re-attempted every ~2 s after a 404, 79→91 attempts in 25 s.
// A live session can still refuse the answer, so liveness alone cannot bound
// the loop. This pins the attempt cap: at DeliveryAttemptParkThreshold the card
// is parked and the answer is marked lost, and no further attempt is made.

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("bounding an answered card's retries", func() {
	var (
		store   *mocks.AttentionStore
		carrier *recordingCarrier
		job     pkg.AttentionWatcherJob
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.RecordAttemptReturns(&pkg.DeliveryAttempt{}, nil)
		// The attempt count is already at the cap, so this tick is the one that
		// must stop the loop.
		store.RecordAttemptCountReturns(pkg.DeliveryAttemptParkThreshold, nil)
		carrier = &recordingCarrier{verdict: pkg.DeliveryRetry}
		job = pkg.NewAttentionWatcherJob(
			store, carrier, &fakeHeadlessDeliverer{}, time.Hour, libtime.NewCurrentDateTime(),
		)
	})

	It("caps the retries at the threshold and marks the answer lost", func() {
		store.ReadBoardReturns(pkg.Items{
			answeredItem("item-1", "attention-board", pkg.AllowDecision),
		}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		// The retries STOP: the card is parked, so the next tick's `eligible`
		// refuses it.
		Expect(store.ParkDeliveryCallCount()).To(Equal(1),
			"a card at the attempt cap must be parked")

		// The operator is shown the answer was lost, under the bound's own marker.
		found := false
		for i := 0; i < store.RecordAttemptCallCount(); i++ {
			_, _, carrierName, outcome, _ := store.RecordAttemptArgsForCall(i)
			if carrierName == pkg.AttentionWatcherUndeliverableCarrier &&
				outcome == pkg.FailedOutcome {
				found = true
			}
		}
		Expect(found).To(BeTrue(), "the answer must be marked lost at the cap")
	})
})
