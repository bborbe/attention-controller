// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// The parity spec: this file's coverage rule against claude-supervisor's own,
// over the LIVE fleet, session by session.
//
// ⚠️ It is the evidence the worker-coverage rule is correct, and the only one.
// A rule with two homes drifts silently — one side is amended, the other keeps
// the old behaviour, and a card shows or hides wrongly with no error. Fixture
// specs cannot catch that: a fixture encodes the author's reading of the rule
// on both sides of the assertion. This spec takes the reference verdict from
// `fleet-board.py --json`, the published output of the grouping the rule
// mirrors, and fails on any session where the two disagree.
//
// Opt-in, because it needs a live host: set ATTENTION_COVERAGE_PARITY=1.
// ATTENTION_COVERAGE_VAULT names the vault the store serves (default the
// private-personal vault) and ATTENTION_COVERAGE_FLEET_BOARD the script.
var _ = Describe("worker coverage parity with fleet-board.py", func() {
	It("classifies every live session exactly as claude-supervisor does", func() {
		if os.Getenv("ATTENTION_COVERAGE_PARITY") != "1" {
			Skip("live-fleet parity: set ATTENTION_COVERAGE_PARITY=1 on a host running the fleet")
		}
		ctx := context.Background()
		home, err := os.UserHomeDir()
		Expect(err).NotTo(HaveOccurred())
		vaultDir := envOr("ATTENTION_COVERAGE_VAULT",
			filepath.Join(home, "vaults", "private-personal"))
		script := envOr(
			"ATTENTION_COVERAGE_FLEET_BOARD",
			filepath.Join(
				home,
				".claude",
				"plugins",
				"marketplaces",
				"claude-supervisor",
				"scripts",
				"fleet-board.py",
			),
		)
		sessionsDir := filepath.Join(home, ".claude", "sessions")

		// ⚠️ The real vault-api client, exactly as main wires it: this spec runs
		// against the LIVE vault, so it must read it the way the fleet does.
		tasks := NewVaultAPITaskIndex(
			ctx,
			vaultapi.NewClient("", ""),
			filepath.Base(vaultDir),
			libtime.NewCurrentDateTime(),
		)
		names := readSessionNames(ctx, sessionsDir)
		Expect(names).NotTo(BeEmpty(), "registry unreadable — the probe is blind")
		registry := make(map[string]string, len(names))
		for id, entry := range names {
			registry[id] = entry.Name
		}

		reference := readFleetBoardVerdicts(script, registry)
		Expect(reference).NotTo(BeEmpty(), "fleet-board returned no sessions — the probe is blind")

		ids := make([]string, 0, len(reference))
		for id := range reference {
			ids = append(ids, id)
		}
		sort.Strings(ids)

		// The shipped seam, wired exactly as main wires it.
		verdicts := NewWorkerCoverage(
			tasks,
			NewSessionLivenessChecker(sessionsDir),
			libtime.NewCurrentDateTime(),
		).Uncovered(ctx, registry, ids)

		var disagreements []string
		index := newSubjectIndex(tasks.SubjectTitles())
		knownGaps := 0
		compared, uncovered := 0, 0
		for _, id := range ids {
			want := reference[id]
			got := verdicts[id]
			compared++
			if want.uncovered {
				uncovered++
			}
			if got != want.uncovered {
				task, _ := tasks.Lookup(id)
				line := fmt.Sprintf(
					"%s %-9s fleet-board uncovered=%-5v go uncovered=%-5v task=%q goals=%q | %s",
					id[:8], want.role, want.uncovered, got, task.Name, task.Goals, want.label)
				// ⚠️ Known gap, documented in worker-coverage.go: a manager
				// fleet-board detects only by TAB COLOUR is invisible to this
				// rule, which reads names — so the Fleet Manager covers a card
				// fleet-board calls a manager's own. Counted, never silently
				// dropped: any disagreement OUTSIDE this class still fails.
				if want.uncovered && !got && want.role == "manager" &&
					index.subject(registry[id]) == "" {
					knownGaps++
					GinkgoWriter.Println("known gap (colour-manager): " + line)
					continue
				}
				disagreements = append(disagreements, line)
			}
		}
		// ⚠️ The negative control. A zero above is evidence only if this
		// comparison can fire, so it is re-run through the same seam with the
		// real liveness checker pointed at an EMPTY registry directory — no
		// session reads live, so no manager can cover anyone. That must disagree
		// on exactly the sessions fleet-board reads as covered; if it does not,
		// the spec is blind and its zero proves nothing.
		covered := compared - uncovered
		emptyRegistry, err := os.MkdirTemp("", "worker-coverage-parity-")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, emptyRegistry)
		blindVerdicts := NewWorkerCoverage(
			tasks,
			NewSessionLivenessChecker(emptyRegistry),
			libtime.NewCurrentDateTime(),
		).Uncovered(ctx, registry, ids)
		blind := 0
		for _, id := range ids {
			if blindVerdicts[id] != reference[id].uncovered {
				blind++
			}
		}
		GinkgoWriter.Printf(
			"negative control: covered(fleet-board)=%d disagreements-with-no-managers=%d\n",
			covered,
			blind,
		)
		Expect(covered).To(BeNumerically(">", 0),
			"no covered session on the live fleet — parity is unproven in the covered direction; arrange a covered worker")
		Expect(
			blind,
		).To(Equal(covered), "the negative control did not fire on every covered session")
		AddReportEntry("worker coverage parity", fmt.Sprintf(
			"compared=%d uncovered(fleet-board)=%d disagreements=%d known-gaps=%d\n%s",
			compared, uncovered, len(disagreements), knownGaps, strings.Join(disagreements, "\n")))
		GinkgoWriter.Printf(
			"compared=%d uncovered=%d disagreements=%d known-gaps=%d\n",
			compared,
			uncovered,
			len(disagreements),
			knownGaps,
		)
		for _, line := range disagreements {
			GinkgoWriter.Println(line)
		}
		Expect(disagreements).To(BeEmpty())
	})
})

