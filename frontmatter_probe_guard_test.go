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

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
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

func fpgRepoRoot() string {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return strings.TrimSpace(string(out))
}

func fpgNewGitFixture() string {
	root := ginkgo.GinkgoT().TempDir()
	out, err := exec.Command("git", "init", "-q", root).CombinedOutput()
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), string(out))
	return root
}

func fpgWrite(root, rel, content string) {
	path := filepath.Join(root, rel)
	gomega.Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(gomega.Succeed())
	gomega.Expect(os.WriteFile(path, []byte(content), 0o644)).To(gomega.Succeed())
}

func fpgTrackAll(root string) {
	out, err := exec.Command("git", "-C", root, "add", "-A").CombinedOutput()
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), string(out))
}

func fpgFileWithLineAt(line int, text string) string {
	return "package pkg\n" + strings.Repeat("\n", line-2) + text + "\n"
}

var _ = ginkgo.Describe("frontmatter probe guard", func() {
	ginkgo.It("passes on the clean tree with the named exemption set", func() {
		result, err := scanFrontmatterProbes(fpgRepoRoot(), frontmatterExemptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.violations).To(gomega.BeEmpty(),
			formatFrontmatterHits(result.violations))
		gomega.Expect(result.stale).To(gomega.BeEmpty(),
			formatFrontmatterStale(result.stale))
	})

	ginkgo.DescribeTable("fails on a planted hit for each probe",
		func(probe, rel, content string) {
			root := fpgNewGitFixture()
			fpgWrite(root, rel, content)
			fpgTrackAll(root)
			result, err := scanFrontmatterProbes(root, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(result.raw).To(gomega.Equal(1))
			gomega.Expect(result.violations).To(gomega.HaveLen(1))
			gomega.Expect(result.violations[0].probe).To(gomega.Equal(probe))
			gomega.Expect(result.violations[0].path).To(gomega.Equal(rel))
			gomega.Expect(result.violations[0].line).To(gomega.Equal(3))
		},
		ginkgo.Entry("probe 1 matches .Frontmatter", "probe-1-frontmatter-field",
			"pkg/planted.go", "package pkg\n\nvar x = task.Frontmatter\n"),
		ginkgo.Entry("probe 2 matches a named symbol", "probe-2-named-symbols",
			"pkg/planted.go", "package pkg\n\nvar x = frontmatterValue\n"),
		ginkgo.Entry("probe 3 matches the fence literal", "probe-3-rename-proof",
			"pkg/planted.go", "package pkg\n\nvar x = \"---\"\n"),
	)

	ginkgo.It("ignores a // comment line naming a probe token", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "pkg/doc.go", "package pkg\n\n// frontmatterValue returns a scalar.\n")
		fpgTrackAll(root)
		result, err := scanFrontmatterProbes(root, nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.raw).To(gomega.Equal(1))
		gomega.Expect(result.violations).To(gomega.BeEmpty())
	})

	ginkgo.It("still fails a code line carrying a trailing comment with a probe token", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "pkg/code.go", "package pkg\n\nvar x = frontmatterValue // comment\n")
		fpgTrackAll(root)
		result, err := scanFrontmatterProbes(root, nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.violations).To(gomega.HaveLen(1))
	})

	ginkgo.It("does not scan .py files", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "hack/read.py", "frontmatterValue = \"---\"\n")
		fpgTrackAll(root)
		result, err := scanFrontmatterProbes(root, nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.raw).To(gomega.BeZero())
	})

	ginkgo.It("does not scan _test.go files", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "pkg/code_test.go", "package pkg\n\nvar x = frontmatterValue\n")
		fpgTrackAll(root)
		result, err := scanFrontmatterProbes(root, nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.raw).To(gomega.BeZero())
	})

	ginkgo.It("does not scan testdata fixtures for probe 3", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "testdata/fixture.go", "package fixture\n\nvar x = \"---\"\n")
		fpgTrackAll(root)
		result, err := scanFrontmatterProbes(root, nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.raw).To(gomega.BeZero())
	})

	ginkgo.It("ignores a hit on an exempt path and marks the exemption used", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "pkg/decision-record.go", fpgFileWithLineAt(141, "\tvar x = \"---\""))
		fpgTrackAll(root)
		exemptions := []frontmatterExemption{{
			kind: fpgKindDisposition, path: "pkg/decision-record.go", line: 141,
			expect: `var x = "---"`,
		}}
		result, err := scanFrontmatterProbes(root, exemptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.violations).To(gomega.BeEmpty())
		gomega.Expect(result.stale).To(gomega.BeEmpty())
	})

	ginkgo.It("reports an exemption that matched nothing as stale", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "pkg/clean.go", "package pkg\n")
		fpgTrackAll(root)
		exemptions := []frontmatterExemption{{
			kind:       fpgKindBaseline,
			path:       "pkg/goalcondition/goalcondition.go",
			owner:      "some task",
			removeWhen: "conversion merges",
		}}
		result, err := scanFrontmatterProbes(root, exemptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.stale).To(gomega.HaveLen(1))
		gomega.Expect(result.stale[0].path).To(gomega.Equal("pkg/goalcondition/goalcondition.go"))
	})

	ginkgo.It("dispositions a line-keyed hit when line and content match", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "pkg/decision-record.go",
			fpgFileWithLineAt(141, "\t"+`builder.WriteString("---\n")`))
		fpgTrackAll(root)
		exemptions := []frontmatterExemption{{
			kind: fpgKindDisposition, path: "pkg/decision-record.go", line: 141,
			expect: `builder.WriteString("---\n")`,
		}}
		result, err := scanFrontmatterProbes(root, exemptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.violations).To(gomega.BeEmpty())
		gomega.Expect(result.stale).To(gomega.BeEmpty())
	})

	ginkgo.It("fails a line-keyed disposition when the line moved", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "pkg/decision-record.go",
			fpgFileWithLineAt(142, "\t"+`builder.WriteString("---\n")`))
		fpgTrackAll(root)
		exemptions := []frontmatterExemption{{
			kind: fpgKindDisposition, path: "pkg/decision-record.go", line: 141,
			expect: `builder.WriteString("---\n")`,
		}}
		result, err := scanFrontmatterProbes(root, exemptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.violations).To(gomega.HaveLen(1))
		gomega.Expect(result.stale).To(gomega.HaveLen(1))
	})

	ginkgo.It("fails a line-keyed disposition when the line content changed", func() {
		root := fpgNewGitFixture()
		fpgWrite(root, "pkg/decision-record.go", fpgFileWithLineAt(141, "\tvar x = \"---\""))
		fpgTrackAll(root)
		exemptions := []frontmatterExemption{{
			kind: fpgKindDisposition, path: "pkg/decision-record.go", line: 141,
			expect: `builder.WriteString("---\n")`,
		}}
		result, err := scanFrontmatterProbes(root, exemptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.violations).To(gomega.HaveLen(1))
		gomega.Expect(result.stale).To(gomega.HaveLen(1))
	})

	ginkgo.It("equals the task's named exemption and disposition set", func() {
		want := []string{
			`disposition|pkg/decision-record.go|141|builder.WriteString("---\n")`,
			`disposition|pkg/decision-record.go|148|builder.WriteString("---\n")`,
		}
		gomega.Expect(frontmatterExemptionKeys(frontmatterExemptions)).To(gomega.ConsistOf(want))
	})

	ginkgo.It("names an owning task and removal trigger on every baseline entry", func() {
		for _, exemption := range frontmatterExemptions {
			if exemption.kind != fpgKindBaseline {
				continue
			}
			gomega.Expect(exemption.owner).NotTo(gomega.BeEmpty())
			gomega.Expect(exemption.removeWhen).NotTo(gomega.BeEmpty())
		}
	})
})
