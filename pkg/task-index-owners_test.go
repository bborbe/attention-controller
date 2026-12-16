// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// These specs pin the ownership contract a task page's two session fields carry.
//
// A page records its `claude_session_id` stamp AND a `metrics_sessions` entry for
// every work-on that ran against it. The stamp is the last session to own the
// page; a session that ran work-on while another owner was live is recorded only
// in metrics_sessions. Reading the stamp alone left that producer with no task,
// so its cards resolved to no owner.
var _ = Describe("task index session owners", func() {
	var ctx context.Context
	var client *mocks.VaultAPIClient
	var clock libtime.CurrentDateTime

	item := func(id, sessionID string) vaultapi.TaskItem {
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

	It("resolves the stamp when the item records no metrics", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{item("A", "session-stamp")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("session-stamp")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("A"))
	})

	It("resolves a session recorded only in metrics_sessions", func() {
		metricsOnly := item("A", "")
		metricsOnly.MetricsSessions = []string{"session-worker"}
		client.ListTasksReturns([]vaultapi.TaskItem{metricsOnly}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("session-worker")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("A"))
	})

	It("resolves every session a page anchors, stamp and metrics alike", func() {
		both := item("A", "session-stamp")
		both.MetricsSessions = []string{"session-stamp", "session-one", "session-two"}
		client.ListTasksReturns([]vaultapi.TaskItem{both}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		for _, sessionID := range []string{"session-stamp", "session-one", "session-two"} {
			task, ok := index.Lookup(sessionID)
			Expect(ok).To(BeTrue(), "session %s resolved no task", sessionID)
			Expect(task.Name).To(Equal("A"))
		}
	})

	It("resolves no task for an item that records no session", func() {
		client.ListTasksReturns([]vaultapi.TaskItem{item("A", "")}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		_, ok := index.Lookup("")
		Expect(ok).To(BeFalse(), "an empty session id must never resolve")
	})

	It("does not treat a metrics-only page as stamping the session", func() {
		// ⚠️ The case `sessionIDs[0]` got wrong. Both pages list `session-shared` only in
		// metrics; the later path (Z Stamped) ALSO stamps a different session, the earlier
		// one (A Metrics Only) stamps nothing. Passing the list head as the stamp made
		// A look like a stamping page and it beat Z on the stamp rank; the documented
		// tie-break is terminal, then stamp, then LAST PATH — so Z must win.
		metricsOnly := item("A Metrics Only", "")
		metricsOnly.MetricsSessions = []string{"session-shared"}
		stampsAnother := item("Z Stamped", "session-other")
		stampsAnother.MetricsSessions = []string{"session-shared"}
		client.ListTasksReturns([]vaultapi.TaskItem{metricsOnly, stampsAnother}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("session-shared")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("Z Stamped"),
			"a metrics-only page must not outrank the later path on the stamp rank")
	})

	It("prefers the task that stamps a session over one that only lists it", func() {
		stamped := item("B Stamped", "session-shared")
		lister := item("A Lister", "")
		lister.MetricsSessions = []string{"session-shared"}
		client.ListTasksReturns([]vaultapi.TaskItem{lister, stamped}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("session-shared")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("B Stamped"),
			"the explicit stamp outranks a metrics-only listing")
	})

	It("applies the stamp rank to a quoted claude_session_id", func() {
		quoted := item("B Stamped", `"session-shared"`)
		lister := item("A Lister", "")
		lister.MetricsSessions = []string{"session-shared"}
		client.ListTasksReturns([]vaultapi.TaskItem{lister, quoted}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("session-shared")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("B Stamped"),
			"a quoted stamp must normalise, or the stamp rank never applies")
	})

	It("keeps the in-flight task over a terminal task that stamps the session", func() {
		terminal := item("A Terminal", "session-shared")
		terminal.Status = "completed"
		inFlight := item("B In Flight", "")
		inFlight.MetricsSessions = []string{"session-shared"}
		client.ListTasksReturns([]vaultapi.TaskItem{terminal, inFlight}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("session-shared")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("B In Flight"),
			"a session is anchored to the task it is still working, not a finished one")
	})

	It("reverts a shared session to its remaining task when the stamped task is deleted", func() {
		stamped := item("B Stamped", "session-shared")
		lister := item("A Lister", "")
		lister.MetricsSessions = []string{"session-shared"}
		client.ListTasksReturns([]vaultapi.TaskItem{lister, stamped}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		task, ok := index.Lookup("session-shared")
		Expect(ok).To(BeTrue())
		Expect(task.Name).To(Equal("B Stamped"))

		// The stamped task is deleted; a complete read no longer lists it.
		client.ListTasksReturns([]vaultapi.TaskItem{lister}, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		index.Lookup("session-shared")

		task, ok = index.Lookup("session-shared")
		Expect(ok).To(BeTrue(), "the session lost its anchor when one of two tasks was deleted")
		Expect(task.Name).To(Equal("A Lister"))
	})

	It("drops every session when the task is deleted", func() {
		both := item("A", "session-stamp")
		both.MetricsSessions = []string{"session-worker"}
		client.ListTasksReturns([]vaultapi.TaskItem{both}, nil)
		index := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

		client.ListTasksReturns(nil, nil)
		clock.SetNow(clock.Now().Add(libtime.Duration(5 * time.Minute)))
		index.Lookup("session-stamp")

		for _, sessionID := range []string{"session-stamp", "session-worker"} {
			_, ok := index.Lookup(sessionID)
			Expect(ok).To(BeFalse(), "session %s stayed anchored to a deleted task", sessionID)
		}
	})
})
