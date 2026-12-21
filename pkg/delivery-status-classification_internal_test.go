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

	// ⚠️ The delivery target lives in LivenessRef, never in Target: Target is the
	// escalation tier (`operator`), the same on every card here.
	newItem := func(kind ProducerKind, livenessRef LivenessRef) *Item {
		return &Item{
			ItemID:       "item-1",
			ProducerID:   "producer-1",
			ProducerKind: kind,
			LivenessRef:  livenessRef,
			Target:       Target("operator"),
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
				newItem(CronProducerKind, LivenessRef("owner:close-obsolete-agent-tasks")),
				newAttempt(FailedOutcome, "close-obsolete-agent-tasks"),
			)

			Expect(report.Status).To(Equal(NotDeliverableStatus))
		})

		It("reads not_deliverable when no arm ever ran", func() {
			// ⚠️ The absence branch matters as much as the attempt branch: a
			// reasonless absence reads never_attempted, which the undeliverable
			// marker counts, so the badge would still alarm on a card that is
			// working as designed.
			report := deriveDeliveryReport(
				newItem(CronProducerKind, LivenessRef("owner:close-obsolete-agent-tasks")),
				nil,
			)

			Expect(report.Status).To(Equal(NotDeliverableStatus))
		})

		It("keeps never_attempted when its owner ref names a real session", func() {
			// ⚠️ The regression the first cut shipped: testing Item.Target (always
			// `operator`) instead of the liveness ref made the guard vacuous and
			// swallowed this card too, hiding a genuine never-attempted answer.
			report := deriveDeliveryReport(
				newItem(CronProducerKind, LivenessRef("owner:"+liveSession)),
				nil,
			)

			Expect(report.Status).To(Equal(NeverAttemptedStatus))
		})

		It("keeps the delivery status when the card names a real session", func() {
			report := deriveDeliveryReport(
				newItem(CronProducerKind, LivenessRef("owner:"+liveSession)),
				newAttempt(DeliveredOutcome, liveSession),
			)

			Expect(report.Status).To(Equal(DeliveredStatus))
		})

		It("resolves a prefixed recorded target before classifying", func() {
			// ⚠️ The attempted branch must resolve the recorded target the same way
			// the absence branch resolves the liveness ref. A raw `owner:<uuid>`
			// is not a bare session id, and reading it as one marked a deliverable
			// card not_deliverable (review round 2).
			report := deriveDeliveryReport(
				newItem(CronProducerKind, LivenessRef("owner:"+liveSession)),
				newAttempt(FailedOutcome, "owner:"+liveSession),
			)

			Expect(report.Status).To(Equal(FailedStatus))
		})

		It("falls back to the liveness ref when the arm recorded no target", func() {
			report := deriveDeliveryReport(
				newItem(CronProducerKind, LivenessRef("owner:"+liveSession)),
				newAttempt(FailedOutcome, ""),
			)

			Expect(report.Status).To(Equal(FailedStatus))
		})
	})

	Context("a session producer's card", func() {
		It("still reads failed for the same label target", func() {
			// The control: the new class must not swallow a genuine failure.
			report := deriveDeliveryReport(
				newItem(SessionProducerKind, LivenessRef("owner:some-label")),
				newAttempt(FailedOutcome, "some-label"),
			)

			Expect(report.Status).To(Equal(FailedStatus))
		})

		It(
			"reads not_deliverable for a producer-label card posted before cron was declared",
			func() {
				// The legacy stalled-tab shape: producer_kind is session, yet the
				// liveness ref is the producer's own label and not a session id, so no
				// arm can deliver it.
				item := newItem(SessionProducerKind, LivenessRef("owner:stalled-tab:demo"))
				item.ProducerID = "stalled-tab:demo"
				report := deriveDeliveryReport(
					item,
					newAttempt(FailedOutcome, "stalled-tab:demo"),
				)

				Expect(report.Status).To(Equal(NotDeliverableStatus))
			},
		)
	})

	Context("an expired park", func() {
		It("reads expired rather than failed", func() {
			attempt := newAttempt(ExpiredOutcome, liveSession)
			attempt.Reason = "park gone — owner holds no park"

			report := deriveDeliveryReport(
				newItem(SessionProducerKind, LivenessRef("session:"+liveSession)),
				attempt,
			)

			Expect(report.Status).To(Equal(ExpiredStatus))
			Expect(report.Reason).To(Equal("park gone — owner holds no park"))
		})

		It("is a legal outcome the store accepts", func() {
			Expect(ExpiredOutcome.Validate(context.Background())).To(Succeed())
		})
	})

	Context("an approve-run executor's card", func() {
		It("reads approved, accepted, executing and completed for the executor's outcomes", func() {
			item := newItem(SessionProducerKind, LivenessRef("session:"+liveSession))
			Expect(deriveDeliveryReport(item, newAttempt(ApprovedOutcome, liveSession)).Status).
				To(Equal(ApprovedStatus))
			Expect(deriveDeliveryReport(item, newAttempt(AcceptedOutcome, liveSession)).Status).
				To(Equal(AcceptedStatus))
			Expect(deriveDeliveryReport(item, newAttempt(ExecutingOutcome, liveSession)).Status).
				To(Equal(ExecutingStatus))
			Expect(deriveDeliveryReport(item, newAttempt(CompletedOutcome, liveSession)).Status).
				To(Equal(CompletedStatus))
			Expect(deriveDeliveryReport(item, newAttempt(DeclinedOutcome, liveSession)).Status).
				To(Equal(DeclinedStatus))
		})

		It("accepts the five outcomes as legal", func() {
			for _, outcome := range []DeliveryOutcome{
				ApprovedOutcome,
				AcceptedOutcome,
				ExecutingOutcome,
				CompletedOutcome,
				DeclinedOutcome,
			} {
				Expect(outcome.Validate(context.Background())).To(Succeed())
			}
		})
	})
})

func ptrDateTime(value libtime.DateTime) *libtime.DateTime {
	return &value
}
