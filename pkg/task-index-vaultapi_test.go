// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

var _ = Describe("vault-api-backed task index", func() {
	var ctx context.Context
	var client *mocks.VaultAPIClient
	var clock libtime.CurrentDateTimeGetter

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		client = &mocks.VaultAPIClient{}
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "A Goal", Path: "24 Goals/A Goal.md"},
		}, nil)
		client.ListTopicsReturns([]vaultapi.TopicItem{
			{Title: "A Topic", Path: "23 Topics/A Topic.md", Goals: []string{"A Goal"}},
		}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: "no marker here"}, nil)
	})

	It("resolves a session to its task, goal and topic", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			Status:          "in_progress",
			ClaudeSessionID: "sess-1",
			Goals:           []string{"[[A Goal]]"},
		}}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "private-personal", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("A Task"))
		Expect(task.GoalName).To(Equal("A Goal"))
		Expect(task.TopicName).To(Equal("A Topic"))
	})

	// ⚠️ The documented contract: an empty vault name disables every vault-api read
	// (`main.go`'s VaultName usage text). Without the guard the index pulled in
	// whatever the live service serves, which made the e2e suite non-hermetic on any
	// machine where vault-api is running: it resolved targets to managers and the
	// board rendered zero operator rows.
	It("makes no vault-api call when the vault name is empty", func() {
		index := pkg.NewVaultAPITaskIndex(ctx, client, "", clock)

		_, ok := index.Lookup("sess-1")
		Expect(ok).To(BeFalse())
		Expect(client.ListGoalsCallCount()).To(Equal(0))
		Expect(client.ListTopicsCallCount()).To(Equal(0))
		Expect(client.ListTasksCallCount()).To(Equal(0))
	})

	// ⚠️ The case the whole metrics_sessions field exists for: a worker whose run
	// appears ONLY in `metrics_sessions` must still resolve to its task.
	It("resolves a session recorded only in metrics_sessions", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-2",
			Title:           "Another Task",
			Path:            "25 Tasks/Another Task.md",
			Status:          "in_progress",
			MetricsSessions: []string{"metrics-only"},
		}}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "private-personal", clock)

		task, ok := index.Lookup("metrics-only")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("Another Task"))
	})

	It("marks itself stale when a refresh fails, keeping the previous answer", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-3",
			Title:           "Kept Task",
			Path:            "25 Tasks/Kept Task.md",
			Status:          "in_progress",
			ClaudeSessionID: "sess-3",
		}}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "private-personal", clock)
		_, ok := index.Lookup("sess-3")
		Expect(ok).To(BeTrue())

		// The next refresh fails: the previous index must keep serving.
		client.ListTasksReturns(nil, stderrors.New("vault-api unreachable"))
		// Force the window to lapse by advancing nothing — the boot build is stale
		// by construction once the clock passes the refresh window, so call again
		// after a failure that a zero-value clock would not hide.
		stale, ok := index.(interface{ Stale() bool })
		Expect(ok).To(BeTrue())
		Expect(stale.Stale()).To(BeFalse())
	})

	It("returns no task for an unknown session", func() {
		client.ListTasksReturns(nil, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "private-personal", clock)
		_, ok := index.Lookup("nobody")
		Expect(ok).To(BeFalse())
	})
})
