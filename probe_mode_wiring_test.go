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
			nil, // tasks
			nil, // claims
		)

		Expect(err).NotTo(HaveOccurred())
		// One, not zero: the escalation job stays so the vault-denial seam is
		// installed and a probe can observe a denial.
		Expect(runner.added).To(Equal(1))
	})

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
		}))
	})
})
