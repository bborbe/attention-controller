// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"os"
	"path/filepath"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// writeVaultFile writes one file under <vault>/<dir>/. Written as raw text
// rather than through a parser, so the fixture is the *file shape* the vault
// actually holds and a rename in the reader cannot make a fixture agree with
// itself.
func writeVaultFile(vault, dir, name, content string) {
	path := filepath.Join(vault, dir)
	Expect(os.MkdirAll(path, 0o750)).To(BeNil())
	Expect(os.WriteFile(filepath.Join(path, name), []byte(content), 0o600)).To(BeNil())
}

// writeVaultTask writes one task file under <vault>/25 Tasks/, the directory the
// index reads.
func writeVaultTask(vault, name, content string) {
	writeVaultFile(vault, "25 Tasks", name, content)
}

var _ = Describe("TaskIndex", func() {
	// clock is frozen in BeforeEach so the refresh window is measured from a
	// fixed instant; the refresh specs advance it with SetNow rather than
	// sleeping, per the repo's time-injection rule.
	var clock libtime.CurrentDateTime

	BeforeEach(func() {
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(clock.Now())
	})

	// Each entry builds its own vault and returns the directory the index is
	// built from, so the "does not exist" case can point the index at a path
	// nothing ever created.
	DescribeTable("resolves the task recorded for a session",
		func(build func(root string) string, sessionID, wantName, wantPath string, wantOK bool) {
			vault := build(GinkgoT().TempDir())

			task, ok := fixtureTaskIndex(vault, clock).Lookup(sessionID)

			Expect(ok).To(Equal(wantOK))
			Expect(task.Name).To(Equal(wantName))
			Expect(task.Path).To(Equal(wantPath))
		},
		Entry("a file with a valid claude_session_id",
			func(root string) string {
				writeVaultTask(root, "Fix the board.md",
					"---\nclaude_session_id: session-a\nstatus: active\n---\nbody\n")
				return root
			},
			"session-a", "Fix the board", "25 Tasks/Fix the board.md", true),
		Entry("a file with no claude_session_id",
			func(root string) string {
				writeVaultTask(root, "No Session.md", "---\ntitle: No Session\n---\n")
				return root
			},
			"session-a", "", "", false),
		Entry("a file with an empty claude_session_id",
			func(root string) string {
				writeVaultTask(root, "Empty.md", "---\nclaude_session_id:\n---\n")
				return root
			},
			"", "", "", false),
		Entry("a file whose claude_session_id is only whitespace",
			func(root string) string {
				writeVaultTask(root, "Blank.md", "---\nclaude_session_id:    \n---\n")
				return root
			},
			"", "", "", false),
		Entry("a file with no frontmatter block",
			func(root string) string {
				writeVaultTask(root, "Plain.md", "# Plain\n\nclaude_session_id: session-a\n")
				return root
			},
			"session-a", "", "", false),
		Entry("a file whose frontmatter block is never closed",
			func(root string) string {
				writeVaultTask(root, "Unclosed.md", "---\nclaude_session_id: session-a\n")
				return root
			},
			"session-a", "", "", false),
		Entry("a non-markdown file",
			func(root string) string {
				writeVaultTask(root, "Notes.txt", "---\nclaude_session_id: session-a\n---\n")
				return root
			},
			"session-a", "", "", false),
		Entry("two files sharing one id, one still in flight",
			func(root string) string {
				// The in-flight file sorts *first*, so a tie-break that simply
				// took the last file read would pick the completed one.
				writeVaultTask(root, "Newer Task.md",
					"---\nclaude_session_id: session-b\nstatus: active\n---\n")
				writeVaultTask(root, "Older Task.md",
					"---\nclaude_session_id: session-b\nstatus: completed\n---\n")
				return root
			},
			"session-b", "Newer Task", "25 Tasks/Newer Task.md", true),
		Entry("two files sharing one id, both terminal",
			func(root string) string {
				writeVaultTask(root, "Alpha Task.md",
					"---\nclaude_session_id: session-c\nstatus: completed\n---\n")
				writeVaultTask(root, "Beta Task.md",
					"---\nclaude_session_id: session-c\nstatus: aborted\n---\n")
				return root
			},
			"session-c", "Beta Task", "25 Tasks/Beta Task.md", true),
		Entry("a quoted claude_session_id",
			func(root string) string {
				writeVaultTask(root, "Quoted.md",
					"---\nclaude_session_id: \"session-q\"\n---\n")
				return root
			},
			"session-q", "Quoted", "25 Tasks/Quoted.md", true),
		Entry("a session recorded only in metrics_sessions",
			func(root string) string {
				writeVaultTask(root, "Metrics Only.md",
					"---\nmetrics_sessions:\n"+
						"    - session_id: session-m\n"+
						"      started_at: \"2026-11-25T17:03:49+01:00\"\n---\n")
				return root
			},
			"session-m", "Metrics Only", "25 Tasks/Metrics Only.md", true),
		Entry("a metrics_sessions entry with an indented id and a trailing comment",
			func(root string) string {
				writeVaultTask(root, "Indented.md",
					"---\nmetrics_sessions:\n"+
						"    -\n"+
						"      session_id: session-indented\n"+
						"    - session_id: session-commented # note\n---\n")
				return root
			},
			"session-commented", "Indented", "25 Tasks/Indented.md", true),
		Entry("a file with CRLF line endings",
			func(root string) string {
				writeVaultTask(root, "Crlf.md",
					"---\r\nclaude_session_id: session-crlf\r\n---\r\n")
				return root
			},
			"session-crlf", "Crlf", "25 Tasks/Crlf.md", true),
		Entry("two files sharing one id, one only listing it in metrics_sessions",
			func(root string) string {
				// The lister sorts first, so a tie-break that took the last file
				// read would pick the explicit stamp by accident; the assertion is
				// that the STAMP wins, whichever order they are read in.
				writeVaultTask(root, "A Lister.md",
					"---\nmetrics_sessions:\n    - session_id: session-tie\n---\n")
				writeVaultTask(root, "B Stamped.md",
					"---\nclaude_session_id: session-tie\nstatus: active\n---\n")
				return root
			},
			"session-tie", "B Stamped", "25 Tasks/B Stamped.md", true),
		Entry("a vault directory that does not exist",
			func(root string) string {
				return filepath.Join(root, "does-not-exist")
			},
			"session-a", "", "", false),
	)

	// The goal rung, driven through the same exported constructor. The fixtures
	// write the *file shape* the vault actually holds — raw frontmatter text,
	// never a value marshalled from a struct — so a rename in the reader cannot
	// make a fixture agree with itself.
	DescribeTable(
		"resolves the goal and the topic a task's goals name",
		func(build func(root string) string, sessionID, wantGoalName, wantGoalPath, wantTopicName, wantTopicPath string) {
			vault := build(GinkgoT().TempDir())

			task, _ := fixtureTaskIndex(vault, clock).Lookup(sessionID)

			Expect(task.GoalName).To(Equal(wantGoalName))
			Expect(task.GoalPath).To(Equal(wantGoalPath))
			Expect(task.TopicName).To(Equal(wantTopicName))
			Expect(task.TopicPath).To(Equal(wantTopicPath))
		},
		Entry("a task whose goals list names a goal a topic lists",
			func(root string) string {
				writeVaultTask(
					root,
					"Fix the board.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Fix the Board]]\"\n---\nbody\n",
				)
				writeVaultFile(root, "24 Goals", "Fix the Board.md",
					"---\ntitle: Fix the Board\n---\n")
				writeVaultFile(root, "23 Topics", "Attention Board Polish.md",
					"---\ntitle: Attention Board Polish\n---\n\n## Goals\n\n- [[Fix the Board]]\n")
				return root
			},
			"session-a",
			"Fix the Board", "24 Goals/Fix the Board.md",
			"Attention Board Polish", "23 Topics/Attention Board Polish.md"),
		Entry("a task whose goals is the inline empty form",
			func(root string) string {
				writeVaultTask(root, "Empty Goals.md",
					"---\nclaude_session_id: session-a\ngoals: []\n---\n")
				writeVaultFile(root, "24 Goals", "Fix the Board.md",
					"---\ntitle: Fix the Board\n---\n")
				return root
			},
			"session-a", "", "", "", ""),
		Entry("a task whose goals list names two entries",
			func(root string) string {
				// The first is the one rendered; the second must appear in no
				// field, so its goal file and its topic both exist and are both
				// reachable only if the wrong entry won.
				writeVaultTask(
					root,
					"Two Goals.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[First Goal]]\"\n  - \"[[Second Goal]]\"\n---\n",
				)
				writeVaultFile(root, "24 Goals", "First Goal.md", "---\ntitle: First Goal\n---\n")
				writeVaultFile(root, "24 Goals", "Second Goal.md", "---\ntitle: Second Goal\n---\n")
				writeVaultFile(root, "23 Topics", "First Topic.md",
					"---\ntitle: First Topic\n---\n\n## Goals\n\n- [[First Goal]]\n")
				writeVaultFile(root, "23 Topics", "Second Topic.md",
					"---\ntitle: Second Topic\n---\n\n## Goals\n\n- [[Second Goal]]\n")
				return root
			},
			"session-a",
			"First Goal", "24 Goals/First Goal.md",
			"First Topic", "23 Topics/First Topic.md"),
		Entry("a task whose goals names a title with no file under 24 Goals",
			func(root string) string {
				writeVaultTask(root, "Missing Goal.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Missing Goal]]\"\n---\n")
				writeVaultFile(root, "23 Topics", "Missing Topic.md",
					"---\ntitle: Missing Topic\n---\n\n## Goals\n\n- [[Missing Goal]]\n")
				return root
			},
			"session-a", "", "", "", ""),
		Entry("a goal file that no topic lists",
			func(root string) string {
				// The dominant live case: a goal resolves and no topic does.
				writeVaultTask(root, "Lonely Goal.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Lonely Goal]]\"\n---\n")
				writeVaultFile(root, "24 Goals", "Lonely Goal.md",
					"---\ntitle: Lonely Goal\n---\n")
				return root
			},
			"session-a",
			"Lonely Goal", "24 Goals/Lonely Goal.md", "", ""),
		Entry("a goal named in a topic page's prose but not under its Goals heading",
			func(root string) string {
				writeVaultTask(root, "Prose Goal.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Prose Goal]]\"\n---\n")
				writeVaultFile(root, "24 Goals", "Prose Goal.md",
					"---\ntitle: Prose Goal\n---\n")
				writeVaultFile(
					root,
					"23 Topics",
					"Prose Topic.md",
					"---\ntitle: Prose Topic\n---\n\nWe should work on [[Prose Goal]] soon.\n\n## Goals\n\n- [[Some Other Goal]]\n\n## Notes\n\n- [[Prose Goal]]\n",
				)
				return root
			},
			"session-a",
			"Prose Goal", "24 Goals/Prose Goal.md", "", ""),
		Entry("a topic Goals section listing a title that exists only under 25 Tasks",
			func(root string) string {
				// ⚠️ The existence guard, and the only case that asserts it. The
				// section mixes goals and tasks, so an implementation that trusted
				// it would resolve a task title as a goal.
				writeVaultTask(root, "Shared Title.md", "---\nclaude_session_id: some-other\n---\n")
				writeVaultTask(root, "Goal Carrier.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Shared Title]]\"\n---\n")
				writeVaultFile(root, "23 Topics", "Mixer.md",
					"---\ntitle: Mixer\n---\n\n## Goals\n\n- [[Shared Title]]\n")
				return root
			},
			"session-a", "", "", "", ""),
		Entry("a single-quoted goals entry",
			func(root string) string {
				writeVaultTask(root, "Single Quoted.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - '[[Quote Goal]]'\n---\n")
				writeVaultFile(root, "24 Goals", "Quote Goal.md", "---\ntitle: Quote Goal\n---\n")
				writeVaultFile(root, "23 Topics", "Quote Topic.md",
					"---\ntitle: Quote Topic\n---\n\n## Goals\n\n- [[Quote Goal]]\n")
				return root
			},
			"session-a",
			"Quote Goal", "24 Goals/Quote Goal.md",
			"Quote Topic", "23 Topics/Quote Topic.md"),
		Entry("a single-quoted goals entry whose apostrophe YAML doubled",
			func(root string) string {
				// ⚠️ The vault writes a title containing an apostrophe as
				// `'[[Owner''s Goal]]'` — YAML's escape for one literal quote
				// inside a single-quoted scalar. A reader that keeps the doubled
				// quote matches no goal file, so the task resolves no goal and
				// GoalScope.Foreign fail-opens on it.
				writeVaultTask(root, "Apostrophe Goal.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - '[[Owner''s Goal]]'\n---\n")
				writeVaultFile(root, "24 Goals", "Owner's Goal.md",
					"---\ntitle: Owner's Goal\n---\n")
				return root
			},
			"session-a",
			"Owner's Goal", "24 Goals/Owner's Goal.md", "", ""),
		Entry("a 4-space-indented goals entry",
			func(root string) string {
				writeVaultTask(root, "Indented.md",
					"---\nclaude_session_id: session-a\ngoals:\n    - \"[[Indent Goal]]\"\n---\n")
				writeVaultFile(root, "24 Goals", "Indent Goal.md",
					"---\ntitle: Indent Goal\n---\n")
				writeVaultFile(root, "23 Topics", "Indent Topic.md",
					"---\ntitle: Indent Topic\n---\n\n## Goals\n\n- [[Indent Goal]]\n")
				return root
			},
			"session-a",
			"Indent Goal", "24 Goals/Indent Goal.md",
			"Indent Topic", "23 Topics/Indent Topic.md"),
		Entry("a goals entry carrying an alias",
			func(root string) string {
				writeVaultTask(
					root,
					"Aliased.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Alias Goal|display]]\"\n---\n",
				)
				writeVaultFile(root, "24 Goals", "Alias Goal.md", "---\ntitle: Alias Goal\n---\n")
				writeVaultFile(root, "23 Topics", "Alias Topic.md",
					"---\ntitle: Alias Topic\n---\n\n## Goals\n\n- [[Alias Goal]]\n")
				return root
			},
			"session-a",
			"Alias Goal", "24 Goals/Alias Goal.md",
			"Alias Topic", "23 Topics/Alias Topic.md"),
		Entry("a bare-title goals entry with no wikilink brackets",
			func(root string) string {
				writeVaultTask(root, "Bare Title.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - Bare Goal\n---\n")
				writeVaultFile(root, "24 Goals", "Bare Goal.md", "---\ntitle: Bare Goal\n---\n")
				return root
			},
			"session-a", "", "", "", ""),
		Entry("a topic page carrying no Goals heading",
			func(root string) string {
				writeVaultTask(root, "No Heading.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Heading Goal]]\"\n---\n")
				writeVaultFile(root, "24 Goals", "Heading Goal.md",
					"---\ntitle: Heading Goal\n---\n")
				writeVaultFile(root, "23 Topics", "No Heading Topic.md",
					"---\ntitle: No Heading Topic\n---\n\n- [[Heading Goal]]\n")
				return root
			},
			"session-a",
			"Heading Goal", "24 Goals/Heading Goal.md", "", ""),
		Entry("a topic page carrying a Goals subheading instead",
			func(root string) string {
				writeVaultTask(root, "Subheading.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Subheading Goal]]\"\n---\n")
				writeVaultFile(root, "24 Goals", "Subheading Goal.md",
					"---\ntitle: Subheading Goal\n---\n")
				writeVaultFile(root, "23 Topics", "Subheading Topic.md",
					"---\ntitle: Subheading Topic\n---\n\n### Goals\n\n- [[Subheading Goal]]\n")
				return root
			},
			"session-a",
			"Subheading Goal", "24 Goals/Subheading Goal.md", "", ""),
		Entry("two topic pages listing one goal, with a subdirectory and a non-markdown file",
			func(root string) string {
				// The first topic found wins — with os.ReadDir's sorted order that
				// is the lexicographically first topic path. The subdirectory and
				// the `.txt` file must be skipped rather than read.
				writeVaultTask(root, "Shared Goal.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Shared Goal]]\"\n---\n")
				writeVaultFile(root, "24 Goals", "Shared Goal.md",
					"---\ntitle: Shared Goal\n---\n")
				writeVaultFile(root, "23 Topics", "B Topic.md",
					"---\ntitle: B Topic\n---\n\n## Goals\n\n- [[Shared Goal]]\n")
				writeVaultFile(root, "23 Topics", "A Topic.md",
					"---\ntitle: A Topic\n---\n\n## Goals\n\n- [[Shared Goal]]\n")
				writeVaultFile(root, "23 Topics", "notes.txt", "not markdown\n")
				writeVaultFile(
					root,
					"23 Topics/Sub",
					"nested.md",
					"## Goals\n\n- [[Shared Goal]]\n",
				)
				return root
			},
			"session-a",
			"Shared Goal", "24 Goals/Shared Goal.md",
			"A Topic", "23 Topics/A Topic.md"),
		Entry("a topic directory holding an unreadable .md entry",
			func(root string) string {
				writeVaultTask(root, "Broken Link.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Broken Goal]]\"\n---\n")
				writeVaultFile(root, "24 Goals", "Broken Goal.md",
					"---\ntitle: Broken Goal\n---\n")
				writeVaultFile(root, "23 Topics", "Intact Topic.md",
					"---\ntitle: Intact Topic\n---\n\n## Goals\n\n- [[Broken Goal]]\n")
				Expect(os.Symlink(
					"does-not-exist.md",
					filepath.Join(root, "23 Topics", "Dangling.md"),
				)).To(BeNil())
				return root
			},
			"session-a",
			"Broken Goal", "24 Goals/Broken Goal.md",
			"Intact Topic", "23 Topics/Intact Topic.md"),
		Entry("a vault with no 24 Goals directory at all",
			func(root string) string {
				writeVaultTask(root, "No Goals Dir.md",
					"---\nclaude_session_id: session-a\ngoals:\n  - \"[[Any Goal]]\"\n---\n")
				return root
			},
			"session-a", "", "", "", ""),
		Entry("a task using the singular goal key",
			func(root string) string {
				writeVaultTask(root, "Singular.md",
					"---\nclaude_session_id: session-a\ngoal:\n  - \"[[Fix the Board]]\"\n---\n")
				writeVaultFile(root, "24 Goals", "Fix the Board.md",
					"---\ntitle: Fix the Board\n---\n")
				writeVaultFile(root, "23 Topics", "Attention Board Polish.md",
					"---\ntitle: Attention Board Polish\n---\n\n## Goals\n\n- [[Fix the Board]]\n")
				return root
			},
			"session-a", "", "", "", ""),
	)

})
