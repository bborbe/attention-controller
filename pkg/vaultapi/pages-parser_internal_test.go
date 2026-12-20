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

func TestGoalTopicTitle(t *testing.T) {
	got := goalTopicTitle([]string{"[[Development Pipeline Throughput]]", "[[Another Topic]]"})
	if got != "Development Pipeline Throughput" {
		t.Fatalf("goalTopicTitle = %q; want Development Pipeline Throughput", got)
	}
}

func TestGoalTopicTitle_PlainAndAliased(t *testing.T) {
	if got := goalTopicTitle([]string{"plain", "[[Inline Topic|alias]]"}); got != "Inline Topic" {
		t.Fatalf("goalTopicTitle = %q; want Inline Topic", got)
	}
}

func TestGoalTopicTitle_Absent(t *testing.T) {
	if got := goalTopicTitle(nil); got != "" {
		t.Fatalf("goalTopicTitle = %q; want empty", got)
	}
}
