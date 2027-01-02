// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// sweepGateFixture is the page the oracle was taken over. Every expected value in
// this file was produced by running `sweep-gate-classify.py`'s own `progress_hash`,
// `checkbox_count` and `open_box_count` against this exact text — not by reasoning
// about what they ought to return.
const sweepGateFixture = `---
status: in_progress
phase: execution
---
Tags: [[Task]]

---

# Success Criteria

- [ ] one
- [x] two
- [ ] ~~[[Struck Task]]~~ — removed
- [x] ~~[[Struck Task]]~~ — already done
- [/] three

# Progress

- 2026-12-11: filed
- 2026-12-12: more

# Tasks

- [ ] a
`

// sweepGateFakeClient is a hand-written vaultapi.Client.
//
// ⚠️ It is local on purpose: the generated `mocks` package fakes types from this
// package too, so importing it from a `pkg` test closes an import cycle.
type sweepGateFakeClient struct {
	goals        []vaultapi.GoalItem
	topics       []vaultapi.TopicItem
	tasks        []vaultapi.TaskItem
	documents    map[string]vaultapi.TaskDocument
	pages        map[string]vaultapi.PageDocument
	getTaskCalls int
	lastFilter   vaultapi.TaskFilter
}

func (f *sweepGateFakeClient) ListTasks(
	_ context.Context,
	filter vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	f.lastFilter = filter
	return f.tasks, nil
}

func (f *sweepGateFakeClient) GetTask(
	_ context.Context,
	id string,
) (vaultapi.TaskDocument, error) {
	f.getTaskCalls++
	return f.documents[id], nil
}

func (f *sweepGateFakeClient) ListGoals(_ context.Context) ([]vaultapi.GoalItem, error) {
	return f.goals, nil
}

func (f *sweepGateFakeClient) ListTopics(_ context.Context) ([]vaultapi.TopicItem, error) {
	return f.topics, nil
}

func (f *sweepGateFakeClient) GetPage(
	_ context.Context,
	_ string,
	path string,
) (vaultapi.PageDocument, error) {
	if page, ok := f.pages[path]; ok {
		return page, nil
	}
	return vaultapi.PageDocument{Path: path}, nil
}

// sweepGateLogErrorClient fails GetPage and answers PageExists from its fields,
// to pin the absent-vs-transient read distinction.
type sweepGateLogErrorClient struct {
	sweepGateFakeClient
	exists    bool
	existsErr error
}

func (c *sweepGateLogErrorClient) GetPage(
	_ context.Context,
	_ string,
	_ string,
) (vaultapi.PageDocument, error) {
	return vaultapi.PageDocument{}, errors.New("vault-api unavailable")
}

func (c *sweepGateLogErrorClient) PageExists(
	_ context.Context,
	_ string,
	_ string,
) (bool, error) {
	return c.exists, c.existsErr
}

