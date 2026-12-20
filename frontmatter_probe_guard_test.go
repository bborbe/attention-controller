// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// This file is the CI guard for the capstone's three frontmatter probes: it
// fails when a non-exempt Go file matches one of them, so the zero in the
// parent goal's SC4 cannot be reopened by a new direct frontmatter reader.
//
// The guard lives in a *_test.go file on purpose: the probes exclude
// *_test.go, so the guard's own pattern literals are never hits. Keep every
// probe pattern literal in this file.

// frontmatterProbe is one of the capstone's three probes, Go-restricted.
type frontmatterProbe struct {
	name      string
	pattern   string
	extended  bool
	pathspecs []string
}

// frontmatterProbes are the capstone's three probes restricted to Go files
// (SC4's scope: Go code outside tests; no *.py file is scanned).
var frontmatterProbes = []frontmatterProbe{
	{
		name:      "probe-1-frontmatter-field",
		pattern:   `\.Frontmatter`,
		pathspecs: []string{"*.go", ":(exclude)*_test.go"},
	},
	{
		name: "probe-2-named-symbols",
		pattern: `yaml\.(Unmarshal|NewDecoder)|SplitFrontmatter|FMScalar|frontmatterBlock|` +
			`frontmatterLines|frontmatterValue|frontmatterList|readFrontmatter|` +
			`isFrontmatterDelimiter`,
		extended:  true,
		pathspecs: []string{"*.go", ":(exclude)*_test.go"},
	},
	{
		name:     "probe-3-rename-proof",
		pattern:  `yaml\.|"---"|"---\\n"|"---\\r\\n"|'---'|\^---|len\([A-Za-z_.]+\) == 3`,
		extended: true,
		pathspecs: []string{
			"*.go", ":(exclude)*_test.go", ":(exclude)testdata/**", ":(exclude)vendor/**",
		},
	},
}

// frontmatterExemptionKind classifies one exemption entry.
type frontmatterExemptionKind string

const (
	// fpgKindDisposition is a named non-parse hit dispositioned by the capstone's
	// disposition-by-name rule (a diff header or a writer line).
	fpgKindDisposition frontmatterExemptionKind = "disposition"
	// fpgKindBaseline is a dated, temporary entry naming the task that owns the
	// conversion; it is removed when that conversion merges.
	fpgKindBaseline frontmatterExemptionKind = "baseline"
)

// frontmatterExemption is one entry of the guard's exemption and disposition set.
type frontmatterExemption struct {
	kind frontmatterExemptionKind
	// path is the repo-relative file the entry applies to.
	path string
	// line is 0 for a whole-file entry. A line-keyed entry applies only when the
	// hit is on that line AND the line still contains expect: a moved or edited
	// line stops being dispositioned and fails the guard.
	line int
	// expect is a required substring of the hit line for a line-keyed entry.
	expect string
	// reason records why the entry exists.
	reason string
	// owner and removeWhen are set on a dated baseline entry.
	owner      string
	removeWhen string
}

// frontmatterExemptions is the exact exemption and disposition set the guard
// subtracts. It equals the task's named set; the spec "equals the named set"
// pins it, so an addition or removal fails until this list and the spec change
// together.
var frontmatterExemptions = []frontmatterExemption{
	{
		kind:   fpgKindDisposition,
		path:   "pkg/decision-record.go",
		line:   141,
		expect: `builder.WriteString("---\n")`,
		reason: "DecisionRecord.Markdown writes the opening frontmatter fence, " +
			"not a reader (dispositioned by path+line)",
	},
	{
		kind:   fpgKindDisposition,
		path:   "pkg/decision-record.go",
		line:   148,
		expect: `builder.WriteString("---\n")`,
		reason: "DecisionRecord.Markdown writes the closing frontmatter fence, " +
			"not a reader (dispositioned by path+line)",
	},
}

// frontmatterHit is one probe match.
type frontmatterHit struct {
	probe string
	path  string
	line  int
	text  string
}

