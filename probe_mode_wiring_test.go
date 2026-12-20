// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
)

var _ = Describe("probe mode", func() {
	// ⚠️ This is the criterion's structural control, and it is the ONLY control
	// for the arms that log nothing per tick (routine-gate-settle): a runtime
	// window cannot show their absence, so the registration count is what
	// proves they are not running. A flagless control run would re-create the
	// 2026-12-10 incident — it woke a real manager — so there is none.
	It("registers exactly one job: the escalation job", func() {
		runner := &recordingRunner{}
		app := &application{ProbeMode: true}

		err := app.addInProcessJobs(
			context.Background(),
			runner,
			&mocks.AttentionStore{},
			nil, // panes
			nil, // liveness
			nil, // provenance
			nil, // sessionLedger
			nil, // notifier
			nil, // heartbeats
			nil, // session records
			0,   // session record window
			nil, // session record comparison
			nil, // tasks
			nil, // claims
		)

		Expect(err).NotTo(HaveOccurred())
		// One, not zero: the escalation job stays so the vault-denial seam is
		// installed and a probe can observe a denial.
		Expect(runner.added).To(Equal(1))
	})

	// ⚠️ The arm is conditional now: `-probe-delivery-url` registers the real
	// answer-delivery job, so the same path yields TWO jobs. Asserted separately
	// so neither branch is assumed.
	It("registers the delivery arm as a second job when -probe-delivery-url is set", func() {
		runner := &recordingRunner{}
		app := &application{ProbeMode: true, ProbeDeliveryURL: "http://127.0.0.1:1"}

		err := app.addInProcessJobs(
			context.Background(),
			runner,
			&mocks.AttentionStore{},
			nil, // panes
			nil, // liveness
			nil, // provenance
			nil, // sessionLedger
			nil, // notifier
			nil, // heartbeats
			nil, // session records
			0,   // session record window
			nil, // session record comparison
			nil, // tasks
			nil, // claims
		)

		Expect(err).NotTo(HaveOccurred())
		// The escalation job plus the registered delivery arm.
		Expect(runner.added).To(Equal(2))
	})

	// ⚠️ The structural control for the arms registered OUTSIDE
	// addInProcessJobs. Probe mode returns before that function's non-probe
	// branch, so a new arm added there cannot run in probe mode by construction.
	// But the maintenance path registers jobs that DO run in probe mode — the
	// answered sweep, the expiry renewal and the escalation job — and a new
	// outward arm added beside them would reach the host with every other test
	// still green. Asserting the exact count is what turns that into a failure
	// here instead of a side effect in the operator's fleet.
	It(
		"registers exactly three jobs through the maintenance path: two store sweeps and the escalation job",
		func() {
			runner := &recordingRunner{}
			app := &application{ProbeMode: true, AnsweredMaxAge: "1h"}

			err := app.addMaintenanceJobs(
				context.Background(),
				runner,
				&mocks.AttentionStore{},
				nil, // panes
				nil, // liveness
				nil, // provenance
				nil, // sessionLedger
				nil, // notifier
				nil, // heartbeat store
				nil, // session-record store
				0,   // session record window
				nil, // session record comparison
				nil, // tasks
				nil, // claims
			)

			Expect(err).NotTo(HaveOccurred())
			Expect(runner.added).To(Equal(3))
		},
	)

	// ⚠️ The list is asserted exactly, so an arm added to the binary without
	// being accounted for here fails this test rather than silently running
	// inside every future probe.
	It("names every skipped arm, including the three the isolation criterion reads", func() {
		Expect(probeModeSkippedArms).To(Equal([]string{
			"metrics-push",
			"class-d-refusal",
			"fleet-digest",
			"heartbeat-48h",
			"sweep-gate",
			"unforwarded-closers",
			"event-prune",
			"event-ingest",
			"answer-delivery",
			"menu-answer",
			"routine-gate-settle",
			"manager-wake",
			"compact-trio",
			"watcher-reaper",
			"context-crossing",
			"session-heartbeat-store",
			"session-record-comparison",
		}))
	})

	// ⚠️ `answer-delivery` is the ONE arm `-probe-delivery-url` unskips, so the
	// printed list must lose it when the arm is registered — otherwise the startup
	// line names a running arm as skipped. Both branches are asserted, so a change
	// that unskips a second arm, or forgets to unskip this one, fails here.
	It(
		"drops answer-delivery from the skipped list only when the delivery arm is registered",
		func() {
			Expect(probeModeSkipped(false)).To(Equal(probeModeSkippedArms))

			registered := probeModeSkipped(true)
			Expect(registered).NotTo(ContainElement("answer-delivery"))
			Expect(registered).To(HaveLen(len(probeModeSkippedArms) - 1))
			Expect(registered).To(ContainElement("menu-answer"))
		},
	)
})
