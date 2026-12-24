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

// These specs pin the production-touching verdict cache.
//
// ⚠️ The marker lives in the page BODY, which only `GetTask` serves. Without a
// cache every complete rebuild (every 5 minutes, triggered from the board
// render path via SubjectTitles) fetched and regexp-scanned every anchored task
// page — measured 2026-12-24 on the live vault: 8,823 anchored tasks, 1.10 s of
// the 1.28 s complete build. The cache keys on the page's `updated_at`, so an
// unchanged page is never re-read and a changed page always is.
var _ = Describe("vault-api task index production-touching cache", func() {
	var ctx context.Context
	var client *mocks.VaultAPIClient
	var clock libtime.CurrentDateTime

	const markerBody = "---\nstatus: in_progress\n---\n\n- [ ] ⚠️ production-touching — `make install`\n"
	const plainBody = "---\nstatus: in_progress\n---\n\n- [ ] a plain step\n"

	taskItem := func(updatedAt string) vaultapi.TaskItem {
		return vaultapi.TaskItem{
			ID:              "t-1",
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			Status:          "in_progress",
			ClaudeSessionID: "sess-1",
			UpdatedAt:       updatedAt,
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(clock.Now())
		client = &mocks.VaultAPIClient{}
		client.ListGoalsReturns(nil, nil)
		client.ListTopicsReturns(nil, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: plainBody}, nil)
	})

	It("reuses the verdict across a complete rebuild when the page is unchanged", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue())
		Expect(client.GetTaskCallCount()).To(Equal(1), "the boot build reads the page once")

		// Past the 5-minute resync window: the complete rebuild re-reads the
		// list, but the unchanged page must answer from the cache.
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		task, ok = index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(client.ListTasksCallCount()).To(Equal(2), "the complete rebuild must have run")
		Expect(task.ProductionTouching).To(BeTrue(), "the cached verdict must be served")
		Expect(client.GetTaskCallCount()).To(Equal(1),
			"an unchanged page must not be re-read")
	})

	It("re-reads the page when its updated_at stamp changed", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: plainBody}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeFalse())
		Expect(client.GetTaskCallCount()).To(Equal(1))

		// The page changed and now carries the marker.
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("2026-12-24T10:05:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		task, ok = index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue(),
			"a changed page must be re-read and its new verdict served")
		Expect(client.GetTaskCallCount()).To(Equal(2))
	})

	It("reuses the verdict across unchanged renders with zero GetTask re-reads", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		first, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(client.GetTaskCallCount()).To(Equal(1))

		// The render path: SubjectTitles and Lookup on every render, across
		// delta refreshes and a complete rebuild (10 × 31 s = 310 s).
		for i := 0; i < 10; i++ {
			clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
			Expect(index.SubjectTitles()).To(BeEmpty())
			again, ok := index.Lookup("sess-1")
			Expect(ok).To(BeTrue())
			Expect(again).To(Equal(first), "an unchanged render must produce the same task")
		}
		Expect(client.ListTasksCallCount()).To(BeNumerically(">=", 11),
			"the refreshes must have run")
		Expect(client.GetTaskCallCount()).To(Equal(1),
			"unchanged renders must not re-read the page body")
	})

	It("does not cache a failed read, so the next build retries it", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{}, stderrors.New("vault-api unreachable"))
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeFalse(), "an unreadable body fails open")
		Expect(client.GetTaskCallCount()).To(Equal(1))

		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		task, ok = index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue(),
			"a failed read must be retried, not remembered")
		Expect(client.GetTaskCallCount()).To(Equal(2))
	})

	It("drops the cached verdict for a task a complete read no longer lists", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		_, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(client.GetTaskCallCount()).To(Equal(1))

		// The task is deleted: the complete read no longer lists it.
		client.ListTasksReturns(nil, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		_, ok = index.Lookup("sess-1")
		Expect(ok).To(BeFalse())

		// A page recreated under the same id and stamp must be re-read, not
		// served from the entry the prune should have dropped.
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: plainBody}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeFalse())
		Expect(client.GetTaskCallCount()).To(Equal(2))
	})
})
