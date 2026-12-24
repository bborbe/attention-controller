// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the delta refresh's carry-forward path: an unchanged goal
// and topic rung reuses the serving index's maps with zero per-candidate
// re-resolution, and a changed rung still re-resolves every carried task.

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

type carryForwardTestClient struct {
	goals  []vaultapi.GoalItem
	topics []vaultapi.TopicItem
	tasks  []vaultapi.TaskItem
}

func (c *carryForwardTestClient) ListTasks(
	_ context.Context,
	_ vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	return c.tasks, nil
}

func (c *carryForwardTestClient) GetTask(
	_ context.Context,
	_ string,
) (vaultapi.TaskDocument, error) {
	return vaultapi.TaskDocument{}, nil
}

func (c *carryForwardTestClient) ListGoals(
	_ context.Context,
) ([]vaultapi.GoalItem, error) {
	return c.goals, nil
}

func (c *carryForwardTestClient) ListTopics(
	_ context.Context,
) ([]vaultapi.TopicItem, error) {
	return c.topics, nil
}

func (c *carryForwardTestClient) GetPage(
	_ context.Context,
	_ string,
	path string,
) (vaultapi.PageDocument, error) {
	return vaultapi.PageDocument{Path: path}, nil
}

var _ = Describe("task index carry-forward", func() {
	var (
		ctx      context.Context
		client   *carryForwardTestClient
		clock    libtime.CurrentDateTime
		index    TaskIndex
		resolved int
	)

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		client = &carryForwardTestClient{
			goals: []vaultapi.GoalItem{
				{Title: "Goal One", Path: "24 Goals/Goal One.md"},
				{Title: "Goal Two", Path: "24 Goals/Goal Two.md"},
			},
			tasks: []vaultapi.TaskItem{
				{
					ID:              "t-a",
					Title:           "Task A",
					Path:            "25 Tasks/Task A.md",
					Status:          "in_progress",
					ClaudeSessionID: "sess-a",
					Goals:           []string{"[[Goal One]]"},
				},
				{
					ID:              "t-b",
					Title:           "Task B",
					Path:            "25 Tasks/Task B.md",
					Status:          "in_progress",
					ClaudeSessionID: "sess-b",
					Goals:           []string{"[[Goal Two]]"},
				},
				{
					ID:              "t-c",
					Title:           "Task C",
					Path:            "25 Tasks/Task C.md",
					Status:          "in_progress",
					ClaudeSessionID: "sess-c",
					Goals:           []string{"[[Later Goal]]"},
				},
			},
		}
		resolved = 0
		DeferCleanup(func() { taskIndexCarryForwardReresolveHook = nil })
		taskIndexCarryForwardReresolveHook = func() { resolved++ }
		index = NewVaultAPITaskIndex(ctx, client, "vault", clock)
	})

	It("reuses the serving maps on an unchanged-rung delta with zero re-resolution", func() {
		before, ok := index.Lookup("sess-a")
		Expect(ok).To(BeTrue())
		Expect(before.GoalName).To(Equal("Goal One"))

		// A delta refresh inside the resync window with the same goal and topic
		// rungs and one changed task.
		client.tasks = []vaultapi.TaskItem{
			{
				ID:              "t-b",
				Title:           "Task B",
				Path:            "25 Tasks/Task B.md",
				Status:          "completed",
				ClaudeSessionID: "sess-b",
				Goals:           []string{"[[Goal Two]]"},
			},
		}
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		carried, ok := index.Lookup("sess-a")
		Expect(ok).To(BeTrue(), "the unchanged task must be carried forward")
		Expect(carried).To(Equal(before), "the carried task must be identical")
		Expect(resolved).To(Equal(0),
			"an unchanged rung must not re-resolve any carried candidate")

		changed, ok := index.Lookup("sess-b")
		Expect(ok).To(BeTrue())
		Expect(changed.GoalName).To(Equal("Goal Two"),
			"the delta row must still resolve its goal")
	})

	It("re-resolves every carried task when the goal rung changed", func() {
		before, ok := index.Lookup("sess-c")
		Expect(ok).To(BeTrue())
		Expect(before.GoalName).To(BeEmpty(), "the goal file did not exist at the boot build")

		// The goal list gains the goal the carried task declares.
		client.goals = append(client.goals, vaultapi.GoalItem{
			Title: "Later Goal", Path: "24 Goals/Later Goal.md",
		})
		client.tasks = []vaultapi.TaskItem{}
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		task, ok := index.Lookup("sess-c")
		Expect(ok).To(BeTrue())
		Expect(task.GoalName).To(Equal("Later Goal"),
			"a changed rung must re-resolve every carried candidate")
		Expect(resolved).To(BeNumerically(">=", 3),
			"the re-resolution path must run for every carried candidate")
	})
})