// frontmatterResult is what one scan found.
type frontmatterResult struct {
	// violations are non-exempt hits; the guard fails when this is non-empty.
	violations []frontmatterHit
	// stale are exemption entries that matched no raw hit; the guard fails so a
	// dead entry (for example a converted baseline file) is removed, not kept.
	stale []frontmatterExemption
	// raw is the number of hits before any exemption or disposition filtering.
	raw int
}

// scanFrontmatterProbes runs the three probes over the repository at root and
// applies the exemption and disposition set.
func scanFrontmatterProbes(
	root string,
	exemptions []frontmatterExemption,
) (frontmatterResult, error) {
	raw, err := scanFrontmatterProbeHits(root)
	if err != nil {
		return frontmatterResult{}, err
	}
	return applyFrontmatterExemptions(raw, exemptions), nil
}

func scanFrontmatterProbeHits(root string) ([]frontmatterHit, error) {
	var hits []frontmatterHit
	for _, probe := range frontmatterProbes {
		probeHits, err := runFrontmatterProbe(root, probe)
		if err != nil {
			return nil, err
		}
		hits = append(hits, probeHits...)
	}
	return hits, nil
}

func applyFrontmatterExemptions(
	raw []frontmatterHit,
	exemptions []frontmatterExemption,
) frontmatterResult {
	result := frontmatterResult{raw: len(raw)}
	used := make([]bool, len(exemptions))
	for _, hit := range raw {
		if isFrontmatterCommentLine(hit.text) {
			continue
		}
		index := matchFrontmatterExemption(exemptions, hit)
		if index >= 0 {
			used[index] = true
			continue
		}
		result.violations = append(result.violations, hit)
	}
	for index, exemption := range exemptions {
		if !used[index] {
			result.stale = append(result.stale, exemption)
		}
	}
	return result
}

func isFrontmatterCommentLine(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "//")
}

func matchFrontmatterExemption(exemptions []frontmatterExemption, hit frontmatterHit) int {
	for index, exemption := range exemptions {
		if exemption.path != hit.path {
			continue
		}
		if exemption.line != 0 && exemption.line != hit.line {
			continue
		}
		if exemption.expect != "" && !strings.Contains(hit.text, exemption.expect) {
			continue
		}
		return index
	}
	return -1
}

func runFrontmatterProbe(root string, probe frontmatterProbe) ([]frontmatterHit, error) {
	args := []string{"-C", root, "grep", "-n"}
	if probe.extended {
		args = append(args, "-E")
	}
	args = append(args, probe.pattern, "--")
	args = append(args, probe.pathspecs...)
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("run %s: %w", probe.name, err)
	}
	return parseFrontmatterHits(probe.name, string(out)), nil
}

func parseFrontmatterHits(probe string, output string) []frontmatterHit {
	var hits []frontmatterHit
	for _, line := range strings.Split(strings.TrimRight(output, "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		number, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		hits = append(hits, frontmatterHit{
			probe: probe, path: parts[0], line: number, text: parts[2],
		})
	}
	return hits
}

func frontmatterExemptionKeys(exemptions []frontmatterExemption) []string {
	keys := make([]string, 0, len(exemptions))
	for _, exemption := range exemptions {
		keys = append(keys, fmt.Sprintf("%s|%s|%d|%s",
			exemption.kind, exemption.path, exemption.line, exemption.expect))
	}
	return keys
}

func formatFrontmatterHits(hits []frontmatterHit) string {
	lines := make([]string, 0, len(hits))
	for _, hit := range hits {
		lines = append(lines, fmt.Sprintf("%s %s:%d: %s",
			hit.probe, hit.path, hit.line, strings.TrimSpace(hit.text)))
	}
	return strings.Join(lines, "\n")
}

func formatFrontmatterStale(exemptions []frontmatterExemption) string {
	lines := make([]string, 0, len(exemptions))
	for _, exemption := range exemptions {
		lines = append(lines, fmt.Sprintf("%s %s:%d matched no probe hit — remove the dead entry",
			exemption.kind, exemption.path, exemption.line))
	}
	return strings.Join(lines, "\n")
}

func fpgRepoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func fpgNewGitFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, string(out))
	}
	return root
}

func fpgWrite(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func fpgTrackAll(t *testing.T, root string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", root, "add", "-A").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, string(out))
	}
}

func fpgFileWithLineAt(line int, text string) string {
	return "package pkg\n" + strings.Repeat("\n", line-2) + text + "\n"
}

func TestFrontmatterProbeGuard(t *testing.T) {
	checkFrontmatterGuardCleanTree(t)
	checkFrontmatterGuardPlantedProbes(t)
	checkFrontmatterGuardNegativeControls(t)
	checkFrontmatterGuardDispositions(t)
	checkFrontmatterGuardExemptionSet(t)
}

func checkFrontmatterGuardCleanTree(t *testing.T) {
	t.Helper()
	result, err := scanFrontmatterProbes(fpgRepoRoot(t), frontmatterExemptions)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(result.violations) > 0 {
		t.Errorf("non-exempt frontmatter probe hits:\n%s",
			formatFrontmatterHits(result.violations))
	}
	if len(result.stale) > 0 {
		t.Errorf("stale exemption entries:\n%s", formatFrontmatterStale(result.stale))
	}
}

func checkFrontmatterGuardPlantedProbes(t *testing.T) {
	t.Helper()
	cases := []struct {
		name    string
		probe   string
		content string
	}{
		{
			name:    "probe 1 matches .Frontmatter",
			probe:   "probe-1-frontmatter-field",
			content: "package pkg\n\nvar x = task.Frontmatter\n",
		},
		{
			name:    "probe 2 matches a named symbol",
			probe:   "probe-2-named-symbols",
			content: "package pkg\n\nvar x = frontmatterValue\n",
		},
		{
			name:    "probe 3 matches the fence literal",
			probe:   "probe-3-rename-proof",
			content: "package pkg\n\nvar x = \"---\"\n",
		},
	}
	for _, c := range cases {
		root := fpgNewGitFixture(t)
		fpgWrite(t, root, "pkg/planted.go", c.content)
		fpgTrackAll(t, root)
		result, err := scanFrontmatterProbes(root, nil)
		if err != nil {
			t.Fatalf("%s: scan: %v", c.name, err)
		}
		if result.raw != 1 || len(result.violations) != 1 {
			t.Errorf("%s: want 1 hit and 1 violation, got raw=%d violations=%d",
				c.name, result.raw, len(result.violations))
			continue
		}
		if result.violations[0].probe != c.probe {
			t.Errorf("%s: want probe %q, got %q",
				c.name, c.probe, result.violations[0].probe)
		}
		if result.violations[0].path != "pkg/planted.go" || result.violations[0].line != 3 {
			t.Errorf("%s: want pkg/planted.go:3, got %s:%d",
				c.name, result.violations[0].path, result.violations[0].line)
		}
	}
}

func checkFrontmatterGuardNegativeControls(t *testing.T) {
	t.Helper()
	clean := []struct {
		name    string
		rel     string
		content string
	}{
		{
			name:    "comment line naming a probe token",
			rel:     "pkg/doc.go",
			content: "package pkg\n\n// frontmatterValue returns a scalar.\n",
		},
		{
			name:    ".py file",
			rel:     "hack/read.py",
			content: "frontmatterValue = \"---\"\n",
		},
		{
			name:    "_test.go file",
			rel:     "pkg/code_test.go",
			content: "package pkg\n\nvar x = frontmatterValue\n",
		},
		{
			name:    "testdata fixture for probe 3",
			rel:     "testdata/fixture.go",
			content: "package fixture\n\nvar x = \"---\"\n",
		},
	}
	for _, c := range clean {
		root := fpgNewGitFixture(t)
		fpgWrite(t, root, c.rel, c.content)
		fpgTrackAll(t, root)
		result, err := scanFrontmatterProbes(root, nil)
		if err != nil {
			t.Fatalf("%s: scan: %v", c.name, err)
		}
		if len(result.violations) != 0 {
			t.Errorf("%s: want no violations, got:\n%s",
				c.name, formatFrontmatterHits(result.violations))
		}
	}
	// The comment rule must not swallow a code line that merely carries a
	// trailing comment mentioning a probe token.
	root := fpgNewGitFixture(t)
	fpgWrite(t, root, "pkg/code.go", "package pkg\n\nvar x = frontmatterValue // comment\n")
	fpgTrackAll(t, root)
	result, err := scanFrontmatterProbes(root, nil)
	if err != nil {
		t.Fatalf("trailing comment: scan: %v", err)
	}
	if len(result.violations) != 1 {
		t.Errorf("trailing comment: want 1 violation, got %d", len(result.violations))
	}
}

