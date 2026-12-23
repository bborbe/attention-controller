// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// blockingTaskClient serves one goal and, once armed, holds ListTasks open until
// released, so a test can look at the index while a refresh is in flight.
type blockingTaskClient struct {
	recordingTaskClient
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (c *blockingTaskClient) ListTasks(
	_ context.Context,
	_ vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	if c.armed.Load() {
		c.entered <- struct{}{}
		<-c.release
	}
	return nil, nil
}

func (c *blockingTaskClient) ListGoals(_ context.Context) ([]vaultapi.GoalItem, error) {
	return []vaultapi.GoalItem{{Title: "A Goal", Path: "24 Goals/A Goal.md"}}, nil
}

// TestVaultAPIIndexServesPublishedIndexDuringRefresh pins that a reader is never
// queued behind another caller's vault read once an index has been published.
func TestVaultAPIIndexServesPublishedIndexDuringRefresh(t *testing.T) {
	var offset atomic.Int64
	start := time.Date(2026, 12, 23, 11, 0, 0, 0, time.UTC)
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(start.Add(time.Duration(offset.Load())))
	})
	client := &blockingTaskClient{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	index, ok := NewVaultAPITaskIndex(context.Background(), client, "vault", clock).(*taskIndex)
	if !ok {
		t.Fatal("expected a *taskIndex")
	}

	client.armed.Store(true)
	offset.Store(int64(vaultAPIIndexRefreshWindow.Duration() + time.Second))
	refreshed := make(chan struct{})
	go func() {
		defer close(refreshed)
		index.Lookup("first")
	}()
	<-client.entered

	titles := make(chan []string, 1)
	go func() { titles <- index.SubjectTitles() }()
	select {
	case got := <-titles:
		if len(got) != 1 || got[0] != "A Goal" {
			t.Errorf("titles = %v, want the published index", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("a reader waited for another caller's refresh")
	}
	close(client.release)
	<-refreshed
}
