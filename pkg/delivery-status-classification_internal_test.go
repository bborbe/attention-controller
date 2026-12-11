// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The two classes this file pins exist to stop the undeliverable badge alarming
// on correct behaviour:
//
//   - a cron producer's card is drained by its producer, never typed into a
//     pane, so its label target is not a failure;
//   - an expired park is an ordinary end, not a fault.
//
// Both are read off the item and the attempt the arm wrote, so the specs drive
// deriveDeliveryReport directly — the single derivation both the single-item and
// the whole-board reads share.
var _ = Describe("Delivery status classification", func() {
	const liveSession = "3f9c2a1e-4b7d-4c8a-9e2f-1a2b3c4d5e6f"

	var now stdtime.Time

	BeforeEach(func() {
		now = stdtime.Date(2026, 12, 11, 12, 0, 0, 0, stdtime.UTC)
	})

	newItem := func(kind ProducerKind, target Target) *Item {
		return &Item{
			ItemID:       "item-1",
			ProducerID:   "producer-1",
			ProducerKind: kind,
			Target:       target,
			CreatedAt:    libtime.DateTime(now),
			AnsweredAt:   ptrDateTime(libtime.DateTime(now)),
		}
	}

	newAttempt := func(outcome DeliveryOutcome, targetSession string) *DeliveryAttempt {
		return &DeliveryAttempt{
			ItemID:        "item-1",
			Carrier:       "watcher:attention-watcher",
			Outcome:       outcome,
			AttemptedAt:   libtime.DateTime(now),
			TargetSession: targetSession,
		}
	}

	Context("a cron producer's card", func() {
		It("reads not_deliverable when the arm refused a label target", func() {
			report := deriveDeliveryReport(
				newItem(CronProducerKind, Target("operator")),
				newAttempt(FailedOutcome, "close-obsolete-agent-tasks"),
			)

			Expect(report.Status).To(Equal(NotDeliverableStatus))
		})

		It("reads not_deliverable when no arm ever ran", func() {
			// ⚠️ The absence branch matters as much as the attempt branch: a
			// reasonless absence reads never_attempted, which the undeliverable
			// marker counts, so the badge would still alarm on a card that is
			// working as designed.
			report := deriveDeliveryReport(newItem(CronProducerKind, Target("operator")), nil)

			Expect(report.Status).To(Equal(NotDeliverableStatus))
		})

		It("keeps the delivery status when the card names a real session", func() {
			// A cron producer may legitimately target a live session; the
			// classification is keyed on the target shape, never on the producer
			// kind alone.
			report := deriveDeliveryReport(
				newItem(CronProducerKind, Target("operator")),
				newAttempt(DeliveredOutcome, liveSession),
			)

			Expect(report.Status).To(Equal(DeliveredStatus))
		})
	})

	Context("a session producer's card", func() {
		It("still reads failed for the same label target", func() {
			// The control: the new class must not swallow a genuine failure.
			report := deriveDeliveryReport(
				newItem(SessionProducerKind, Target("operator")),
				newAttempt(FailedOutcome, "some-label"),
			)

			Expect(report.Status).To(Equal(FailedStatus))
		})
	})

	Context("an expired park", func() {
		It("reads expired rather than failed", func() {
			attempt := newAttempt(ExpiredOutcome, liveSession)
			attempt.Reason = "park gone — owner holds no park"

			report := deriveDeliveryReport(
				newItem(SessionProducerKind, Target(liveSession)),
				attempt,
			)

			Expect(report.Status).To(Equal(ExpiredStatus))
			Expect(report.Reason).To(Equal("park gone — owner holds no park"))
		})

		It("is a legal outcome the store accepts", func() {
			Expect(ExpiredOutcome.Validate(context.Background())).To(Succeed())
		})
	})
})

func ptrDateTime(value libtime.DateTime) *libtime.DateTime {
	return &value
}