func checkFrontmatterGuardDispositions(t *testing.T) {
	t.Helper()
	const expect = `builder.WriteString("---\n")`

	// A hit on an exempt path is ignored and the exemption is marked used.
	root := fpgNewGitFixture(t)
	fpgWrite(t, root, "pkg/decision-record.go",
		fpgFileWithLineAt(141, "\t"+expect))
	fpgTrackAll(t, root)
	exemptions := []frontmatterExemption{{
		kind: fpgKindDisposition, path: "pkg/decision-record.go", line: 141, expect: expect,
	}}
	result, err := scanFrontmatterProbes(root, exemptions)
	if err != nil {
		t.Fatalf("disposition match: scan: %v", err)
	}
	if len(result.violations) != 0 || len(result.stale) != 0 {
		t.Errorf("disposition match: want no violations or stale, got %d / %d",
			len(result.violations), len(result.stale))
	}

	// The same line one line lower is not dispositioned, and the entry is stale.
	root = fpgNewGitFixture(t)
	fpgWrite(t, root, "pkg/decision-record.go",
		fpgFileWithLineAt(142, "\t"+expect))
	fpgTrackAll(t, root)
	result, err = scanFrontmatterProbes(root, exemptions)
	if err != nil {
		t.Fatalf("disposition moved: scan: %v", err)
	}
	if len(result.violations) != 1 || len(result.stale) != 1 {
		t.Errorf("disposition moved: want 1 violation and 1 stale, got %d / %d",
			len(result.violations), len(result.stale))
	}

	// Changed content at the dispositioned line is not dispositioned.
	root = fpgNewGitFixture(t)
	fpgWrite(t, root, "pkg/decision-record.go", fpgFileWithLineAt(141, "\tvar x = \"---\""))
	fpgTrackAll(t, root)
	result, err = scanFrontmatterProbes(root, exemptions)
	if err != nil {
		t.Fatalf("disposition changed: scan: %v", err)
	}
	if len(result.violations) != 1 || len(result.stale) != 1 {
		t.Errorf("disposition changed: want 1 violation and 1 stale, got %d / %d",
			len(result.violations), len(result.stale))
	}
}

func checkFrontmatterGuardExemptionSet(t *testing.T) {
	t.Helper()
	want := []string{
		`disposition|pkg/decision-record.go|141|builder.WriteString("---\n")`,
		`disposition|pkg/decision-record.go|148|builder.WriteString("---\n")`,
	}
	got := frontmatterExemptionKeys(frontmatterExemptions)
	if len(got) != len(want) {
		t.Fatalf("exemption set: want %d entries, got %d: %v", len(want), len(got), got)
	}
	seen := make(map[string]bool, len(want))
	for _, key := range want {
		seen[key] = true
	}
	for _, key := range got {
		if !seen[key] {
			t.Errorf("exemption set: unexpected entry %q", key)
		}
	}
	for _, exemption := range frontmatterExemptions {
		if exemption.kind == fpgKindBaseline &&
			(exemption.owner == "" || exemption.removeWhen == "") {
			t.Errorf("baseline entry %s names no owner or removal trigger", exemption.path)
		}
	}
}
