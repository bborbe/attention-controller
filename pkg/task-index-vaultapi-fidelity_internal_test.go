// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	libtime "github.com/bborbe/time"
)

// writeFixture writes one fixture page under the vault root.
func writeFixture(t *testing.T, root, dir, name, body string) {
	t.Helper()
	full := filepath.Join(root, dir, name+".md")
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

// indexOver builds the vault-api-backed index over a fixture vault.
//
// ⚠️ A non-empty name, because "" is the documented "no vault-api read" state:
// the index would short-circuit and every fidelity case would compare against an
// empty index. The fixture client ignores the name.
func indexOver(t *testing.T, root string) TaskIndex {
	t.Helper()
	return NewVaultAPITaskIndex(
		context.Background(),
		fixtureVaultClient(root),
		"fixture",
		libtime.NewCurrentDateTime(),
	)
}

// ⚠️ These six cases are the fixture-fidelity bar: each one is a shape the
// file-backed index already handles, so the vault-api-backed index must answer
// identically. They are here rather than in the file-backed suite because they
// are what makes a later "green" mean something.
//
//nolint:funlen // the fixture matrix is the point; splitting it would hide the cases
func TestVaultAPIIndexFidelity(t *testing.T) {
	cases := []struct {
		name    string
		fixture func(root string)
		session string
		want    string
		wantOK  bool
	}{
		{
			name: "two files sharing one id, one still in flight",
			fixture: func(root string) {
				// The in-flight file sorts first, so a tie-break that took the last
				// file read would pick the completed one.
				writeFixture(t, root, taskDirName, "Newer Task",
					"---\nclaude_session_id: session-b\nstatus: active\n---\n")
				writeFixture(t, root, taskDirName, "Older Task",
					"---\nclaude_session_id: session-b\nstatus: completed\n---\n")
			},
			session: "session-b", want: "Newer Task", wantOK: true,
		},
		{
			name: "two files sharing one id, both terminal",
			fixture: func(root string) {
				writeFixture(t, root, taskDirName, "Alpha Task",
					"---\nclaude_session_id: session-c\nstatus: completed\n---\n")
				writeFixture(t, root, taskDirName, "Beta Task",
					"---\nclaude_session_id: session-c\nstatus: aborted\n---\n")
			},
			session: "session-c", want: "Beta Task", wantOK: true,
		},
		{
			name: "a single-quoted goals entry",
			fixture: func(root string) {
				writeFixture(t, root, goalDirName, "Quoted Goal", "---\ntitle: Quoted Goal\n---\n")
				writeFixture(t, root, taskDirName, "Quoted Task",
					"---\nclaude_session_id: session-d\ngoals:\n  - '[[Quoted Goal]]'\n---\n")
			},
			session: "session-d", want: "Quoted Task", wantOK: true,
		},
		{
			name: "a single-quoted goals entry whose apostrophe YAML doubled",
			fixture: func(root string) {
				writeFixture(t, root, goalDirName, "It's a Goal", "---\ntitle: It's a Goal\n---\n")
				writeFixture(t, root, taskDirName, "Apostrophe Task",
					"---\nclaude_session_id: session-e\ngoals:\n  - '[[It''s a Goal]]'\n---\n")
			},
			session: "session-e", want: "Apostrophe Task", wantOK: true,
		},
		{
			name: "a task whose goals list names two entries",
			fixture: func(root string) {
				writeFixture(t, root, goalDirName, "First Goal", "---\ntitle: First Goal\n---\n")
				writeFixture(t, root, goalDirName, "Second Goal", "---\ntitle: Second Goal\n---\n")
				writeFixture(
					t,
					root,
					taskDirName,
					"Two Goals",
					"---\nclaude_session_id: session-f\ngoals:\n  - \"[[First Goal]]\"\n  - \"[[Second Goal]]\"\n---\n",
				)
			},
			session: "session-f", want: "Two Goals", wantOK: true,
		},
		{
			name: "a topic page carrying a Goals subheading instead",
			fixture: func(root string) {
				writeFixture(t, root, goalDirName, "Sub Goal", "---\ntitle: Sub Goal\n---\n")
				writeFixture(t, root, topicDirName, "Sub Topic",
					"---\ntitle: Sub Topic\n---\n\n### Goals\n\n- [[Sub Goal]]\n")
				writeFixture(t, root, taskDirName, "Sub Task",
					"---\nclaude_session_id: session-g\ngoals:\n  - \"[[Sub Goal]]\"\n---\n")
			},
			session: "session-g", want: "Sub Task", wantOK: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			c.fixture(root)
			index := indexOver(t, root)
			task, ok := index.Lookup(c.session)
			if ok != c.wantOK {
				t.Fatalf("Lookup ok = %v, want %v", ok, c.wantOK)
			}
			if ok && task.Name != c.want {
				t.Fatalf("Lookup name = %q, want %q", task.Name, c.want)
			}
		})
	}
}

// A topic directory holding an unreadable entry must not break the index.
func TestVaultAPIIndexFidelityUnreadableTopicEntry(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, goalDirName, "A Goal", "---\ntitle: A Goal\n---\n")
	writeFixture(t, root, taskDirName, "A Task",
		"---\nclaude_session_id: session-h\ngoals:\n  - \"[[A Goal]]\"\n---\n")
	writeFixture(
		t,
		root,
		topicDirName,
		"A Topic",
		"---\ntitle: A Topic\n---\n\n## Goals\n\n- [[A Goal]]\n",
	)
	// An unreadable .md entry beside it.
	bad := filepath.Join(root, topicDirName, "Bad Topic.md")
	if err := os.WriteFile(bad, []byte("---\n"), 0o000); err != nil {
		t.Fatalf("write %s: %v", bad, err)
	}
	t.Cleanup(func() { _ = os.Chmod(bad, 0o600) })

	index := indexOver(t, root)
	task, ok := index.Lookup("session-h")
	if !ok {
		t.Fatal("Lookup missed a task whose topic directory holds an unreadable entry")
	}
	if task.TopicName != "A Topic" {
		t.Fatalf("TopicName = %q, want %q", task.TopicName, "A Topic")
	}
}
