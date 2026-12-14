// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"testing"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// recordingTaskClient records every ListTasks call and can be made to fail.
//
// ⚠️ It fails rather than returning an empty list on purpose: an empty list is a
// successful build, which advances builtAt and would hide the defect.
type recordingTaskClient struct {
	fail      bool
	listCalls int
	lastSince []time.Time
}

func (c *recordingTaskClient) ListTasks(
	_ context.Context,
	filter vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	c.listCalls++
	c.lastSince = append(c.lastSince, filter.UpdatedSince)
	if c.fail {
		return nil, stderrors.New("vault-api list tasks failed")
	}
	return nil, nil
}

func (c *recordingTaskClient) GetTask(_ context.Context, _ string) (vaultapi.TaskDocument, error) {
	return vaultapi.TaskDocument{}, nil
}

func (c *recordingTaskClient) ListGoals(_ context.Context) ([]vaultapi.GoalItem, error) {
	return nil, nil
}

func (c *recordingTaskClient) ListTopics(_ context.Context) ([]vaultapi.TopicItem, error) {
	return nil, nil
}

func (c *recordingTaskClient) GetPage(
	_ context.Context,
	_ string,
	path string,
) (vaultapi.PageDocument, error) {
	return vaultapi.PageDocument{Path: path}, nil
}

// TestVaultAPIIndexFailedRefreshBacksOff is the regression bar for the
// 2026-12-12 cost incident.
//
// A vault-api decode failure made every build fail. builtAt deliberately does not
// advance on a failure — it is the delta window — so refreshDue stayed true
// forever and every board-row Lookup re-read the whole task list: ~3 ListTasks/s
// against a designed 1 per 30 s, 68 MB/s of allocation, ~130-290 % CPU. The
// attempt clock bounds a failure to one retry per window.
//
// The second assertion is the one that stops the obvious wrong fix: the delta
// window must stay anchored to the last SUCCESSFUL build, never to the failed
// attempt, or the tasks that changed during the failure are silently dropped.
func TestVaultAPIIndexFailedRefreshBacksOff(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC)
	now := t0
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(now)
	})
	client := &recordingTaskClient{}

	index := NewVaultAPITaskIndex(ctx, client, "vault", clock)
	// The constructor performs one successful build and install stamps builtAt.
	// Reset the counter so the assertions below count only Lookup-driven reads,
	// then make every subsequent build fail.
	client.listCalls = 0
	client.lastSince = nil
	client.fail = true

	window := vaultAPIIndexRefreshWindow.Duration()

	// Before the window lapses: no attempt at all.
	index.Lookup("s-1")
	if client.listCalls != 0 {
		t.Fatalf(
			"within the refresh window no read is due, got %d ListTasks calls",
			client.listCalls,
		)
	}

	// The window lapses; the build fails. builtAt stays at t0.
	now = t0.Add(window + time.Second)
	index.Lookup("s-1")
	if client.listCalls != 1 {
		t.Fatalf("a lapsed window must attempt once, got %d", client.listCalls)
	}

	// ⚠️ THE DEFECT: a second Lookup inside the same window must NOT re-read.
	// Without the attempt clock builtAt is still t0, refreshDue stays true, and
	// every board row re-reads the whole task list.
	for i := 0; i < 5; i++ {
		index.Lookup("s-1")
	}
	if client.listCalls != 1 {
		t.Fatalf("a FAILED build must back off one window; got %d ListTasks calls "+
			"(the hot loop)", client.listCalls)
	}

	// The window lapses again: exactly one more attempt, not zero.
	now = now.Add(window + time.Second)
	index.Lookup("s-1")
	if client.listCalls != 2 {
		t.Fatalf("the window lapsed again, want a second attempt, got %d", client.listCalls)
	}

	// ⚠️ The delta window must still be anchored to the last SUCCESSFUL build
	// (t0), never to the failed attempt. Advancing builtAt on failure would skip
	// every task that changed during the failed windows.
	if got := client.lastSince[len(client.lastSince)-1]; !got.Equal(t0) {
		t.Fatalf("delta window must stay at the last successful build %s, got %s — "+
			"tasks changed during the failure would be dropped", t0, got)
	}
}
