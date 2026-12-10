// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("SessionPageIndex", func() {
	var vault string

	BeforeEach(func() {
		vault = GinkgoT().TempDir()
	})

	// stamp writes a page carrying a `claude_session_id`, in the quoted and
	// unquoted forms the vault really holds.
	stamp := func(dir, name, sessionID, quote string) {
		writeVaultFile(vault, dir, name+".md",
			"---\nclaude_session_id: "+quote+sessionID+quote+"\n---\n\n# body\n")
	}

	It("resolves a goal for a manager stamped on exactly one goal page", func() {
		stamp("24 Goals", "Hold the Open PR Count", "sess-goal", "")
		stamp("23 Topics", "Manager Layer", "sess-other", "")

		goal, goalPath, topic, topicPath := pkg.NewSessionPageIndex(vault).
			LookupPaths("sess-goal")

		Expect(goal).To(Equal("Hold the Open PR Count"))
		Expect(goalPath).To(Equal("24 Goals/Hold the Open PR Count.md"))
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())
	})

	It("resolves a topic when the session manages a topic page and no goal", func() {
		stamp("23 Topics", "AI Character Studio", "sess-topic", `"`)

		goal, _, topic, topicPath := pkg.NewSessionPageIndex(vault).LookupPaths("sess-topic")

		Expect(goal).To(BeEmpty())
		Expect(topic).To(Equal("AI Character Studio"))
		Expect(topicPath).To(Equal("23 Topics/AI Character Studio.md"))
	})

	// ⚠️ The criterion this test exists for: a session claimed by TWO pages
	// resolves nothing. `goalOf` picks the first in filename order, which is
	// right for a routing tier (it fails open to the fleet) and wrong for a
	// rendered link, where a guess is a wrong answer.
	It("resolves nothing when two goal pages claim the same session", func() {
		stamp("24 Goals", "Alpha", "sess-shared", "")
		stamp("24 Goals", "Beta", "sess-shared", "")

		goal, goalPath, topic, topicPath := pkg.NewSessionPageIndex(vault).
			LookupPaths("sess-shared")

		Expect(goal).To(BeEmpty())
		Expect(goalPath).To(BeEmpty())
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())
	})

	It("resolves nothing when a goal and a topic both claim the session", func() {
		stamp("24 Goals", "Alpha", "sess-both", "")
		stamp("23 Topics", "Some Topic", "sess-both", "")

		goal, _, topic, _ := pkg.NewSessionPageIndex(vault).LookupPaths("sess-both")

		Expect(goal).To(BeEmpty())
		Expect(topic).To(BeEmpty())
	})

	It("resolves nothing for a session stamped on no page", func() {
		stamp("24 Goals", "Alpha", "sess-goal", "")

		goal, goalPath, topic, topicPath := pkg.NewSessionPageIndex(vault).
			LookupPaths("sess-fleet-manager")

		Expect(goal).To(BeEmpty())
		Expect(goalPath).To(BeEmpty())
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())
	})

	It("resolves nothing when the vault is unconfigured or missing", func() {
		goal, goalPath, topic, topicPath := pkg.NewSessionPageIndex("").LookupPaths("sess-goal")
		Expect(goal).To(BeEmpty())
		Expect(goalPath).To(BeEmpty())
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())

		missing := filepath.Join(vault, "does-not-exist")
		goal, goalPath, topic, topicPath = pkg.NewSessionPageIndex(missing).LookupPaths("sess-goal")
		Expect(goal).To(BeEmpty())
		Expect(goalPath).To(BeEmpty())
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())
	})

	It("ignores a page whose stamp is empty", func() {
		Expect(os.MkdirAll(filepath.Join(vault, "24 Goals"), 0o750)).To(BeNil())
		Expect(
			os.WriteFile(
				filepath.Join(vault, "24 Goals", "Unstamped.md"),
				[]byte("---\nclaude_session_id: \"\"\n---\n"),
				0o600,
			),
		).To(BeNil())

		goal, _, _, _ := pkg.NewSessionPageIndex(vault).LookupPaths("")

		Expect(goal).To(BeEmpty())
	})

	// ⚠️ The criterion this test exists for: a page re-stamped in place is seen on
	// the next read, with no restart. The two stamps are the same byte length on
	// purpose, so a size-only cache key fails here and only `mtime` can detect the
	// rewrite.
	It("sees a page re-stamped in place", func() {
		stamp("24 Goals", "Hold the Open PR Count", "sess-old", "")
		goal, _, _, _ := pkg.NewSessionPageIndex(vault).LookupPaths("sess-old")
		Expect(goal).To(Equal("Hold the Open PR Count"))

		stamp("24 Goals", "Hold the Open PR Count", "sess-new", "")

		goal, _, _, _ = pkg.NewSessionPageIndex(vault).LookupPaths("sess-new")
		Expect(goal).To(Equal("Hold the Open PR Count"))
		goal, _, _, _ = pkg.NewSessionPageIndex(vault).LookupPaths("sess-old")
		Expect(goal).To(BeEmpty())
	})

	It("drops a page whose file is deleted", func() {
		stamp("24 Goals", "Hold the Open PR Count", "sess-gone", "")
		goal, _, _, _ := pkg.NewSessionPageIndex(vault).LookupPaths("sess-gone")
		Expect(goal).To(Equal("Hold the Open PR Count"))

		Expect(
			os.Remove(filepath.Join(vault, "24 Goals", "Hold the Open PR Count.md")),
		).To(Succeed())

		goal, _, _, _ = pkg.NewSessionPageIndex(vault).LookupPaths("sess-gone")
		Expect(goal).To(BeEmpty())
	})
})
