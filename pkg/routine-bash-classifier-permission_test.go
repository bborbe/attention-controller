// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// The bridge's payload route: one call shape, whatever the tool. The classifier
// itself owns the per-tool rules; the bridge owns only that the card's own
// `Tool: text` form reaches it intact and that no verdict is invented on failure.
var _ = Describe("permission tierer bridge", func() {
	var (
		ctx     context.Context
		dir     string
		argv    string
		timeout time.Duration
	)

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		argv = filepath.Join(dir, "argv")
		timeout = 5 * time.Second
	})

	// newTierer builds the real exec client against a fake claude-wrapper that
	// records its argv and answers tier.
	newTierer := func(tier string) pkg.PermissionTierer {
		script := writeFakeClassifier(dir, filepath.Join(dir, "runs"), fmt.Sprintf(
			`printf '%%s\n' "$0" "$@" > '%s'; echo '{"tier":"%s"}'`,
			argv,
			tier,
		))
		return pkg.NewPermissionTierer(
			script, []string{pkg.RoutineBashClassifierSubcommand}, timeout,
		)
	}

	argvLines := func() []string {
		content, err := os.ReadFile(argv)
		Expect(err).NotTo(HaveOccurred())
		return strings.Split(strings.TrimSpace(string(content)), "\n")
	}

	DescribeTable("passes the record's own Tool: prefix as --payload",
		func(payload string) {
			tierer := newTierer(pkg.RoutineBashTierManager)

			tier, err := tierer.ClassifyPayload(ctx, payload)
			Expect(err).To(BeNil())
			Expect(tier).To(Equal(pkg.RoutineBashTierManager))

			lines := argvLines()
			Expect(
				lines,
			).To(HaveLen(4), "binary, subcommand, --payload, and the payload — nothing else")
			Expect(lines[1]).To(Equal(pkg.RoutineBashClassifierSubcommand))
			Expect(lines[2]).To(Equal("--payload"))
			// ⚠️ The exact payload, prefix included: a bridge that rewrote it to
			// `Bash: <text>` would still be Bash-only and would pass a
			// contains-the-command assertion.
			Expect(lines[3]).To(Equal(payload))
		},
		Entry("Bash", "Bash: ls -la && rm -rf build"),
		Entry("Edit", "Edit: /Users/example/workspace/settings.json"),
		Entry("Write", "Write: /Users/example/workspace/notes.md"),
		Entry("Read", "Read: /Users/example/.claude/settings.json"),
		Entry("MultiEdit", "MultiEdit: /Users/example/workspace/a.go"),
		Entry("NotebookEdit", "NotebookEdit: /Users/example/workspace/a.ipynb"),
		Entry("Skill", "Skill: /deploy prod"),
		Entry("MCP", `mcp__atlassian__createJiraIssue: {"project":"IT"}`),
	)

	It("returns the operator tier unchanged", func() {
		tierer := newTierer(pkg.RoutineBashTierOperator)
		tier, err := tierer.ClassifyPayload(ctx, "Write: /Users/example/workspace/notes.md")
		Expect(err).To(BeNil())
		Expect(tier).To(Equal(pkg.RoutineBashTierOperator))
	})

	DescribeTable("reports an unreadable classifier as an error, never a tier",
		func(body string) {
			script := writeFakeClassifier(dir, filepath.Join(dir, "runs"), body)
			tierer := pkg.NewPermissionTierer(
				script, []string{pkg.RoutineBashClassifierSubcommand}, timeout,
			)

			tier, err := tierer.ClassifyPayload(ctx, "Edit: /Users/example/workspace/a.go")
			Expect(err).NotTo(BeNil())
			Expect(tier).To(BeEmpty())
		},
		Entry("non-zero exit", `echo '{"tier":"manager"}'; exit 3`),
		Entry("empty stdout", ``),
		Entry("non-JSON stdout", `echo 'manager'`),
		Entry("unknown tier", `echo '{"tier":"allow"}'`),
	)

	It("reports a missing classifier binary as an error", func() {
		tierer := pkg.NewPermissionTierer(
			filepath.Join(dir, "absent", "claude-wrapper"),
			[]string{pkg.RoutineBashClassifierSubcommand},
			timeout,
		)
		tier, err := tierer.ClassifyPayload(ctx, "Edit: /Users/example/workspace/a.go")
		Expect(err).NotTo(BeNil())
		Expect(tier).To(BeEmpty())
	})

	It("reports a timeout as an error", func() {
		script := writeFakeClassifier(dir, filepath.Join(dir, "runs"),
			`sleep 10; echo '{"tier":"manager"}'`)
		tierer := pkg.NewPermissionTierer(
			script, []string{pkg.RoutineBashClassifierSubcommand}, 200*time.Millisecond,
		)

		tier, err := tierer.ClassifyPayload(ctx, "Edit: /Users/example/workspace/a.go")
		Expect(err).NotTo(BeNil())
		Expect(tier).To(BeEmpty())
	})
})
