// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("carryHold", func() {
	It("carries an existing hold across a later non-hold write", func() {
		existing := &DeliveryAttempt{
			Carrier: "tier-manager",
			Outcome: HeldOutcome,
			Held:    &DeliveryHold{Carrier: "tier-manager"},
		}
		attempt := &DeliveryAttempt{
			Carrier: "claude-wrapper:board:park-gone",
			Outcome: FailedOutcome,
		}

		carryHold(existing, attempt, FailedOutcome)

		Expect(attempt.Held).NotTo(BeNil())
		Expect(attempt.Held.Carrier).To(Equal("tier-manager"))
	})

	// ⚠️ A record written before the Held sub-record shipped carries the hold
	// only in its top-level outcome. Without the upgrade branch the guard reads
	// Held == nil and the escape reopens for every card held at deploy time.
	It("upgrades a legacy held record with no sub-record", func() {
		existing := &DeliveryAttempt{
			Carrier: "tier-manager",
			Outcome: HeldOutcome,
		}
		attempt := &DeliveryAttempt{
			Carrier: "claude-wrapper:board:park-gone",
			Outcome: FailedOutcome,
		}

		carryHold(existing, attempt, FailedOutcome)

		Expect(attempt.Held).NotTo(BeNil())
		Expect(attempt.Held.Carrier).To(Equal("tier-manager"))
	})

	It("replaces an earlier hold with a later one", func() {
		existing := &DeliveryAttempt{Held: &DeliveryHold{Carrier: "tier-error"}}
		attempt := &DeliveryAttempt{Carrier: "bash-denied-path", Outcome: HeldOutcome}

		carryHold(existing, attempt, HeldOutcome)

		Expect(attempt.Held).NotTo(BeNil())
		Expect(attempt.Held.Carrier).To(Equal("bash-denied-path"))
	})

	// ⚠️ A later hold under another rule must not erase a `tier-manager` hold:
	// the manager-tier close guard reads the carrier from this marker, and
	// overwriting it made the guard fail open — measured 2026-12-21: 12 of 15
	// premature closes.
	It("keeps a tier-manager hold when a later hold names another rule", func() {
		existing := &DeliveryAttempt{Held: &DeliveryHold{Carrier: "tier-manager"}}
		attempt := &DeliveryAttempt{Carrier: "bash-denied-path", Outcome: HeldOutcome}

		carryHold(existing, attempt, HeldOutcome)

		Expect(attempt.Held).NotTo(BeNil())
		Expect(attempt.Held.Carrier).To(Equal("tier-manager"))
	})

	// A legacy record carries the hold only in its top-level outcome/carrier
	// (no Held sub-record) — the sticky tier-manager hold must cover it too.
	It("keeps a legacy tier-manager hold when a later hold names another rule", func() {
		existing := &DeliveryAttempt{Carrier: "tier-manager", Outcome: HeldOutcome}
		attempt := &DeliveryAttempt{Carrier: "bash-denied-path", Outcome: HeldOutcome}

		carryHold(existing, attempt, HeldOutcome)

		Expect(attempt.Held).NotTo(BeNil())
		Expect(attempt.Held.Carrier).To(Equal("tier-manager"))
	})

	It("clears the hold on a delivered write", func() {
		existing := &DeliveryAttempt{Held: &DeliveryHold{Carrier: "tier-manager"}}
		attempt := &DeliveryAttempt{Carrier: "watcher:attention-watcher", Outcome: DeliveredOutcome}

		carryHold(existing, attempt, DeliveredOutcome)

		Expect(attempt.Held).To(BeNil())
	})
})
