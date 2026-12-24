// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// These specs pin the DATADIR persistence of the production-touching verdict
// cache. A restart must warm from disk with zero GetTask reads, and a changed,
// deleted or corrupt entry must never serve a stale verdict.
var _ = Describe("vault-api task index production-touching cache persistence", func() {
	var ctx context.Context
	var client *mocks.VaultAPIClient
	var clock libtime.CurrentDateTime
	var dataDir string

	const markerBody = "---\nstatus: in_progress\n---\n\n- [ ] ⚠️ production-touching — `make install`\n"
	const plainBody = "---\nstatus: in_progress\n---\n\n- [ ] a plain step\n"

	taskItem := func(id, updatedAt string) vaultapi.TaskItem {
		return vaultapi.TaskItem{
			ID:              id,
			Title:           "A Task",
			Path:            "25 Tasks/A Task.md",
			Status:          "in_progress",
			ClaudeSessionID: "sess-1",
			UpdatedAt:       updatedAt,
		}
	}

	newClient := func() *mocks.VaultAPIClient {
		c := &mocks.VaultAPIClient{}
		c.ListGoalsReturns(nil, nil)
		c.ListTopicsReturns(nil, nil)
		return c
	}

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(clock.Now())
		dataDir = GinkgoT().TempDir()
		client = newClient()
	})

	It("serves persisted verdicts on a warm restart with zero GetTask reads", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{
			taskItem("t-1", "2026-12-24T10:00:00Z"),
			taskItem("t-2", "2026-12-24T10:00:00Z"),
		}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		first := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock, pkg.WithMarkerCacheDir(dataDir))

		task, ok := first.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue())
		Expect(client.GetTaskCallCount()).To(Equal(2), "the cold build reads both pages once")
		Expect(filepath.Join(dataDir, "production-touching-cache.json")).To(BeAnExistingFile())

		// A fresh process (new client, new index) over the same DATADIR must
		// answer from the persisted verdicts instead of re-reading the pages.
		restartedClient := newClient()
		restartedClient.ListTasksReturns([]vaultapi.TaskItem{
			taskItem("t-1", "2026-12-24T10:00:00Z"),
			taskItem("t-2", "2026-12-24T10:00:00Z"),
		}, nil)
		restartedClient.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		second := pkg.NewVaultAPITaskIndex(
			ctx, restartedClient, "v", clock, pkg.WithMarkerCacheDir(dataDir),
		)

		task, ok = second.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue(), "the persisted verdict must be served")
		Expect(restartedClient.GetTaskCallCount()).To(Equal(0),
			"a warm restart must not re-read the page body")
	})

	It("re-reads a task whose updated_at changed after restart", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("t-1", "2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: plainBody}, nil)
		first := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock, pkg.WithMarkerCacheDir(dataDir))
		task, ok := first.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeFalse())
		Expect(client.GetTaskCallCount()).To(Equal(1))

		// The page changed and now carries the marker; its stamp moved.
		restartedClient := newClient()
		restartedClient.ListTasksReturns(
			[]vaultapi.TaskItem{taskItem("t-1", "2026-12-24T10:05:00Z")}, nil,
		)
		restartedClient.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		second := pkg.NewVaultAPITaskIndex(
			ctx, restartedClient, "v", clock, pkg.WithMarkerCacheDir(dataDir),
		)

		task, ok = second.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue(),
			"a changed page must be re-read and its new verdict served")
		Expect(restartedClient.GetTaskCallCount()).To(Equal(1))
	})

	It("prunes a deleted task from the persisted cache on a complete build", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("t-1", "2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		first := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock, pkg.WithMarkerCacheDir(dataDir))
		_, ok := first.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(client.GetTaskCallCount()).To(Equal(1))

		// The task is deleted: the complete build lists nothing and must persist
		// the pruned cache.
		deletedClient := newClient()
		deletedClient.ListTasksReturns(nil, nil)
		second := pkg.NewVaultAPITaskIndex(
			ctx, deletedClient, "v", clock, pkg.WithMarkerCacheDir(dataDir),
		)
		_, ok = second.Lookup("sess-1")
		Expect(ok).To(BeFalse())

		// A page recreated under the same id and stamp must be re-read, not
		// served from the entry the prune should have dropped.
		recreatedClient := newClient()
		recreatedClient.ListTasksReturns(
			[]vaultapi.TaskItem{taskItem("t-1", "2026-12-24T10:00:00Z")}, nil,
		)
		recreatedClient.GetTaskReturns(vaultapi.TaskDocument{Body: plainBody}, nil)
		third := pkg.NewVaultAPITaskIndex(
			ctx, recreatedClient, "v", clock, pkg.WithMarkerCacheDir(dataDir),
		)
		task, ok := third.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeFalse())
		Expect(recreatedClient.GetTaskCallCount()).To(Equal(1),
			"the pruned entry must not survive a restart")
	})

	It("ignores a corrupt persisted file and rebuilds from the vault", func() {
		Expect(os.WriteFile(
			filepath.Join(dataDir, "production-touching-cache.json"),
			[]byte("{not json"),
			0o600,
		)).To(Succeed())

		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("t-1", "2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock, pkg.WithMarkerCacheDir(dataDir))

		task, ok := index.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue())
		Expect(client.GetTaskCallCount()).To(Equal(1), "a corrupt cache must be re-read")
	})

	It("persists a verdict recorded during a delta refresh", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{taskItem("t-1", "2026-12-24T10:00:00Z")}, nil)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: plainBody}, nil)
		first := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock, pkg.WithMarkerCacheDir(dataDir))
		_, ok := first.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(client.GetTaskCallCount()).To(Equal(1))

		// A delta refresh sees only the changed row; its new verdict must be
		// persisted so a restart does not re-read it.
		client.ListTasksReturns(
			[]vaultapi.TaskItem{taskItem("t-1", "2026-12-24T10:05:00Z")}, nil,
		)
		client.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(31 * time.Second)))
		task, ok := first.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue())
		Expect(client.GetTaskCallCount()).To(Equal(2))

		restartedClient := newClient()
		restartedClient.ListTasksReturns(
			[]vaultapi.TaskItem{taskItem("t-1", "2026-12-24T10:05:00Z")}, nil,
		)
		restartedClient.GetTaskReturns(vaultapi.TaskDocument{Body: markerBody}, nil)
		second := pkg.NewVaultAPITaskIndex(
			ctx, restartedClient, "v", clock, pkg.WithMarkerCacheDir(dataDir),
		)
		task, ok = second.Lookup("sess-1")
		Expect(ok).To(BeTrue())
		Expect(task.ProductionTouching).To(BeTrue())
		Expect(restartedClient.GetTaskCallCount()).To(Equal(0),
			"a verdict stored by a delta refresh must persist across a restart")
	})
})
