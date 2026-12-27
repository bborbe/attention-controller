// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

var _ = Describe("Client", func() {
	var ctx context.Context
	var server *httptest.Server
	var requests []*http.Request
	var handler http.HandlerFunc

	BeforeEach(func() {
		ctx = context.Background()
		requests = nil
		handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[],"total":0}`))
		}
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r)
			handler(w, r)
		}))
	})

	AfterEach(func() {
		server.Close()
	})

	It("sends the filter as query parameters", func() {
		client := vaultapi.NewClient(server.URL, "")
		_, err := client.ListTasks(ctx, vaultapi.TaskFilter{
			Vault:  "private-personal",
			Status: "completed",
			Phase:  "done",
		})
		Expect(err).To(BeNil())

		Expect(requests).To(HaveLen(1))
		Expect(requests[0].URL.Path).To(Equal("/api/v1/tasks"))
		query := requests[0].URL.Query()
		Expect(query.Get("vault")).To(Equal("private-personal"))
		Expect(query.Get("status")).To(Equal("completed"))
		Expect(query.Get("phase")).To(Equal("done"))
		// An unset filter must not become a parameter: vault-api refuses a
		// parameter it does not know, so an empty value is still a value.
		Expect(query.Has("updated_since")).To(BeFalse())
		Expect(query.Has("fresh")).To(BeFalse())
		Expect(query.Has("fields")).To(BeFalse())
	})

	It("sends the fields projection as a comma-joined parameter", func() {
		client := vaultapi.NewClient(server.URL, "")
		_, err := client.ListTasks(ctx, vaultapi.TaskFilter{
			Vault:  "private-personal",
			Fields: []string{"path", "status"},
		})
		Expect(err).To(BeNil())

		Expect(requests).To(HaveLen(1))
		query := requests[0].URL.Query()
		Expect(query.Get("fields")).To(Equal("path,status"))
		Expect(query.Get("vault")).To(Equal("private-personal"))
	})

	It("sends no filter parameters when the filter is empty", func() {
		client := vaultapi.NewClient(server.URL, "")
		_, err := client.ListTasks(ctx, vaultapi.TaskFilter{})
		Expect(err).To(BeNil())
		Expect(requests[0].URL.RawQuery).To(BeEmpty())
	})

	It("sends the gateway secret only when configured", func() {
		client := vaultapi.NewClient(server.URL, "s3cret")
		_, err := client.ListTasks(ctx, vaultapi.TaskFilter{})
		Expect(err).To(BeNil())
		Expect(requests[0].Header.Get("X-Gateway-Secret")).To(Equal("s3cret"))

		plain := vaultapi.NewClient(server.URL, "")
		_, err = plain.ListTasks(ctx, vaultapi.TaskFilter{})
		Expect(err).To(BeNil())
		Expect(requests[1].Header.Get("X-Gateway-Secret")).To(BeEmpty())
	})

	It("decodes every session id a task anchors", func() {
		handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":"t-1","title":"A Task",` +
				`"claude_session_id":"claude-1",` +
				`"metrics_sessions":["metrics-1","metrics-2"]}],"total":1}`))
		}
		client := vaultapi.NewClient(server.URL, "")
		items, err := client.ListTasks(ctx, vaultapi.TaskFilter{})
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(1))
		// ⚠️ The index anchors a task under EVERY session it records. A list that
		// carried only claude_session_id would silently drop the metrics anchors.
		Expect(items[0].ClaudeSessionID).To(Equal("claude-1"))
		Expect(items[0].MetricsSessions).To(Equal([]string{"metrics-1", "metrics-2"}))
	})

	It("decodes the task document's frontmatter and body", func() {
		handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(
				`{"id":"t-1","title":"A Task","frontmatter":{"status":"in_progress"},` +
					`"body":"## Progress\n- did a thing\n"}`,
			))
		}
		client := vaultapi.NewClient(server.URL, "")
		document, err := client.GetTask(ctx, "t-1")
		Expect(err).To(BeNil())
		Expect(requests[0].URL.Path).To(Equal("/api/v1/tasks/t-1"))
		Expect(document.ID).To(Equal("t-1"))
		Expect(document.Title).To(Equal("A Task"))
		Expect(document.Frontmatter).To(HaveKeyWithValue("status", "in_progress"))
		Expect(document.Body).To(ContainSubstring("did a thing"))
	})

	It("returns an error rather than an empty list when vault-api rejects the read", func() {
		handler = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"unknown_filter","filter":"bogus"}`))
		}
		client := vaultapi.NewClient(server.URL, "")
		items, err := client.ListTasks(ctx, vaultapi.TaskFilter{})
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("400"))
		// The distinction the callers rely on: an empty list means "the vault holds
		// nothing", a nil list with an error means "vault-api could not answer".
		Expect(items).To(BeNil())
	})

	It("returns an error for an empty task id without calling the service", func() {
		client := vaultapi.NewClient(server.URL, "")
		_, err := client.GetTask(ctx, "")
		Expect(err).NotTo(BeNil())
		Expect(requests).To(BeEmpty())
	})

	It("reads a topic's ## Goals members from the content route", func() {
		handler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"frontmatter":{},"body":"","members":["Goal A","Goal B"]}`))
		}
		client := vaultapi.NewClient(server.URL, "")
		reader, ok := client.(vaultapi.TopicMembersReader)
		Expect(ok).To(BeTrue())

		members, err := reader.TopicMembers(ctx, "private-personal", "echo-sky-run")
		Expect(err).To(BeNil())
		Expect(members).To(Equal([]string{"Goal A", "Goal B"}))

		Expect(requests).To(HaveLen(1))
		Expect(requests[0].URL.Path).To(Equal("/api/v1/topics/echo-sky-run/content"))
		Expect(requests[0].URL.Query().Get("vault")).To(Equal("private-personal"))
	})

	It("returns an error for an empty topic id without calling the service", func() {
		client := vaultapi.NewClient(server.URL, "")
		reader, ok := client.(vaultapi.TopicMembersReader)
		Expect(ok).To(BeTrue())
		_, err := reader.TopicMembers(ctx, "private-personal", "")
		Expect(err).NotTo(BeNil())
		Expect(requests).To(BeEmpty())
	})

	// ⚠️ The regression this file exists for. vault-api answers `"warnings": 11`
	// — a JSON number, the count of files it could not index — and this client
	// declared the field `[]string`. The decode then failed on every list read,
	// the task index went empty, and /api/1.0/attention/board returned 500 with
	// the whole attention surface dark behind it (2026-12-12). A numeric
	// `warnings` is the producer's NORMAL shape, so it is exercised against all
	// three list endpoints, not only goals.
	DescribeTable("decodes a numeric warnings on every list endpoint",
		func(read func(vaultapi.Client) error) {
			handler = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"items":[],"total":0,"warnings":11,` +
					`"index_age_seconds":8,"vaults":["private-personal"]}`))
			}
			client := vaultapi.NewClient(server.URL, "")
			Expect(read(client)).To(BeNil())
		},
		Entry("goals", func(client vaultapi.Client) error {
			_, err := client.ListGoals(ctx)
			return err
		}),
		Entry("tasks", func(client vaultapi.Client) error {
			_, err := client.ListTasks(ctx, vaultapi.TaskFilter{})
			return err
		}),
		Entry("topics", func(client vaultapi.Client) error {
			_, err := client.ListTopics(ctx)
			return err
		}),
	)

	It("keeps the items beside a warnings shape it does not recognise", func() {
		// The value is diagnostic and never read, so no shape of it may cost the
		// items next to it — that is exactly how the board went dark.
		for _, warnings := range []string{
			`11`,
			`11.0`,
			`null`,
			`["could not parse a.md","could not parse b.md"]`,
			`[]`,
			`"unexpected"`,
			`true`,
		} {
			handler = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"items":[{"id":"g-1","title":"A Goal"}],` +
					`"total":1,"warnings":` + warnings + `}`))
			}
			client := vaultapi.NewClient(server.URL, "")
			goals, err := client.ListGoals(ctx)
			Expect(err).To(BeNil(), "warnings=%s", warnings)
			Expect(goals).To(HaveLen(1), "warnings=%s", warnings)
		}
	})
})
