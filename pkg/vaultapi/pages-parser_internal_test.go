// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"reflect"
	"testing"
)

func TestGoalSectionTitles(t *testing.T) {
	const body = "# Scope\n\n## Goals\n\n" +
		"- [[Top Level Goal]] — closes G2\n" +
		"- [[Second Top Level Goal]]\n\n" +
		"### Lever A — Operator attention\n\n" +
		"- [[Under Lever A]] — closes G2\n\n" +
		"#### Deeper\n\n" +
		"- [[Under A Fourth Level]]\n\n" +
		"## Non-goals\n\n" +
		"- [[Not A Member]]\n\n" +
		"# Impact\n\n" +
		"- [[Also Not A Member]]\n"

	got := goalSectionTitles(body)
	want := []string{
		"Top Level Goal",
		"Second Top Level Goal",
		"Under Lever A",
		"Under A Fourth Level",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("goalSectionTitles = %v; want %v", got, want)
	}
}

func TestGoalSectionTitles_NoSection(t *testing.T) {
	if got := goalSectionTitles("# Impact\n\n- [[X]]\n"); len(got) != 0 {
		t.Fatalf("goalSectionTitles = %v; want empty", got)
	}
}

func TestFrontmatterTopics(t *testing.T) {
	const block = "---\nstatus: in_progress\ntopics:\n" +
		"    - '[[Development Pipeline Throughput]]'\n" +
		"    - '[[Another Topic]]'\n" +
		"themes:\n    - '[[Reduce Manual Work]]'\n---\n\nBody.\n"

	got := frontmatterTopics(block)
	want := []string{"Development Pipeline Throughput", "Another Topic"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("frontmatterTopics = %v; want %v", got, want)
	}
}

func TestFrontmatterTopics_InlineList(t *testing.T) {
	const block = "---\ntopics: ['[[Inline Topic]]']\n---\n\nBody.\n"

	got := frontmatterTopics(block)
	want := []string{"Inline Topic"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("frontmatterTopics = %v; want %v", got, want)
	}
}

func TestFrontmatterTopics_Absent(t *testing.T) {
	if got := frontmatterTopics("---\nstatus: in_progress\n---\n\nBody.\n"); len(got) != 0 {
		t.Fatalf("frontmatterTopics = %v; want empty", got)
	}
}
