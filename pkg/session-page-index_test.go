// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// errUnreachable stands in for a vault-api that cannot answer.
var errUnreachable = stderrors.New("vault-api unreachable")

var _ = Describe("SessionPageIndex", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	// pagesOf builds a snapshot over a fake vault-api holding exactly the given
	// goal and topic pages. The fixture is vault-api's own projection, not the
	// vault's markdown: this index no longer parses a page, it maps a stamp the
	// service already extracted.
	pagesOf := func(goals []vaultapi.GoalItem, topics []vaultapi.TopicItem) *vaultapi.Pages {
		client := &mocks.VaultAPIClient{}
		client.ListGoalsReturns(goals, nil)
		client.ListTopicsReturns(topics, nil)
		return vaultapi.NewPages(client)
	}

	goalPage := func(title, session string) vaultapi.GoalItem {
		return vaultapi.GoalItem{
			Title:           title,
			Path:            "24 Goals/" + title + ".md",
			ClaudeSessionID: session,
		}
	}
	topicPage := func(title, session string) vaultapi.TopicItem {
		return vaultapi.TopicItem{
			Title:           title,
			Path:            "23 Topics/" + title + ".md",
			ClaudeSessionID: session,
		}
	}

	It("resolves a goal for a manager stamped on exactly one goal page", func() {
		pages := pagesOf(
			[]vaultapi.GoalItem{goalPage("Hold the Open PR Count", "sess-goal")},
			[]vaultapi.TopicItem{topicPage("Manager Layer", "sess-other")},
		)

		goal, goalPath, topic, topicPath := pkg.NewSessionPageIndex(ctx, pages).
			LookupPaths("sess-goal")

		Expect(goal).To(Equal("Hold the Open PR Count"))
		Expect(goalPath).To(Equal("24 Goals/Hold the Open PR Count.md"))
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())
	})

	It("resolves a topic when the session manages a topic page and no goal", func() {
		pages := pagesOf(nil, []vaultapi.TopicItem{topicPage("AI Character Studio", "sess-topic")})

		goal, _, topic, topicPath := pkg.NewSessionPageIndex(ctx, pages).LookupPaths("sess-topic")

		Expect(goal).To(BeEmpty())
		Expect(topic).To(Equal("AI Character Studio"))
		Expect(topicPath).To(Equal("23 Topics/AI Character Studio.md"))
	})

	// ⚠️ The criterion this test exists for: a session claimed by TWO pages
	// resolves nothing. The goal scope picks the first in title order, which is
	// right for a routing tier (it fails open to the fleet) and wrong for a
	// rendered link, where a guess is a wrong answer.
	It("resolves nothing when two goal pages claim the same session", func() {
		pages := pagesOf(
			[]vaultapi.GoalItem{
				goalPage("Alpha", "sess-shared"),
				goalPage("Beta", "sess-shared"),
			},
			nil,
		)

		goal, goalPath, topic, topicPath := pkg.NewSessionPageIndex(ctx, pages).
			LookupPaths("sess-shared")

		Expect(goal).To(BeEmpty())
		Expect(goalPath).To(BeEmpty())
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())
	})

	It("resolves nothing when a goal and a topic both claim the session", func() {
		pages := pagesOf(
			[]vaultapi.GoalItem{goalPage("Alpha", "sess-both")},
			[]vaultapi.TopicItem{topicPage("Some Topic", "sess-both")},
		)

		goal, _, topic, _ := pkg.NewSessionPageIndex(ctx, pages).LookupPaths("sess-both")

		Expect(goal).To(BeEmpty())
		Expect(topic).To(BeEmpty())
	})

	It("resolves nothing for a session stamped on no page", func() {
		pages := pagesOf([]vaultapi.GoalItem{goalPage("Alpha", "sess-goal")}, nil)

		goal, goalPath, topic, topicPath := pkg.NewSessionPageIndex(ctx, pages).
			LookupPaths("sess-fleet-manager")

		Expect(goal).To(BeEmpty())
		Expect(goalPath).To(BeEmpty())
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())
	})

	It("resolves nothing when the vault-api client is absent", func() {
		goal, goalPath, topic, topicPath := pkg.NewSessionPageIndex(ctx, nil).
			LookupPaths("sess-goal")
		Expect(goal).To(BeEmpty())
		Expect(goalPath).To(BeEmpty())
		Expect(topic).To(BeEmpty())
		Expect(topicPath).To(BeEmpty())
	})

	It("resolves nothing when vault-api cannot answer", func() {
		client := &mocks.VaultAPIClient{}
		client.ListGoalsReturns(nil, errUnreachable)
		client.ListTopicsReturns(nil, errUnreachable)

		goal, _, topic, _ := pkg.NewSessionPageIndex(ctx, vaultapi.NewPages(client)).
			LookupPaths("sess-goal")

		// The index degrades to "no link", which is the same direction the
		// provenance resolver already takes: a card loses a link, and nothing
		// invents one.
		Expect(goal).To(BeEmpty())
		Expect(topic).To(BeEmpty())
	})

	It("ignores a page whose stamp is empty", func() {
		pages := pagesOf([]vaultapi.GoalItem{goalPage("Unstamped", "")}, nil)

		goal, _, _, _ := pkg.NewSessionPageIndex(ctx, pages).LookupPaths("")

		Expect(goal).To(BeEmpty())
	})

	It("resolves a quoted stamp the way it resolves an unquoted one", func() {
		pages := pagesOf([]vaultapi.GoalItem{goalPage("Quoted", `"sess-quoted"`)}, nil)

		goal, _, _, _ := pkg.NewSessionPageIndex(ctx, pages).LookupPaths("sess-quoted")

		Expect(goal).To(Equal("Quoted"))
	})
})
