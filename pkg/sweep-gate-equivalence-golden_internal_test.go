// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// sweepGateGoldenEvents is the output the real sweep-gate-classify.py produced
// over the fixture below, captured verbatim while the script still existed
// (recorded in the task's `# Progress`: "Compared output, verbatim" —
// script=[completed: Closing human_review: Reviewing stuck: Idle worker gone:
// Orphaned]).
//
// ⚠️ This is the SCRIPT's answer, never the port's. That distinction is the
// whole value: the sibling spec in sweep-gate-equivalence_internal_test.go
// compares the two live, but it Skips when the script is absent — and the
// script has since been deleted from disk, so on this machine it always skips.
// A golden recorded from the port would assert the port equals itself; a
// golden recorded from the script fails the moment the port regresses.
var sweepGateGoldenEvents = []string{
	"completed: Closing",
	"human_review: Reviewing",
	"stuck: Idle",
	"worker gone: Orphaned",
}

// sweepGateGoldenFailOpen is the two fail-open lines the script emitted, one
// per case. The reason is the gate's own text, so it must survive character for
// character (SC3 a/b).
var sweepGateGoldenFailOpen = map[string]string{
	"noise fail-open: unreadable subject":  "fail-open: unreadable subject",
	"noise fail-open: unreadable registry": "fail-open: unreadable registry",
}

var _ = Describe("sweep gate classifier golden", func() {
	It("reproduces the script's recorded events with no script present", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		vault := filepath.Join(root, "vault")
		heartbeatDir := filepath.Join(root, "heartbeat")
		feedDir := filepath.Join(root, "feed")
		Expect(os.MkdirAll(heartbeatDir, 0o750)).To(Succeed())
		Expect(os.MkdirAll(feedDir, 0o750)).To(Succeed())

		now := time.Now()
		// The same five rows as the script comparison: one per named event kind,
		// plus a control that must not move.
		before := []sweepGateEquivTask{
			{Name: "Closing", Status: "in_progress", Phase: "execution"},
			{Name: "Reviewing", Status: "in_progress", Phase: "execution"},
			{Name: "Orphaned", Status: "in_progress", Phase: "execution",
				Session: "11111111-1111-1111-1111-111111111111", Heartbeat: true},
			{Name: "Idle", Status: "in_progress", Phase: "execution"},
			{Name: "Untouched", Status: "in_progress", Phase: "execution"},
		}
		after := []sweepGateEquivTask{
			{Name: "Closing", Status: "completed", Phase: "execution"},
			{Name: "Reviewing", Status: "in_progress", Phase: "human_review"},
			{Name: "Orphaned", Status: "in_progress", Phase: "execution",
				Session: "11111111-1111-1111-1111-111111111111"},
			{Name: "Idle", Status: "in_progress", Phase: "execution", Age: 31 * time.Minute},
			{Name: "Untouched", Status: "in_progress", Phase: "execution"},
		}

		Expect(sweepGateEquivWriteVault(vault, before, now)).To(Succeed())
		stamp := filepath.Join(heartbeatDir, "11111111-1111-1111-1111-111111111111.json")
		Expect(os.WriteFile(stamp, []byte("{}"), 0o600)).To(Succeed())
		Expect(os.Chtimes(stamp, now, now)).To(Succeed())

		state := filepath.Join(root, "go-state")

		// --- baseline: a snapshot is recorded, nothing is emitted ---
		classifier := NewSweepGateGoClassifier(
			sweepGateEquivClient(vault, before, now), nil, libtime.NewCurrentDateTime(),
		).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)
		code, out := sweepGateEquivRunGo(ctx, classifier, state, "")
		Expect(code).To(Equal(0), "baseline: "+out)
		Expect(out).To(BeEmpty())

		// --- the change ---
		Expect(sweepGateEquivWriteVault(vault, after, now)).To(Succeed())
		Expect(os.Remove(stamp)).To(Succeed())

		classifier = NewSweepGateGoClassifier(
			sweepGateEquivClient(vault, after, now), nil, libtime.NewCurrentDateTime(),
		).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)
		code, out = sweepGateEquivRunGo(ctx, classifier, state, "")
		Expect(code).To(Equal(10), "change: "+out)
		Expect(sweepGateEquivLines(out)).To(Equal(sweepGateGoldenEvents),
			"port events must equal the script's recorded events")

		// --- the fail-open reasons, per case ---
		caseIndex := 0
		for verdict, want := range sweepGateGoldenFailOpen {
			caseIndex++
			stateDir := filepath.Join(root, "go-state-"+string(rune('0'+caseIndex)))
			classifier = NewSweepGateGoClassifier(
				sweepGateEquivClient(vault, after, now), nil, libtime.NewCurrentDateTime(),
			).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)
			code, out = sweepGateEquivRunGo(ctx, classifier, stateDir, verdict)
			Expect(code).To(Equal(10), "fail-open "+verdict+": "+out)
			Expect(out).To(Equal(want))
		}
	})
})