// fleetBoardVerdict is one session's coverage as claude-supervisor groups it.
type fleetBoardVerdict struct {
	role      string
	label     string
	uncovered bool
}

// readFleetBoardVerdicts runs fleet-board.py and derives, per session, whether
// a live manager can relay it — the reference verdict.
//
// ⚠️ The reference encodes the coverage RULE, not only the parent chain: a
// worker is covered by any parent (a goal manager, or the root — the Fleet
// Manager — as tier 4's fallback), and an unmanaged session is covered by the
// Fleet Manager whenever the Fleet Manager is live. A manager's own card is
// never covered: nothing sits above it but the root.
//
// ⚠️ "The Fleet Manager is live" is a fact about the REGISTRY, never about
// which session fleet-board picked as its root. When no Fleet Manager runs,
// every manager's parent is nil, so a `parent == nil` probe would pick an
// arbitrary manager and read the fleet as live — the exact divergence this
// spec exists to catch. The raw registry name is matched, exactly as the
// production rule does; fleet-board's `label` is glyph-stripped for display
// and would disagree on a name carrying a status glyph.
func readFleetBoardVerdicts(
	script string,
	registry map[string]string,
) map[string]fleetBoardVerdict {
	out, err := exec.Command("python3", script, "--json").
		Output()
		// #nosec G204 -- test-only, path from the operator's env
	Expect(err).NotTo(HaveOccurred(), "run %s", script)
	var doc struct {
		Sessions []struct {
			SessionID string  `json:"session_id"`
			Role      string  `json:"role"`
			Parent    *string `json:"parent"`
			Label     string  `json:"label"`
		} `json:"sessions"`
	}
	Expect(json.Unmarshal(out, &doc)).To(Succeed())

	isFleetManager := func(sessionID string) bool {
		return strings.TrimSpace(registry[sessionID]) == fleetManagerName
	}
	fleetLive := false
	for _, s := range doc.Sessions {
		if isFleetManager(s.SessionID) {
			fleetLive = true
			break
		}
	}

	verdicts := make(map[string]fleetBoardVerdict, len(doc.Sessions))
	for _, s := range doc.Sessions {
		parent := ""
		if s.Parent != nil {
			parent = *s.Parent
		}
		var covered bool
		switch s.Role {
		case "manager":
			covered = false
		case "worker":
			covered = parent != "" && parent != "unmanaged"
		case "unmanaged":
			covered = fleetLive
		default:
			// ⚠️ An unknown role is not a licence to cover: fail closed, so a
			// new role value surfaces as a disagreement rather than passing.
			covered = false
		}
		// ⚠️ A session named `Fleet Manager` is the root (or a second root): its
		// own card has nothing above it, so it is uncovered whatever its role.
		if isFleetManager(s.SessionID) {
			covered = false
		}
		verdicts[s.SessionID] = fleetBoardVerdict{role: s.Role, label: s.Label, uncovered: !covered}
	}
	return verdicts
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