var _ = Describe("sweep gate classifier port", func() {
	ctx := context.Background()

	Describe("SweepGateProgressHash", func() {
		It("reproduces the script's hash for the fixture page", func() {
			// Oracle: progress_hash(sweepGateFixture) == 62c631d60f791cf8.
			Expect(SweepGateProgressHash(sweepGateFixture)).To(Equal("62c631d60f791cf8"))
		})

		It("skips the blank lines after the heading, as the script's \\s* does", func() {
			// The fixture's `# Progress` is followed by a blank line. A naive
			// join-the-lines port folds that blank line into the hash and moves
			// every recorded digest.
			section, ok := sweepGateSection(sweepGateFixture, "Progress")
			Expect(ok).To(BeTrue())
			Expect(section).To(Equal("- 2026-12-11: filed\n- 2026-12-12: more\n"))
		})

		It("hashes the empty string when the page has no Progress section", func() {
			// The script returns sha256("")[:16] rather than skipping the row, so a
			// page without Progress still carries a stable digest.
			Expect(SweepGateProgressHash("# Tasks\n\n- [ ] a\n")).To(Equal(
				SweepGateProgressHash(""),
			))
		})
	})

	Describe("SweepGateLogProgressHash", func() {
		It("a new log entry changes the hash and no new entry does not", func() {
			before := SweepGateLogProgressHash(sweepGateTestLog(
				"- 2026-12-11: filed\n- 2026-12-12: more\n",
			))
			same := SweepGateLogProgressHash(sweepGateTestLog(
				"- 2026-12-11: filed\n- 2026-12-12: more\n",
			))
			after := SweepGateLogProgressHash(sweepGateTestLog(
				"- 2026-12-11: filed\n- 2026-12-12: more\n- 2026-12-12: newest\n",
			))
			Expect(same).To(Equal(before))
			Expect(after).ToNot(Equal(before))
		})

		It("hashes only the dated entries, so the log header is not part of the hash", func() {
			entries := "- 2026-12-11: filed\n- 2026-12-12: more\n"
			Expect(SweepGateLogProgressHash(sweepGateTestLog(entries))).To(Equal(
				SweepGateProgressHash("# Progress\n\n" + entries),
			))
		})

		It("keeps the hash across a bulk move — entries move verbatim to the log file", func() {
			// Before the move the page's `# Progress` holds the entries; after the
			// move the page section is empty and the log file holds the same
			// entries. `vault-cli log move` appends each entry unchanged and
			// removes it from the page, so the two hashes are equal and the
			// migration counts as neither progress nor a stuck verdict.
			entries := "- 2026-12-11: filed\n- 2026-12-12: more\n"
			pageBefore := sweepGateFixture
			Expect(SweepGateProgressHash(pageBefore)).To(Equal(
				SweepGateLogProgressHash(sweepGateTestLog(entries)),
			))
			pageAfter := "# Progress\n\n# Tasks\n\n- [ ] a\n"
			Expect(SweepGateProgressHash(pageAfter)).ToNot(Equal(SweepGateProgressHash(pageBefore)))
		})
	})

	Describe("SweepGateCheckboxCount", func() {
		It("reproduces the script's reading for the fixture page", func() {
			// Oracle: checkbox_count(sweepGateFixture) == "2/5". The unticked struck
			// row is excluded; the ticked struck row is kept, because a struck row
			// that was already ticked is a met box.
			Expect(SweepGateCheckboxCount(sweepGateFixture)).To(Equal("2/5"))
		})

		It("returns the em dash for a page with no boxes", func() {
			Expect(SweepGateCheckboxCount("# Progress\n\n- a note\n")).To(Equal("—"))
		})
	})

	Describe("SweepGateOpenBoxCount", func() {
		It("reads open boxes out of the n/m shape", func() {
			// Oracle: open_box_count("2/5") == 3.
			Expect(SweepGateOpenBoxCount("2/5")).To(Equal(3))
		})

		It("reads the em dash as zero open boxes, not a parse failure", func() {
			Expect(SweepGateOpenBoxCount("—")).To(Equal(0))
		})
	})

	Describe("SweepGateResolveSubject", func() {
		It("resolves a goal subject to its own name", func() {
			client := &sweepGateFakeClient{
				goals: []vaultapi.GoalItem{{Title: "Some Goal", Vault: "private-personal"}},
			}

			branch, members, err := SweepGateResolveSubject(
				ctx, client, "private-personal", "Some Goal",
			)
			Expect(err).To(BeNil())
			Expect(branch).To(Equal(SweepGateSubjectGoal))
			Expect(members).To(Equal([]string{"Some Goal"}))
		})

		It("resolves a topic subject to its declared goals", func() {
			client := &sweepGateFakeClient{
				topics: []vaultapi.TopicItem{{
					Title: "Some Topic", Vault: "private-personal", Goals: []string{"A", "B"},
				}},
			}

			branch, members, err := SweepGateResolveSubject(
				ctx, client, "private-personal", "Some Topic",
			)
			Expect(err).To(BeNil())
			Expect(branch).To(Equal(SweepGateSubjectTopic))
			Expect(members).To(Equal([]string{"A", "B"}))
		})

		It("refuses a name that is both a goal and a topic", func() {
			// Both-match is a refusal, never a silent preference: the two titles are
			// not namespaced, so picking one would gate a tree the operator did not
			// name.
			client := &sweepGateFakeClient{
				goals:  []vaultapi.GoalItem{{Title: "Same Name", Vault: "private-personal"}},
				topics: []vaultapi.TopicItem{{Title: "Same Name", Vault: "private-personal"}},
			}

			_, _, err := SweepGateResolveSubject(ctx, client, "private-personal", "Same Name")
			Expect(err).NotTo(BeNil())
			Expect(err.Error()).To(ContainSubstring("ambiguous subject"))
		})

		It("refuses a subject with no page", func() {
			client := &sweepGateFakeClient{}

			_, _, err := SweepGateResolveSubject(ctx, client, "private-personal", "Nothing")
			Expect(err).NotTo(BeNil())
			Expect(err.Error()).To(ContainSubstring("no subject page"))
		})

		It("ignores a same-named page in another vault", func() {
			// Two vaults may hold a task of the same title; the gate must resolve
			// against the vault it was asked about.
			client := &sweepGateFakeClient{
				goals: []vaultapi.GoalItem{{Title: "Some Goal", Vault: "seibert-personal"}},
			}

			_, _, err := SweepGateResolveSubject(ctx, client, "private-personal", "Some Goal")
			Expect(err).NotTo(BeNil())
		})

		It("resolves a goal when the vault is the enumerator's vault path", func() {
			// Regression 2026-12-15: the notify job passes SweepGateSubject.Vault,
			// which the daemon subject lister stamps with the vault PATH
			// (`/vaults/private-personal`), while vault-api
			// reports the vault NAME (`private-personal`). The exact comparison
			// `goal.Vault != vault` matched nothing, so every change-wake for the
			// subject failed open with `no subject page`.
			client := &sweepGateFakeClient{
				goals: []vaultapi.GoalItem{{
					ID:    "the-fleets-deterministic-python-jobs-run-inside-claude-wrapper",
					Title: "The Fleet's Deterministic Python Jobs Run Inside claude-wrapper",
					Path:  "24 Goals/The Fleet's Deterministic Python Jobs Run Inside claude-wrapper.md",
					Vault: "private-personal",
				}},
			}

			branch, members, err := SweepGateResolveSubject(
				ctx,
				client,
				"/vaults/private-personal",
				"The Fleet's Deterministic Python Jobs Run Inside claude-wrapper",
			)
			Expect(err).To(BeNil())
			Expect(branch).To(Equal(SweepGateSubjectGoal))
			Expect(members).To(Equal([]string{
				"The Fleet's Deterministic Python Jobs Run Inside claude-wrapper",
			}))
		})
	})

	Describe("SweepGateResolveTracked", func() {
		It("selects a task whose goals name a member, and a task named directly", func() {
			client := &sweepGateFakeClient{
				tasks: []vaultapi.TaskItem{
					{
						ID: "1", Title: "By Goal", Goals: []string{"Some Goal"},
						Status: "in_progress", Phase: "execution",
					},
					{ID: "2", Title: "By Name", Goals: []string{"Other"}},
					{ID: "3", Title: "Unrelated", Goals: []string{"Other"}},
				},
				documents: map[string]vaultapi.TaskDocument{
					"1": {ID: "1", Body: sweepGateFixture},
					"2": {ID: "2", Body: "# Progress\n\n- x\n"},
				},
			}

			tracked, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal", "By Name"},
			)
			Expect(err).To(BeNil())
			Expect(tracked).To(HaveLen(2))
			// Sorted by name, as the script's final sort does.
			Expect(tracked[0].Name).To(Equal("By Goal"))
			Expect(tracked[1].Name).To(Equal("By Name"))
			// The row carries the body-derived fields the verdict reads.
			Expect(tracked[0].ProgressHash).To(Equal("62c631d60f791cf8"))
			Expect(tracked[0].Met).To(Equal("2/5"))
			Expect(tracked[0].Status).To(Equal("in_progress"))
			Expect(tracked[0].Phase).To(Equal("execution"))
			Expect(tracked[0].Liveness).To(Equal(SweepGateLivenessNone))
		})

		It("carries the row's claude_session_id and metrics_sessions session ids", func() {
			// SC6: the resolved SessionIDs come from the typed list projection, not
			// from the record endpoint's untyped frontmatter map.
			client := &sweepGateFakeClient{
				tasks: []vaultapi.TaskItem{{
					ID: "1", Title: "By Goal", Goals: []string{"Some Goal"},
					ClaudeSessionID: "own-session",
					MetricsSessions: []string{"s1", "s2"},
				}},
				documents: map[string]vaultapi.TaskDocument{
					"1": {ID: "1", Body: sweepGateFixture},
				},
			}

			tracked, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal"},
			)
			Expect(err).To(BeNil())
			Expect(tracked).To(HaveLen(1))
			Expect(tracked[0].SessionIDs).To(Equal([]string{"own-session", "s1", "s2"}))
		})

		It("reads no row it did not select", func() {
			client := &sweepGateFakeClient{
				tasks: []vaultapi.TaskItem{
					{ID: "3", Title: "Unrelated", Goals: []string{"Other"}},
				},
			}

			tracked, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal"},
			)
			Expect(err).To(BeNil())
			Expect(tracked).To(BeEmpty())
			// One GetTask per selected row means zero here — the list projection
			// answers membership on its own.
			Expect(client.getTaskCalls).To(Equal(0))
		})

		It("filters tasks by the vault-api vault name when given the vault path", func() {
			// Regression 2026-12-15: the classifier passes SweepGateSubject.Vault,
			// which is the vault PATH; vault-api's task filter takes the vault NAME,
			// and a path filter returns zero tasks.
			client := &sweepGateFakeClient{}

			_, err := SweepGateResolveTracked(
				ctx,
				client,
				"/vaults/private-personal",
				[]string{"Some Goal"},
			)
			Expect(err).To(BeNil())
			Expect(client.lastFilter.Vault).To(Equal("private-personal"))
		})

		It("selects a task whose goals are the wikilink form of a goal member", func() {
			// Regression 2026-12-18: vault-api returns task `goals:` entries as
			// raw wikilinks (`[[Some Goal]]`), while a goal subject's member is
			// the bare title (`Some Goal`). Comparing the raw strings matched
			// nothing, so a resolved goal tracked zero tasks (snapshot
			// `tasks: {}`).
			client := &sweepGateFakeClient{
				tasks: []vaultapi.TaskItem{
					{
						ID: "1", Title: "By Goal", Goals: []string{"[[Some Goal]]"},
						Status: "in_progress", Phase: "execution",
					},
				},
				documents: map[string]vaultapi.TaskDocument{
					"1": {ID: "1", Body: sweepGateFixture},
				},
			}

			tracked, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal"},
			)
			Expect(err).To(BeNil())
			Expect(tracked).To(HaveLen(1))
			Expect(tracked[0].Name).To(Equal("By Goal"))
		})

		It("matches a quoted or aliased wikilink goal against its bare member title", func() {
			client := &sweepGateFakeClient{
				tasks: []vaultapi.TaskItem{
					{
						ID: "1", Title: "Aliased", Goals: []string{"[[Some Goal|alias]]"},
						Status: "in_progress", Phase: "execution",
					},
					{
						ID: "2", Title: "Quoted",
						Goals:  []string{"'[[Some Goal]]'"},
						Status: "in_progress", Phase: "execution",
					},
				},
				documents: map[string]vaultapi.TaskDocument{
					"1": {ID: "1", Body: sweepGateFixture},
					"2": {ID: "2", Body: sweepGateFixture},
				},
			}

			tracked, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal"},
			)
			Expect(err).To(BeNil())
			Expect(tracked).To(HaveLen(2))
		})

		It("reads the log file when one exists and falls back to the page when not", func() {
			entries := "- 2026-12-11: filed\n- 2026-12-12: more\n"
			client := &sweepGateFakeClient{
				tasks: []vaultapi.TaskItem{
					{ID: "1", Title: "With Log", Goals: []string{"Some Goal"}},
					{ID: "2", Title: "No Log", Goals: []string{"Some Goal"}},
				},
				documents: map[string]vaultapi.TaskDocument{
					"1": {ID: "1", Body: "# Progress\n\n- old page entry\n"},
					"2": {ID: "2", Body: sweepGateFixture},
				},
				pages: map[string]vaultapi.PageDocument{
					SweepGateLogPath("With Log"): {
						Path:    SweepGateLogPath("With Log"),
						Content: sweepGateTestLog(entries),
					},
				},
			}

			tracked, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal"},
			)
			Expect(err).To(BeNil())
			Expect(tracked).To(HaveLen(2))
			// Sorted by name: "No Log" then "With Log".
			Expect(tracked[0].Name).To(Equal("No Log"))
			Expect(tracked[0].HasLog).To(BeFalse())
			Expect(tracked[0].ProgressHash).To(Equal("62c631d60f791cf8"))
			Expect(tracked[1].Name).To(Equal("With Log"))
			Expect(tracked[1].HasLog).To(BeTrue())
			Expect(tracked[1].ProgressHash).To(Equal(
				SweepGateLogProgressHash(sweepGateTestLog(entries)),
			))
		})

		It("returns the read error when the log file exists but could not be read", func() {
			client := &sweepGateLogErrorClient{exists: true}
			client.tasks = []vaultapi.TaskItem{
				{ID: "1", Title: "With Log", Goals: []string{"Some Goal"}},
			}
			client.documents = map[string]vaultapi.TaskDocument{
				"1": {ID: "1", Body: sweepGateFixture},
			}

			_, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal"},
			)
			Expect(err).ToNot(BeNil())
		})

		It("treats an absent log file as no log file, not as a read failure", func() {
			client := &sweepGateLogErrorClient{exists: false}
			client.tasks = []vaultapi.TaskItem{
				{ID: "1", Title: "With Log", Goals: []string{"Some Goal"}},
			}
			client.documents = map[string]vaultapi.TaskDocument{
				"1": {ID: "1", Body: sweepGateFixture},
			}

			tracked, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal"},
			)
			Expect(err).To(BeNil())
			Expect(tracked).To(HaveLen(1))
			Expect(tracked[0].HasLog).To(BeFalse())
			Expect(tracked[0].ProgressHash).To(Equal("62c631d60f791cf8"))
		})

		It("propagates an error when the log file's existence cannot be determined", func() {
			client := &sweepGateLogErrorClient{existsErr: errors.New("vault-api unavailable")}
			client.tasks = []vaultapi.TaskItem{
				{ID: "1", Title: "With Log", Goals: []string{"Some Goal"}},
			}
			client.documents = map[string]vaultapi.TaskDocument{
				"1": {ID: "1", Body: sweepGateFixture},
			}

			_, err := SweepGateResolveTracked(
				ctx, client, "private-personal", []string{"Some Goal"},
			)
			Expect(err).ToNot(BeNil())
		})
	})

	Describe("sweepGateSessionIDs", func() {
		It("puts the own session first, deduplicates, and skips empty or null ids", func() {
			ids := sweepGateSessionIDs(
				"own",
				[]string{"own", "s1", " s2 ", "'s3'", "", "null", "~"},
			)
			Expect(ids).To(Equal([]string{"own", "s1", "s2", "s3"}))
		})

		It("returns the own session alone when there are no metrics sessions", func() {
			Expect(sweepGateSessionIDs("own", nil)).To(Equal([]string{"own"}))
			Expect(sweepGateSessionIDs("own", []string{})).To(Equal([]string{"own"}))
		})

		It("returns an empty set when the page records no session at all", func() {
			Expect(sweepGateSessionIDs("", nil)).To(BeEmpty())
		})
	})
})

