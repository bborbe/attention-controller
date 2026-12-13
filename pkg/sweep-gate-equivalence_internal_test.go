// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// sweepGateEquivSubject is the goal both sides resolve.
const sweepGateEquivSubject = "Some Goal"

// sweepGateEquivTask is one fixture row.
type sweepGateEquivTask struct {
	Name   string
	Status string
	Phase  string
	// Session is the `claude_session_id`. Only the liveness row needs one.
	Session string
	// Heartbeat makes this row's session look live: a fresh stamp in the
	// heartbeat dir.
	Heartbeat bool
	// Age backdates the page, which is what the idle-stuck rule measures.
	Age time.Duration
}

// sweepGateEquivWriteVault materialises the fixture as a real vault tree, so the
// script and the port read the same pages.
func sweepGateEquivWriteVault(dir string, tasks []sweepGateEquivTask, now time.Time) error {
	if err := os.MkdirAll(filepath.Join(dir, "24 Goals"), 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "25 Tasks"), 0o750); err != nil {
		return err
	}
	goal := "---\nstatus: in_progress\nphase: execution\n---\nTags: [[Goal]]\n\n---\n\n# Success Criteria\n\n- [ ] done\n"
	if err := os.WriteFile(
		filepath.Join(dir, "24 Goals", sweepGateEquivSubject+".md"), []byte(goal), 0o600,
	); err != nil {
		return err
	}
	for _, task := range tasks {
		page := "---\n" +
			"status: " + task.Status + "\n" +
			"phase: " + task.Phase + "\n" +
			"claude_session_id: " + task.Session + "\n" +
			"goals:\n  - '[[Some Goal]]'\n" +
			"---\nTags: [[Task]]\n\n---\n\n" +
			"# Progress\n\n- entry\n\n# Tasks\n\n- [ ] one\n"
		path := filepath.Join(dir, "25 Tasks", task.Name+".md")
		if err := os.WriteFile(path, []byte(page), 0o600); err != nil {
			return err
		}
		stamp := now.Add(-task.Age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			return err
		}
	}
	return nil
}

// sweepGateEquivClient is the vault-api projection of the same fixture.
func sweepGateEquivClient(
	dir string,
	tasks []sweepGateEquivTask,
	now time.Time,
) *sweepGateFakeClient {
	client := &sweepGateFakeClient{
		goals:     []vaultapi.GoalItem{{Title: sweepGateEquivSubject, Vault: "private-personal"}},
		documents: map[string]vaultapi.TaskDocument{},
	}
	for _, task := range tasks {
		raw, err := os.ReadFile(filepath.Join(dir, "25 Tasks", task.Name+".md"))
		Expect(err).To(BeNil())
		body := sweepGateEquivBody(string(raw))
		client.tasks = append(client.tasks, vaultapi.TaskItem{
			ID:              task.Name,
			Title:           task.Name,
			Status:          task.Status,
			Phase:           task.Phase,
			ClaudeSessionID: task.Session,
			Goals:           []string{sweepGateEquivSubject},
			Vault:           "private-personal",
			UpdatedAt:       now.Add(-task.Age).UTC().Format(time.RFC3339),
		})
		client.documents[task.Name] = vaultapi.TaskDocument{
			ID: task.Name, Body: body, Frontmatter: map[string]any{},
		}
	}
	return client
}

// sweepGateEquivBody returns everything after the frontmatter block.
func sweepGateEquivBody(raw string) string {
	parts := strings.SplitN(raw, "---\n", 3)
	if len(parts) < 3 {
		return raw
	}
	return parts[2]
}

