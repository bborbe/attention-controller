// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// adhocStubClient is a vault-api client serving a fixed task list.
type adhocStubClient struct {
	items []vaultapi.TaskItem
	err   error
}

func (c *adhocStubClient) ListTasks(
	context.Context, vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	return c.items, c.err
}

func (c *adhocStubClient) GetTask(context.Context, string) (vaultapi.TaskDocument, error) {
	return vaultapi.TaskDocument{}, nil
}

func (c *adhocStubClient) ListGoals(context.Context) ([]vaultapi.GoalItem, error) {
	return nil, nil
}

func (c *adhocStubClient) ListTopics(context.Context) ([]vaultapi.TopicItem, error) {
	return nil, nil
}

func (c *adhocStubClient) GetPage(context.Context, string, string) (vaultapi.PageDocument, error) {
	return vaultapi.PageDocument{}, nil
}

var _ = Describe("the vault-api ad-hoc park pass", func() {
	var ctx context.Context
	var clock libtime.CurrentDateTime
	var sessionsDir string
	var stateDir string

	writeSession := func(sessionID, name, status string) {
		body := `{"sessionId":"` + sessionID + `","name":"` + name +
			`","status":"` + status + `"}`
		Expect(os.WriteFile(
			filepath.Join(sessionsDir, sessionID+".json"), []byte(body), 0o600,
		)).To(Succeed())
	}

	run := func(client vaultapi.Client) (SweepGateAdhocResult, error) {
		return NewVaultAPIAdhocPass(client, sessionsDir, clock).Run(ctx, stateDir)
	}

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(clock.Now())
		sessionsDir = GinkgoT().TempDir()
		stateDir = GinkgoT().TempDir()
	})

	It("reports a waiting session no task anchors", func() {
		writeSession("sess-adhoc", "adhoc worker", "waiting")

		result, err := run(&adhocStubClient{})

		Expect(err).To(BeNil())
		Expect(result.ExitCode).To(Equal(sweepGateTickChangeWakeCode))
		Expect(result.Output).To(ContainSubstring("gate raised (ad-hoc, no task anchor)"))
		Expect(result.Output).To(ContainSubstring("adhoc worker"))
		Expect(result.Output).To(ContainSubstring("sess-adh"))
	})

	It("stays quiet for a waiting session its task stamps", func() {
		writeSession("sess-anchored", "anchored worker", "waiting")
		client := &adhocStubClient{items: []vaultapi.TaskItem{{
			ID:              "A Task",
			ClaudeSessionID: "sess-anchored",
		}}}

		result, err := run(client)

		Expect(err).To(BeNil())
		Expect(result.ExitCode).To(Equal(sweepGateTickEmptyCode))
		Expect(result.Output).To(BeEmpty())
	})

	It("stays quiet for a session recorded only in metrics_sessions", func() {
		writeSession("sess-metrics", "metrics worker", "waiting")
		client := &adhocStubClient{items: []vaultapi.TaskItem{{
			ID:              "A Task",
			MetricsSessions: []string{"sess-metrics"},
		}}}

		result, err := run(client)

		Expect(err).To(BeNil())
		Expect(result.ExitCode).To(Equal(sweepGateTickEmptyCode),
			"a session that worked a task has an anchor")
	})

	It("stays quiet for a session that is not waiting", func() {
		writeSession("sess-busy", "busy worker", "busy")

		result, err := run(&adhocStubClient{})

		Expect(err).To(BeNil())
		Expect(result.ExitCode).To(Equal(sweepGateTickEmptyCode))
	})

	It("reports a park only once, then stays quiet while it persists", func() {
		writeSession("sess-adhoc", "adhoc worker", "waiting")

		first, err := run(&adhocStubClient{})
		Expect(err).To(BeNil())
		Expect(first.ExitCode).To(Equal(sweepGateTickChangeWakeCode))

		second, err := run(&adhocStubClient{})
		Expect(err).To(BeNil())
		Expect(second.ExitCode).To(Equal(sweepGateTickEmptyCode),
			"a park already reported must not page again")
		Expect(second.Output).To(BeEmpty())
	})

	It("forgets a park once it resolves, so a recurrence reports again", func() {
		writeSession("sess-adhoc", "adhoc worker", "waiting")
		_, err := run(&adhocStubClient{})
		Expect(err).To(BeNil())

		// The session exits: the registry prunes it.
		Expect(os.Remove(filepath.Join(sessionsDir, "sess-adhoc.json"))).To(Succeed())
		result, err := run(&adhocStubClient{})
		Expect(err).To(BeNil())
		Expect(result.ExitCode).To(Equal(sweepGateTickEmptyCode))

		// It comes back parked again.
		writeSession("sess-adhoc", "adhoc worker", "waiting")
		again, err := run(&adhocStubClient{})
		Expect(err).To(BeNil())
		Expect(again.ExitCode).To(Equal(sweepGateTickChangeWakeCode),
			"a resolved park that recurs must report again")
	})

	It("fails rather than reporting an empty registry it could not read", func() {
		Expect(os.RemoveAll(sessionsDir)).To(Succeed())

		_, err := run(&adhocStubClient{})

		Expect(err).NotTo(BeNil(), "an unreadable registry is not a quiet pass")
	})

	It("fails rather than calling every park ad-hoc when vault-api cannot answer", func() {
		writeSession("sess-adhoc", "adhoc worker", "waiting")
		client := &adhocStubClient{err: stderrors.New("vault-api unreachable")}

		_, err := run(client)

		Expect(err).NotTo(BeNil(),
			"an unreadable task list cannot prove a session unanchored")
	})
})
