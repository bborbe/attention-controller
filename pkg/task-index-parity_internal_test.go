// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"testing"

	libtime "github.com/bborbe/time"
)

// TestVaultAPIIndexParity proves the vault-api-backed index answers exactly what
// the file-backed one answers, over the same fixture vault.
//
// ⚠️ This is the criterion box (iii) rests on, and it is why the comparison is a
// SPEC rather than a one-off capture: the old reader is deleted in the same
// change, so a recorded golden would be the only evidence — and a golden is only
// as good as the run that produced it. Comparing live means the assertion runs on
// every CI pass until the old index goes, and cannot silently rot.
func TestVaultAPIIndexParity(t *testing.T) {
	root := t.TempDir()

	writeFixture(t, root, goalDirName, "Parity Goal", "---\ntitle: Parity Goal\n---\n")
	writeFixture(t, root, goalDirName, "Second Goal", "---\ntitle: Second Goal\n---\n")
	writeFixture(t, root, topicDirName, "Parity Topic",
		"---\ntitle: Parity Topic\n---\n\n## Goals\n\n- [[Parity Goal]]\n")
	writeFixture(t, root, taskDirName, "Anchored Task",
		"---\nclaude_session_id: parity-1\nstatus: in_progress\nphase: execution\n"+
			"goals:\n  - \"[[Parity Goal]]\"\n---\n")
	writeFixture(t, root, taskDirName, "Metrics Only Task",
		"---\nmetrics_sessions:\n  - session_id: parity-2\nstatus: next\n"+
			"goals:\n  - \"[[Second Goal]]\"\n---\n")
	writeFixture(t, root, taskDirName, "No Session Task",
		"---\nstatus: next\n---\n")
	writeFixture(t, root, taskDirName, "Shared A",
		"---\nclaude_session_id: parity-3\nstatus: completed\n---\n")
	writeFixture(t, root, taskDirName, "Shared B",
		"---\nclaude_session_id: parity-3\nstatus: active\n---\n")

	oldIndex := NewTaskIndex(context.Background(), root, libtime.NewCurrentDateTime())
	newIndex := NewVaultAPITaskIndex(
		context.Background(), fixtureVaultClient(root), "", libtime.NewCurrentDateTime(),
	)

	for _, session := range []string{"parity-1", "parity-2", "parity-3", "absent"} {
		oldTask, oldOK := oldIndex.Lookup(session)
		newTask, newOK := newIndex.Lookup(session)
		if oldOK != newOK {
			t.Fatalf("session %q: ok old=%v new=%v", session, oldOK, newOK)
		}
		if !oldOK {
			continue
		}
		if oldTask.Name != newTask.Name ||
			oldTask.Path != newTask.Path ||
			oldTask.GoalName != newTask.GoalName ||
			oldTask.TopicName != newTask.TopicName {
			t.Fatalf("session %q: old=%+v new=%+v", session, oldTask, newTask)
		}
	}
}
