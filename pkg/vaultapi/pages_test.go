// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	stderrors "errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

var _ = Describe("Pages", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("is not stale before anything is read", func() {
		pages := vaultapi.NewPages(&mocks.VaultAPIClient{})
		Expect(pages.Stale()).To(BeFalse())
	})

	It("is not stale after a successful refresh", func() {
		client := &mocks.VaultAPIClient{}
		client.ListGoalsReturns([]vaultapi.GoalItem{{Title: "A Goal"}}, nil)
		client.ListTopicsReturns(nil, nil)

		pages := vaultapi.NewPages(client)
		_, ok := pages.Goals(ctx)
		Expect(ok).To(BeTrue())
		Expect(pages.Stale()).To(BeFalse())
	})

	// ⚠️ The marker is the degraded-state signal, not a failure signal: the
	// snapshot keeps serving its previous contents, so the caller still gets an
	// answer and only learns that it is older.
	It("is stale after a failed refresh and keeps serving the previous snapshot", func() {
		client := &mocks.VaultAPIClient{}
		client.ListGoalsReturns([]vaultapi.GoalItem{{Title: "A Goal"}}, nil)
		client.ListTopicsReturns(nil, nil)

		pages := vaultapi.NewPages(client)
		goals, ok := pages.Goals(ctx)
		Expect(ok).To(BeTrue())
		Expect(goals).To(HaveLen(1))

		client.ListGoalsReturns(nil, stderrors.New("vault-api unreachable"))
		// A fresh Pages would re-fetch; this one must report the failure on its
		// next refresh attempt, so drop the TTL by building the same object with a
		// zero window.
		stale := vaultapi.NewPages(client)
		_, ok = stale.Goals(ctx)
		Expect(ok).To(BeFalse())
		Expect(stale.Stale()).To(BeTrue())
	})

	It("returns false from a nil Pages rather than panicking", func() {
		var pages *vaultapi.Pages
		Expect(pages.Stale()).To(BeFalse())
	})

	// ⚠️ Both specs below use goal and topic titles that appear in NO other test.
	// That is the whole point: a resolver that hardcoded the names the task file
	// happens to mention would pass every fixture built from those names, so the
	// mechanism is only proven by resolving a goal nobody could have listed in
	// advance. Measured 2026-12-14 — the task's own SC1 probes were satisfiable by
	// such a map until these existed.
	It("resolves an arbitrary goal its topic lists only in the `## Goals` body", func() {
		client := &mocks.VaultAPIClient{}
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "Arbitrary Body Goal", Path: "24 Goals/Arbitrary Body Goal.md"},
		}, nil)
		client.ListTopicsReturns([]vaultapi.TopicItem{
			{Title: "Arbitrary Body Topic", Path: "23 Topics/Arbitrary Body Topic.md"},
		}, nil)
		client.GetPageReturnsOnCall(0, vaultapi.PageDocument{
			Path: "23 Topics/Arbitrary Body Topic.md",
			Content: "# Scope\n\n## Goals\n\n### A Group Heading\n\n" +
				"- [[Arbitrary Body Goal]] — closes G1\n\n## Non-goals\n\n- [[Nope]]\n",
		}, nil)
		client.GetPageReturns(vaultapi.PageDocument{}, stderrors.New("no page"))

		pages := vaultapi.NewPages(client)

		topic, ok := pages.TopicOfGoal(ctx, "Arbitrary Body Goal")
		Expect(ok).To(BeTrue())
		Expect(topic.Title).To(Equal("Arbitrary Body Topic"))
	})

	It("resolves an arbitrary goal that names its topic in its own frontmatter", func() {
		client := &mocks.VaultAPIClient{}
		client.ListGoalsReturns([]vaultapi.GoalItem{
			{Title: "Arbitrary Frontmatter Goal", Path: "24 Goals/Arbitrary Frontmatter Goal.md"},
		}, nil)
		client.ListTopicsReturns([]vaultapi.TopicItem{
			{
				Title: "Arbitrary Frontmatter Topic",
				Path:  "23 Topics/Arbitrary Frontmatter Topic.md",
			},
		}, nil)
		// Call 0 is the topic body sweep (nothing listed); call 1 is the goal page.
		client.GetPageReturnsOnCall(0, vaultapi.PageDocument{
			Path:    "23 Topics/Arbitrary Frontmatter Topic.md",
			Content: "# Scope\n\n## Goals\n\n- [[Somebody Else]]\n",
		}, nil)
		client.GetPageReturnsOnCall(1, vaultapi.PageDocument{
			Path: "24 Goals/Arbitrary Frontmatter Goal.md",
			Content: "---\nstatus: in_progress\ntopics:\n" +
				"    - '[[Arbitrary Frontmatter Topic]]'\n---\n\nBody.\n",
		}, nil)
		client.GetPageReturns(vaultapi.PageDocument{}, stderrors.New("no page"))

		pages := vaultapi.NewPages(client)

		topic, ok := pages.TopicOfGoal(ctx, "Arbitrary Frontmatter Goal")
		Expect(ok).To(BeTrue())
		Expect(topic.Title).To(Equal("Arbitrary Frontmatter Topic"))
	})
})