// sweepGateListServer answers the list endpoints with one fixed shape, so the
// unready-index specs exercise the REAL client and the REAL classifier over the
// wire rather than a hand-written fake that could not carry an index age.
func sweepGateListServer(status int, goals, topics, tasks string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			switch r.URL.Path {
			case "/api/v1/tasks":
				_, _ = w.Write([]byte(tasks))
			case "/api/v1/topics":
				_, _ = w.Write([]byte(topics))
			default:
				_, _ = w.Write([]byte(goals))
			}
		},
	))
}

var _ = Describe("sweep gate unready index", func() {
	ctx := context.Background()

	// classifyFailOpen runs the real classifier against the stub and returns the
	// fail-open line it emitted — the reason the gate actually reports.
	classifyFailOpen := func(server *httptest.Server, subject string) string {
		classifier := NewSweepGateGoClassifier(
			vaultapi.NewClient(server.URL, ""), nil, libtime.NewCurrentDateTime(),
		).WithGateFeed(sweepGateFakeFeed{})
		result, err := classifier.Classify(
			ctx, subject, "private-personal", "", GinkgoT().TempDir(),
		)
		Expect(err).To(BeNil())
		Expect(result.ExitCode).To(Equal(sweepGateClassifyActionableCode))
		return result.Output
	}

	It("names the index when vault-api answers 503 starting", func() {
		server := sweepGateListServer(
			http.StatusServiceUnavailable,
			`{"status":"starting"}`,
			`{"status":"starting"}`,
			`{"status":"starting"}`,
		)
		defer server.Close()

		line := classifyFailOpen(server, "Some Goal")
		Expect(line).To(ContainSubstring("vault-api index not ready"))
		Expect(line).To(ContainSubstring("/api/v1/goals"))
		Expect(line).NotTo(ContainSubstring("no subject page"))
	})

	It("names the index when index_age_seconds exceeds the threshold", func() {
		stale := int64(SweepGateIndexStaleThreshold/time.Second) + 1
		body := fmt.Sprintf(`{"items":[],"total":0,"index_age_seconds":%d}`, stale)
		server := sweepGateListServer(http.StatusOK, body, body, body)
		defer server.Close()

		line := classifyFailOpen(server, "Some Goal")
		Expect(line).To(ContainSubstring("vault-api index is stale"))
		Expect(line).To(ContainSubstring(fmt.Sprintf("index_age_seconds=%d", stale)))
		Expect(line).To(ContainSubstring(fmt.Sprintf(
			"exceeds %d", int64(SweepGateIndexStaleThreshold/time.Second),
		)))
		Expect(line).NotTo(ContainSubstring("no subject page"))
	})

	It("still reports no subject page on a healthy index", func() {
		fresh := `{"items":[],"total":0,"index_age_seconds":10}`
		server := sweepGateListServer(http.StatusOK, fresh, fresh, fresh)
		defer server.Close()

		line := classifyFailOpen(server, "Some Goal")
		Expect(line).To(ContainSubstring("no subject page"))
		Expect(line).NotTo(ContainSubstring("index is stale"))
		Expect(line).NotTo(ContainSubstring("index not ready"))
	})

	It("resolves a present subject on a healthy index", func() {
		server := sweepGateListServer(
			http.StatusOK,
			`{"items":[{"title":"Some Goal","vault":"private-personal"}],"total":1,"index_age_seconds":10}`,
			`{"items":[],"total":0,"index_age_seconds":10}`,
			`{"items":[],"total":0,"index_age_seconds":10}`,
		)
		defer server.Close()

		branch, members, err := SweepGateResolveSubject(
			ctx, vaultapi.NewClient(server.URL, ""), "private-personal", "Some Goal",
		)
		Expect(err).To(BeNil())
		Expect(branch).To(Equal(SweepGateSubjectGoal))
		Expect(members).To(Equal([]string{"Some Goal"}))
	})
})