// sweepGateEquivRunScript runs the real classifier once.
func sweepGateEquivRunScript(
	ctx context.Context,
	script, vault, stateDir, heartbeatDir, feedDir, verdict string,
) (int, string) {
	cmd := exec.CommandContext(
		ctx, "python3", script,
		"--topic", sweepGateEquivSubject,
		"--vault", vault,
		"--gate-verdict", verdict,
	)
	cmd.Env = append(os.Environ(),
		"SWEEP_GATE_STATE_DIR="+stateDir,
		"SUPERVISOR_HEARTBEAT_DIR="+heartbeatDir,
		"SWEEP_GATE_FEED_DIR="+feedDir,
		// A dead store makes the script take its documented event-log fallback
		// immediately instead of reaching the live board.
		"SWEEP_GATE_STORE_URL=http://127.0.0.1:1",
	)
	out, err := cmd.Output()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		return -1, err.Error()
	}
	return code, strings.TrimRight(string(out), "\n")
}

// sweepGateEquivRunGo runs the port once.
func sweepGateEquivRunGo(
	ctx context.Context,
	classifier *SweepGateGoClassifier,
	stateDir, verdict string,
) (int, string) {
	result, err := classifier.Classify(
		ctx, sweepGateEquivSubject, "private-personal", verdict, stateDir,
	)
	Expect(err).To(BeNil())
	return result.ExitCode, result.Output
}

// sweepGateEquivLines splits a classifier's output into its event lines.
func sweepGateEquivLines(output string) []string {
	if strings.TrimSpace(output) == "" {
		return nil
	}
	lines := strings.Split(output, "\n")
	sort.Strings(lines)
	return lines
}

