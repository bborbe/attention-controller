// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"testing"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// topicOfClient serves a fixed vault through the vault-api client interface.
//
// ⚠️ It mirrors the real service, not the fixture vaults in this package:
// ListTopics carries only the frontmatter `goals:` projection, so a topic whose
// goals live in its `## Goals` body arrives with Goals empty — the shape that
// made the rung unreachable. Serving body-derived goals here would make the test
// pass on a path the live system never takes.
type topicOfClient struct {
	goals  []vaultapi.GoalItem
	topics []vaultapi.TopicItem
	pages  map[string]string
	reads  int
}

func (c *topicOfClient) ListTasks(
	context.Context,
	vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	return nil, nil
}

func (c *topicOfClient) GetTask(context.Context, string) (vaultapi.TaskDocument, error) {
	return vaultapi.TaskDocument{}, nil
}

func (c *topicOfClient) ListGoals(context.Context) ([]vaultapi.GoalItem, error) {
	return c.goals, nil
}

func (c *topicOfClient) ListTopics(context.Context) ([]vaultapi.TopicItem, error) {
	return c.topics, nil
}

func (c *topicOfClient) GetPage(
	_ context.Context,
	_ string,
	path string,
) (vaultapi.PageDocument, error) {
	c.reads++
	content, ok := c.pages[path]
	if !ok {
		return vaultapi.PageDocument{}, errors.New("no fixture page " + path)
	}
	return vaultapi.PageDocument{Path: path, Content: content}, nil
}

// TestTopicOf is SC1's probe: TopicOf must resolve a goal that declares its
// topic in its own frontmatter, and a goal listed only under a `###`
// sub-heading inside a topic's `## Goals`.
func TestTopicOf(t *testing.T) {
	const topicTitle = "Development Pipeline Throughput"

	const frontmatterOnlyA = "claude-wrapper Stays Under a Pinned CPU and Allocation Bar"
	const frontmatterOnlyB = "The attention-controller's Cost Fix Stays Fixed"
	const underSubHeading = "Managers Unblock Their Own Workers and Approve Routine Permissions Within Policy"

	client := &topicOfClient{
		goals: []vaultapi.GoalItem{
			{Title: frontmatterOnlyA, Path: "24 Goals/" + frontmatterOnlyA + ".md"},
			{Title: frontmatterOnlyB, Path: "24 Goals/" + frontmatterOnlyB + ".md"},
			{Title: underSubHeading, Path: "24 Goals/" + underSubHeading + ".md"},
		},
		// The real projection: vault-api reports a topic's frontmatter `goals:`
		// only, and this topic declares none.
		topics: []vaultapi.TopicItem{{
			Title: topicTitle,
			Path:  "23 Topics/" + topicTitle + ".md",
			Goals: nil,
		}},
		pages: map[string]string{
			"24 Goals/" + frontmatterOnlyA + ".md": "---\nstatus: in_progress\ntopics:\n" +
				"    - '[[Development Pipeline Throughput]]'\n---\n\nGoal body.\n",
			"24 Goals/" + frontmatterOnlyB + ".md": "---\nstatus: in_progress\ntopics:\n" +
				"    - '[[Development Pipeline Throughput]]'\n---\n\nGoal body.\n",
			"24 Goals/" + underSubHeading + ".md": "---\nstatus: in_progress\n---\n\n" +
				"Goal body with no `topics:` — the topic body is the only declaration.\n",
			"23 Topics/" + topicTitle + ".md": "# Scope\n\n## Goals\n\n" +
				"- [[Flow Baseline Names the Binding Stage]] — closes G2\n\n" +
				"### Lever A — Operator attention and decision quality\n\n" +
				"- [[" + underSubHeading + "]] — closes G2\n\n" +
				"## Non-goals\n\n- [[Not A Goal At All]]\n",
		},
	}

	scope := pkg.NewGoalScope(context.Background(), vaultapi.NewPages(client), nil)

	for _, goal := range []string{frontmatterOnlyA, frontmatterOnlyB, underSubHeading} {
		t.Run(goal, func(t *testing.T) {
			got, ok := scope.TopicOf(goal)
			if !ok {
				t.Fatalf("TopicOf(%q) = _, false; want %q", goal, topicTitle)
			}
			if got != topicTitle {
				t.Fatalf("TopicOf(%q) = %q; want %q", goal, got, topicTitle)
			}
		})
	}

	t.Run("a goal listed under Non-goals is not a member", func(t *testing.T) {
		if got, ok := scope.TopicOf("Not A Goal At All"); ok {
			t.Fatalf("TopicOf(Non-goals bullet) = %q, true; want _, false", got)
		}
	})

	t.Run("an unknown goal resolves to nothing", func(t *testing.T) {
		if got, ok := scope.TopicOf("A Goal No Topic Declares"); ok {
			t.Fatalf("TopicOf(unknown) = %q, true; want _, false", got)
		}
	})

	// ⚠️ The cache is the constraint that keeps this fix from being worse than
	// the defect: one body sweep for every topic, and one page read per goal —
	// never one read per card. A second pass must add no reads at all.
	t.Run("page reads are cached", func(t *testing.T) {
		before := client.reads
		for _, goal := range []string{frontmatterOnlyA, frontmatterOnlyB, underSubHeading} {
			if _, ok := scope.TopicOf(goal); !ok {
				t.Fatalf("TopicOf(%q) missed on the cached pass", goal)
			}
		}
		if client.reads != before {
			t.Fatalf("second pass read %d pages; want 0", client.reads-before)
		}
	})
}
