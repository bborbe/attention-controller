// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// These specs pin the two facts the list projection cannot carry on its own: the
// goal/topic rungs, and the production-touching marker that lives in the page
// body. Both are resolved from the vault-api reads and nowhere else.
var _ = Describe("vault-api task index subjects and markers", func() {
	var ctx context.Context
	var client *mocks.VaultAPIClient
	var clock libtime.CurrentDateTime

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(clock.Now())
		client = &mocks.VaultAPIClient{}
		client.ListGoalsReturns(nil, nil)
		client.ListTopicsReturns(nil, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: "no marker"}, nil)
	})

	It("returns every goal and topic title the vault holds", func() {
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "A Goal", Path: "24 Goals/A Goal.md"},
		}, nil)
		client.ListTopicsReturns([]vaultapi.TopicItem{
			{Title: "A Topic", Path: "23 Topics/A Topic.md", Goals: []string{"A Goal"}},
		}, nil)
		client.ListTasksReturns(nil, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		Expect(index.SubjectTitles()).To(ConsistOf("A Goal", "A Topic"))
	})

	It("returns no subject title when the vault holds neither", func() {
		client.ListTasksReturns(nil, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)
		Expect(index.SubjectTitles()).To(BeEmpty())
	})

	It("reflects a goal the vault gained since the boot build", func() {
		client.ListTasksReturns(nil, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)
		Expect(index.SubjectTitles()).To(BeEmpty())

		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "New Goal", Path: "24 Goals/New Goal.md"},
		}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))

		Expect(index.SubjectTitles()).To(ConsistOf("New Goal"))
	})

	It("marks a task production-touching from its page body", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			ClaudeSessionID: "sess-1",
		}}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{
			Body: "---\nstatus: in_progress\n---\n\n- [ ] ⚠️ production-touching — `make install`\n",
		}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue())
	})

	It("leaves a task not production-touching when the body carries no marker", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			ClaudeSessionID: "sess-1",
		}}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{
			Body: "---\nstatus: in_progress\n---\n\n- [ ] a plain step\n",
		}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeFalse())
	})

	It("leaves a task not production-touching when its body cannot be read", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			ClaudeSessionID: "sess-1",
		}}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{}, stderrors.New("vault-api unreachable"))

		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue(), "an unreadable body must not drop the task")
		Expect(task.ProductionTouching).To(BeFalse())
	})

	It("resolves the first existing goal when only a later entry exists", func() {
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "Second Goal", Path: "24 Goals/Second Goal.md"},
		}, nil)
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			ClaudeSessionID: "sess-1",
			Goals:           []string{"[[Missing Goal]]", "[[Second Goal]]"},
		}}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.GoalName).To(Equal("Second Goal"))
		Expect(task.GoalPath).To(Equal("24 Goals/Second Goal.md"))
	})

	It("keeps every existing declared goal in Goals", func() {
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "First Goal", Path: "24 Goals/First Goal.md"},
			{Title: "Second Goal", Path: "24 Goals/Second Goal.md"},
		}, nil)
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			ClaudeSessionID: "sess-1",
			Goals:           []string{"[[First Goal]]", "[[Missing Goal]]", "[[Second Goal]]"},
		}}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.Goals).To(Equal([]string{"First Goal", "Second Goal"}))
	})

	It("resolves the topic that lists the task's goal", func() {
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "A Goal", Path: "24 Goals/A Goal.md"},
		}, nil)
		client.ListTopicsReturns([]vaultapi.TopicItem{
			{Title: "A Topic", Path: "23 Topics/A Topic.md", Goals: []string{"A Goal"}},
		}, nil)
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			ClaudeSessionID: "sess-1",
			Goals:           []string{"[[A Goal]]"},
		}}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.TopicName).To(Equal("A Topic"))
		Expect(task.TopicPath).To(Equal("23 Topics/A Topic.md"))
	})

	It("resolves no topic when no topic lists the task's goal", func() {
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "A Goal", Path: "24 Goals/A Goal.md"},
		}, nil)
		client.ListTopicsReturns([]vaultapi.TopicItem{
			{
				Title: "Another Topic",
				Path:  "23 Topics/Another Topic.md",
				Goals: []string{"Another Goal"},
			},
		}, nil)
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			ClaudeSessionID: "sess-1",
			Goals:           []string{"[[A Goal]]"},
		}}, nil)

		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.GoalName).To(Equal("A Goal"))
		Expect(task.TopicName).To(BeEmpty())
	})
})