var _ = Describe("sweep gate classifier equivalence", func() {
	It("emits the same events as the script over one frozen fixture", func() {
		// The oracle is the script itself. If it is not on this machine the harness
		// cannot make its claim, and a silent pass would be a false equivalence.
		script := filepath.Join(os.Getenv("HOME"), ".claude", "scripts", "sweep-gate-classify.py")
		// ⚠️ A missing interpreter is a HARD FAILURE, not a skip. Ginkgo reports a
		// skipped spec as a pass, so a green suite here would claim an equivalence it
		// never measured — and this is the criterion's only evidence. python3 is
		// present on macOS and on the CI runner, so the requirement costs nothing
		// that the comparison is not worth.
		_, pythonErr := exec.LookPath("python3")
		Expect(pythonErr).To(BeNil(), "python3 is required for the equivalence comparison")
		// The script is different: it is machine-local, absent from a bare CI image,
		// and its absence is a real "cannot compare here" rather than a broken setup.
		if _, err := os.Stat(script); err != nil {
			Skip("classifier script not present: " + script)
		}

		ctx := context.Background()
		root := GinkgoT().TempDir()
		vault := filepath.Join(root, "vault")
		heartbeatDir := filepath.Join(root, "heartbeat")
		feedDir := filepath.Join(root, "feed")
		Expect(os.MkdirAll(heartbeatDir, 0o750)).To(Succeed())
		Expect(os.MkdirAll(feedDir, 0o750)).To(Succeed())

		now := time.Now()
		// Five rows, one per named event kind, plus a control that must not move.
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
			// Its heartbeat stamp is removed below, so it reads as a dead worker.
			{Name: "Orphaned", Status: "in_progress", Phase: "execution",
				Session: "11111111-1111-1111-1111-111111111111"},
			// 31 minutes of no page movement, in execution, with an open box.
			{Name: "Idle", Status: "in_progress", Phase: "execution", Age: 31 * time.Minute},
			{Name: "Untouched", Status: "in_progress", Phase: "execution"},
		}

		Expect(sweepGateEquivWriteVault(vault, before, now)).To(Succeed())
		stamp := filepath.Join(heartbeatDir, "11111111-1111-1111-1111-111111111111.json")
		Expect(os.WriteFile(stamp, []byte("{}"), 0o600)).To(Succeed())
		Expect(os.Chtimes(stamp, now, now)).To(Succeed())

		pyState := filepath.Join(root, "py-state")
		goState := filepath.Join(root, "go-state")

		// --- baseline: each side records a snapshot and emits nothing ---
		pyCode, pyOut := sweepGateEquivRunScript(
			ctx, script, vault, pyState, heartbeatDir, feedDir, "",
		)
		Expect(pyCode).To(Equal(0), "script baseline: "+pyOut)
		Expect(pyOut).To(BeEmpty())

		classifier := NewSweepGateGoClassifier(
			sweepGateEquivClient(vault, before, now), nil, libtime.NewCurrentDateTime(),
		).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)
		goCode, goOut := sweepGateEquivRunGo(ctx, classifier, goState, "")
		Expect(goCode).To(Equal(0), "port baseline: "+goOut)
		Expect(goOut).To(BeEmpty())

		// --- the change ---
		Expect(sweepGateEquivWriteVault(vault, after, now)).To(Succeed())
		Expect(os.Remove(stamp)).To(Succeed())

		pyCode, pyOut = sweepGateEquivRunScript(
			ctx, script, vault, pyState, heartbeatDir, feedDir, "",
		)
		Expect(pyCode).To(Equal(10), "script change: "+pyOut)

		classifier = NewSweepGateGoClassifier(
			sweepGateEquivClient(vault, after, now), nil, libtime.NewCurrentDateTime(),
		).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)
		goCode, goOut = sweepGateEquivRunGo(ctx, classifier, goState, "")
		Expect(goCode).To(Equal(10), "port change: "+goOut)

		pyLines := sweepGateEquivLines(pyOut)
		goLines := sweepGateEquivLines(goOut)

		// The floor: a comparison over zero events would be vacuously true.
		Expect(pyLines).To(HaveLen(4), "script events: "+pyOut)
		// Per-kind counts must be EQUAL, so a port that drops a whole rule cannot
		// pass a one-directional match.
		Expect(goLines).To(Equal(pyLines), fmt.Sprintf(
			"script=%v port=%v", pyLines, goLines,
		))

		// --- the fail-open reason, on both sides ---
		pyState2 := filepath.Join(root, "py-state-2")
		goState2 := filepath.Join(root, "go-state-2")
		pyCode, pyOut = sweepGateEquivRunScript(
			ctx, script, vault, pyState2, heartbeatDir, feedDir,
			"noise fail-open: unreadable subject",
		)
		Expect(pyCode).To(Equal(10), "script fail-open: "+pyOut)

		classifier = NewSweepGateGoClassifier(
			sweepGateEquivClient(vault, after, now), nil, libtime.NewCurrentDateTime(),
		).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)
		goCode, goOut = sweepGateEquivRunGo(
			ctx, classifier, goState2, "noise fail-open: unreadable subject",
		)
		Expect(goCode).To(Equal(10), "port fail-open: "+goOut)
		Expect(goOut).To(Equal(pyOut))

		// (b) the unreadable-registry case. Same code path as (a) — both take the
		// reason text straight off the gate's verdict — but SC3 asserts the cases
		// per case, so the registry reason gets its own comparison rather than
		// being assumed from the subject one.
		pyState3 := filepath.Join(root, "py-state-3")
		goState3 := filepath.Join(root, "go-state-3")
		pyCode, pyOut = sweepGateEquivRunScript(
			ctx, script, vault, pyState3, heartbeatDir, feedDir,
			"noise fail-open: unreadable registry",
		)
		Expect(pyCode).To(Equal(10), "script fail-open (b): "+pyOut)

		classifier = NewSweepGateGoClassifier(
			sweepGateEquivClient(vault, after, now), nil, libtime.NewCurrentDateTime(),
		).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)
		goCode, goOut = sweepGateEquivRunGo(
			ctx, classifier, goState3, "noise fail-open: unreadable registry",
		)
		Expect(goCode).To(Equal(10), "port fail-open (b): "+goOut)
		Expect(goOut).To(Equal(pyOut))
		GinkgoWriter.Printf("equivalence (b): script=%q port=%q\n", pyOut, goOut)

		// Record the compared output so the task's # Progress can quote it.
		GinkgoWriter.Printf(
			"equivalence: script=%v port=%v fail-open=%q\n", pyLines, goLines, pyOut,
		)
	})
})
