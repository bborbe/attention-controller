// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// These specs pin the two refresh windows and what each one can and cannot see.
//
// ⚠️ The windows are not interchangeable. The 30 s delta read returns only the
// rows that changed, so it must be merged into the serving index and it can never
// notice a delete or a rename. The 5 min complete read is what makes those
// correct. A spec that only exercised the delta would pass while every deleted
// task stayed resolvable forever.
var _ = Describe("vault-api task index refresh", func() {
	var ctx context.Context
	var client *mocks.VaultAPIClient
	var clock libtime.CurrentDateTime

	taskItem := func(id, sessionID string) vaultapi.TaskItem {
		return vaultapi.TaskItem{
			ID:              id,
			Title:           id,
			Path:            "25 Tasks/" + id + ".md",
			Status:          "in_progress",
			ClaudeSessionID: sessionID,
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(clock.Now())
		client = &mocks.VaultAPIClient{}
		client.ListGoalsReturns(nil, nil)
		client.ListTopicsReturns(nil, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: "no marker"}, nil)
	})

	It("makes no vault-api call on a lookup inside the refresh window", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)
		Expect(client.ListTasksCallCount()).To(Equal(1), "the boot build reads once")

		_, ok := index.Lookup("sess-a")
		Expect(ok).To(BeTrue())
		Expect(client.ListTasksCallCount()).To(Equal(1),
			"a lookup inside the window must be a map hit, not a read")
	})

	It("performs one refresh when concurrent lookups observe a lapsed window", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)
		Expect(client.ListTasksCallCount()).To(Equal(1), "the boot build reads once")

		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))

		// ⚠️ The guard the render path depends on. Lookup is reached once per board
		// row, so a burst that all observes the lapsed window would otherwise start
		// one full read of the vault per caller.
		const workers = 8
		var wg sync.WaitGroup
		oks := make([]bool, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(slot int) {
				defer wg.Done()
				_, oks[slot] = index.Lookup("sess-a")
			}(i)
		}
		wg.Wait()

		Expect(client.ListTasksCallCount()).To(Equal(2),
			"concurrent lookups past the window must share one refresh")
		for i := 0; i < workers; i++ {
			Expect(oks[i]).To(BeTrue(), "a lookup served no index while a refresh ran")
		}
	})

	It("refreshes with a delta read past the refresh window", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		index.Lookup("sess-a")

		Expect(client.ListTasksCallCount()).To(Equal(2))
		_, filter := client.ListTasksArgsForCall(1)
		Expect(filter.UpdatedSince.IsZero()).To(BeFalse(),
			"a refresh before the resync window must ask only for changed rows")
	})

	It("keeps a task the delta read does not mention", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		// Only a different task changed, so the delta read returns only that one.
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("B", "sess-b")}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		index.Lookup("sess-b")

		// ⚠️ The unchanged task must survive: a delta refresh that replaced the
		// index would wipe every task the API did not mention.
		task, ok := index.Lookup("sess-a")
		Expect(ok).To(BeTrue(), "the delta read wiped a task it did not mention")
		Expect(task.Name).To(Equal("A"))
		_, ok = index.Lookup("sess-b")
		Expect(ok).To(BeTrue())
	})

	It("drops the previous session when a delta row changes its session id", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-old")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)
		_, ok := index.Lookup("sess-old")
		Expect(ok).To(BeTrue())

		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-new")}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		index.Lookup("sess-new")

		_, ok = index.Lookup("sess-old")
		Expect(ok).To(BeFalse(), "a task that changed its session kept the old anchor")
		task, ok := index.Lookup("sess-new")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("A"))
	})

	It("resyncs on schedule even when delta refreshes keep succeeding", func() {
		// ⚠️ The bug this pins: every refresh installs and moves builtAt, so
		// measuring the resync window from builtAt reset it every 30 s and the
		// complete read NEVER fired on a busy daemon — a rename or a delete stayed
		// invisible forever, because the delta read carries a changed-since cursor
		// and cannot see a row that moved or went away.
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)
		Expect(client.ListTasksCallCount()).To(Equal(1))

		// Nine delta refreshes, each 31 s apart — a busy daemon, still inside the
		// 5-minute window (9 × 31 s = 279 s).
		for i := 0; i < 9; i++ {
			clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
			index.Lookup("sess-a")
			_, filter := client.ListTasksArgsForCall(client.ListTasksCallCount() - 1)
			Expect(filter.UpdatedSince.IsZero()).To(BeFalse(),
				"refresh %d was a delta; the 5-minute clock must not have lapsed yet", i)
		}

		// The tenth lands at 310 s — past five minutes from the BOOT build — and
		// must be a complete read.
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		index.Lookup("sess-a")
		_, filter := client.ListTasksArgsForCall(client.ListTasksCallCount() - 1)
		Expect(filter.UpdatedSince.IsZero()).To(BeTrue(),
			"the resync window must be measured from the last COMPLETE read, not the last refresh")
	})

	It("resyncs with a complete read past the resync window", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		index.Lookup("sess-a")

		Expect(client.ListTasksCallCount()).To(Equal(2))
		_, filter := client.ListTasksArgsForCall(1)
		Expect(filter.UpdatedSince.IsZero()).To(BeTrue(),
			"a refresh past the resync window must read the complete list")
	})

	It("drops a task the complete read no longer lists", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{
			taskItem("A", "sess-a"),
			taskItem("B", "sess-b"),
		}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		// A is deleted from the vault: the complete list no longer carries it.
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("B", "sess-b")}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		index.Lookup("sess-b")

		_, ok := index.Lookup("sess-a")
		Expect(ok).To(BeFalse(), "a deleted task stayed resolvable after the resync")
		_, ok = index.Lookup("sess-b")
		Expect(ok).To(BeTrue())
	})

	It("drops the old path and serves the new one when a task is renamed", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("Old Title", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		// Renamed: same session, new title and path, old path gone.
		renamed := taskItem("New Title", "sess-a")
		client.ListTasksReturns([]vaultapi.TaskItem{renamed}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		index.Lookup("sess-a")

		task, ok := index.Lookup("sess-a")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("New Title"))
		Expect(task.Path).To(Equal("25 Tasks/New Title.md"))
	})

	It("keeps the previous index and marks itself stale when the read fails", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		stale, ok := index.(interface{ Stale() bool })
		Expect(ok).To(BeTrue(), "the task index must expose its stale bit")
		Expect(stale.Stale()).To(BeFalse())

		client.ListTasksReturns(nil, stderrors.New("vault-api unreachable"))
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		task, ok := index.Lookup("sess-a")

		Expect(ok).To(BeTrue(), "a failed refresh must keep the previous answer")
		Expect(task.Name).To(Equal("A"))
		Expect(stale.Stale()).To(BeTrue(), "a failed refresh must mark the index degraded")
	})

	It("clears the stale bit when a later refresh succeeds", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)
		stale, ok := index.(interface{ Stale() bool })
		Expect(ok).To(BeTrue(), "the task index must expose its stale bit")

		client.ListTasksReturns(nil, stderrors.New("vault-api unreachable"))
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		index.Lookup("sess-a")
		Expect(stale.Stale()).To(BeTrue())

		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("A", "sess-a")}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		index.Lookup("sess-a")
		Expect(stale.Stale()).To(BeFalse(), "a successful refresh must clear the stale bit")
	})

	It("re-resolves a carried task's goal when the goal list gains the file", func() {
		client.ListGoalsReturns(nil, nil)
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "A",
			Title:           "A",
			Path:            "25 Tasks/A.md",
			Status:          "in_progress",
			ClaudeSessionID: "sess-a",
			Goals:           []string{"[[Later Goal]]"},
		}}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-a")
		Expect(ok).To(BeTrue())
		Expect(task.GoalName).To(BeEmpty(), "the goal file did not exist at the boot build")

		// The goal file appears, and the delta read does not mention the task.
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "Later Goal", Path: "24 Goals/Later Goal.md"},
		}, nil)
		client.ListTasksReturns(nil, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		index.Lookup("sess-a")

		task, ok = index.Lookup("sess-a")
		Expect(ok).To(BeTrue())
		Expect(task.GoalName).To(Equal("Later Goal"),
			"a carried task must be re-resolved against the refreshed goal list")
	})

	// ⚠️ A failed goal read must FAIL the build, not install an index with an empty
	// goal rung. `readGoalTitlesFromItems(nil)` clears `goals`, `resolveGoal` then
	// returns "" for every task, `Subject` answers ok=false and every card from a
	// goal-declaring producer routes to its spawner's topic instead of its goal.
	It("keeps the previous goal-bearing index when the goal list fails on refresh", func() {
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "A Goal", Path: "24 Goals/A Goal.md"},
		}, nil)
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "A",
			Title:           "A",
			Path:            "25 Tasks/A.md",
			Status:          "in_progress",
			ClaudeSessionID: "sess-a",
			Goals:           []string{"[[A Goal]]"},
		}}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		client.ListGoalsReturns(nil, stderrors.New("vault-api unreachable"))
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		index.Lookup("sess-a")

		task, ok := index.Lookup("sess-a")
		Expect(ok).To(BeTrue(), "a failed goal read must keep the previous index serving")
		Expect(task.GoalName).To(Equal("A Goal"),
			"the previous goal-bearing entry must survive a failed goal read")
	})

	It("retries a complete build after a failed boot build", func() {
		client.ListGoalsReturns(nil, stderrors.New("vault-api unreachable"))
		client.ListTasksReturns([]vaultapi.TaskItem{{
			ID:              "A",
			Title:           "A",
			Path:            "25 Tasks/A.md",
			Status:          "in_progress",
			ClaudeSessionID: "sess-a",
			Goals:           []string{"[[A Goal]]"},
		}}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		_, ok := index.Lookup("sess-a")
		Expect(ok).To(BeFalse(),
			"a failed boot build must not install a task list without its goal rung")

		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "A Goal", Path: "24 Goals/A Goal.md"},
		}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		task, ok := index.Lookup("sess-a")
		Expect(ok).To(BeTrue())
		Expect(task.GoalName).To(Equal("A Goal"))

		_, filter := client.ListTasksArgsForCall(client.ListTasksCallCount() - 1)
		Expect(filter.UpdatedSince.IsZero()).To(BeTrue(),
			"the first lookup after a failed boot build must be a complete read, not a delta over an empty base")
	})
})