// sweepGateTopicMembersFakeClient is a hand-written vaultapi.Client that also
// satisfies vaultapi.TopicMembersReader, so the union and failure paths can be
// driven without an HTTP stub.
type sweepGateTopicMembersFakeClient struct {
	sweepGateFakeClient
	members map[string][]string
	err     error
}

func (f *sweepGateTopicMembersFakeClient) TopicMembers(
	_ context.Context,
	_ string,
	id string,
) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.members[id], nil
}

// sweepGateTopicMembersServer serves one topic whose goals exist only on the
// content route, beside the list endpoints. The topic list's `goals` field is
// empty on purpose: that is the projection vault-api serves for 4 of the 5
// topics measured on 2026-12-26.
func sweepGateTopicMembersServer(members string) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/goals", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[],"total":0,"index_age_seconds":10}`))
	})
	mux.HandleFunc("/api/v1/topics", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"id":"echo-sky-run","title":"Echo Sky Run",` +
			`"vault":"private-personal","path":"23 Topics/Echo Sky Run.md","goals":[]}],` +
			`"total":1,"index_age_seconds":10}`))
	})
	mux.HandleFunc(
		"/api/v1/topics/echo-sky-run/content",
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"members":` + members + `}`))
		},
	)
	mux.HandleFunc("/api/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"id":"t1","title":"Task One",` +
			`"goals":["[[Goal A]]"],"vault":"private-personal",` +
			`"status":"in_progress","phase":"execution"}],"total":1,"index_age_seconds":10}`))
	})
	mux.HandleFunc("/api/v1/tasks/t1", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"t1","title":"Task One","frontmatter":{},` +
			`"body":"# Progress\n\n- x\n"}`))
	})
	return httptest.NewServer(mux)
}

var _ = Describe("sweep gate topic goals from the ## Goals body", func() {
	ctx := context.Background()

	It("resolves a topic whose goals live only in the ## Goals section", func() {
		// SC1 regression: vault-api's topic list projects only the frontmatter
		// `goals:` (empty here), so the members must come from the content route —
		// the same `members` field claude-wrapper's own gate reads. Pre-fix the
		// resolver returned the empty frontmatter list, tracked zero rows and
		// reported nothing changed forever.
		server := sweepGateTopicMembersServer(`["Goal A","Goal B"]`)
		defer server.Close()
		client := vaultapi.NewClient(server.URL, "")

		branch, members, err := SweepGateResolveSubject(
			ctx, client, "private-personal", "Echo Sky Run",
		)
		Expect(err).To(BeNil())
		Expect(branch).To(Equal(SweepGateSubjectTopic))
		Expect(members).To(Equal([]string{"Goal A", "Goal B"}))

		tracked, err := SweepGateResolveTracked(ctx, client, "private-personal", members)
		Expect(err).To(BeNil())
		Expect(tracked).To(HaveLen(1))
		Expect(tracked[0].Name).To(Equal("Task One"))
	})

	It("unions the frontmatter goals with the ## Goals members", func() {
		client := &sweepGateTopicMembersFakeClient{
			sweepGateFakeClient: sweepGateFakeClient{
				topics: []vaultapi.TopicItem{{
					ID: "some-topic", Title: "Some Topic", Vault: "private-personal",
					Goals: []string{"[[Frontmatter Goal]]"},
				}},
			},
			members: map[string][]string{"some-topic": {"Body Goal", "Frontmatter Goal"}},
		}

		_, members, err := SweepGateResolveSubject(
			ctx, client, "private-personal", "Some Topic",
		)
		Expect(err).To(BeNil())
		Expect(members).To(Equal([]string{"[[Frontmatter Goal]]", "Body Goal"}))
	})

	It("fails open when the content route cannot be read", func() {
		client := &sweepGateTopicMembersFakeClient{
			sweepGateFakeClient: sweepGateFakeClient{
				topics: []vaultapi.TopicItem{{
					ID: "some-topic", Title: "Some Topic", Vault: "private-personal",
				}},
			},
			err: errors.New("vault-api is down"),
		}

		_, _, err := SweepGateResolveSubject(ctx, client, "private-personal", "Some Topic")
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("read ## Goals members"))
	})
})
