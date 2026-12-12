// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// scopeCtx is the context the goal-scope specs build their scope under. The
// scope holds it for its lifetime, exactly as production does.
var scopeCtx = context.Background()

// pagesOfVault builds a vault-api snapshot from a test's own vault fixture.
//
// ⚠️ This is TEST-side parsing and it is deliberate. The production code no
// longer reads a page, so the specs must not exercise a reader that is gone —
// but they were written as "write a vault, ask the scope", and rewriting two
// dozen cases into hand-built item lists would change what they assert. This
// helper keeps each case's shape and confines the frontmatter knowledge to the
// fixture boundary, which is exactly where a test's own fixture belongs.
func pagesOfVault(dir string) *vaultapi.Pages {
	client := &mocks.VaultAPIClient{}
	client.ListGoalsReturns(goalItemsOf(dir), nil)
	client.ListTopicsReturns(topicItemsOf(dir), nil)
	return vaultapi.NewPages(client)
}

// goalItemsOf reads `<dir>/24 Goals/*.md` into vault-api's goal projection.
func goalItemsOf(dir string) []vaultapi.GoalItem {
	items := make([]vaultapi.GoalItem, 0, len(markdownNames(filepath.Join(dir, "24 Goals"))))
	for _, name := range markdownNames(filepath.Join(dir, "24 Goals")) {
		body := readFixture(filepath.Join(dir, "24 Goals", name))
		items = append(items, vaultapi.GoalItem{
			Title:           strings.TrimSuffix(name, ".md"),
			Path:            "24 Goals/" + name,
			ClaudeSessionID: frontmatterScalar(body, "claude_session_id"),
		})
	}
	return items
}

// topicItemsOf reads `<dir>/23 Topics/*.md` into vault-api's topic projection,
// carrying the page's `## Goals` membership.
func topicItemsOf(dir string) []vaultapi.TopicItem {
	items := make([]vaultapi.TopicItem, 0, len(markdownNames(filepath.Join(dir, "23 Topics"))))
	for _, name := range markdownNames(filepath.Join(dir, "23 Topics")) {
		body := readFixture(filepath.Join(dir, "23 Topics", name))
		items = append(items, vaultapi.TopicItem{
			Title:           strings.TrimSuffix(name, ".md"),
			Path:            "23 Topics/" + name,
			ClaudeSessionID: frontmatterScalar(body, "claude_session_id"),
			Goals:           goalsSectionOf(body),
		})
	}
	return items
}

// markdownNames lists the `.md` files in dir, sorted so the fixture's order is
// stable across runs.
func markdownNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		names = append(names, entry.Name())
	}
	return names
}

// readFixture returns the file's content, or "" when it cannot be read — the
// same fail-open shape the fixture writers rely on.
func readFixture(path string) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(body)
}

// frontmatterScalar returns the value of key from the fixture's frontmatter
// block, with surrounding quotes stripped.
func frontmatterScalar(body, key string) string {
	lines := strings.Split(body, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return ""
	}
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != key {
			continue
		}
		return strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return ""
}

// goalsSectionOf returns every `[[title]]` in the page's `## Goals` section.
func goalsSectionOf(body string) []string {
	var titles []string
	inSection := false
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "## ") {
			inSection = strings.TrimSpace(strings.TrimPrefix(line, "## ")) == "Goals"
			continue
		}
		if !inSection {
			continue
		}
		for {
			start := strings.Index(line, "[[")
			if start < 0 {
				break
			}
			end := strings.Index(line[start+2:], "]]")
			if end < 0 {
				break
			}
			titles = append(titles, line[start+2:start+2+end])
			line = line[start+2+end+2:]
		}
	}
	return titles
}
