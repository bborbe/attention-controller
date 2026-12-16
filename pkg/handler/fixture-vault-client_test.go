// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// fixtureTaskIndex builds the vault-api-backed task index over a spec's own
// vault fixture, so every case keeps its "write a vault, ask the board" shape.
//
// ⚠️ The name is non-empty on purpose: an empty vault name is the documented
// "no vault-api read" state and short-circuits the index, so a fixture passing
// "" would build an empty index and every board spec that resolves a task name
// would fail. The fixture client ignores the name.
func fixtureTaskIndex(dir string, clock libtime.CurrentDateTimeGetter) pkg.TaskIndex {
	return pkg.NewVaultAPITaskIndex(
		context.Background(),
		&fixtureVault{dir: dir},
		"fixture",
		clock,
	)
}

// fixtureVault serves a spec's vault fixture through the vault-api client
// interface.
//
// ⚠️ It parses the same shapes package pkg's own fixture does — a scalar
// frontmatter value, a `goals:` list of quoted wikilinks, and a `## Goals`
// section of bare wikilinks — because a weaker stand-in here would let the board
// pass on a fixture the real vault-api would read differently.
type fixtureVault struct{ dir string }

// ListTasks implements vaultapi.Client from `<dir>/25 Tasks/*.md`.
func (c *fixtureVault) ListTasks(
	_ context.Context,
	_ vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	taskNames := fixtureMarkdownNames(filepath.Join(c.dir, "25 Tasks"))
	items := make([]vaultapi.TaskItem, 0, len(taskNames))
	for _, name := range taskNames {
		content := fixtureRead(filepath.Join(c.dir, "25 Tasks", name))
		title := strings.TrimSuffix(name, ".md")
		items = append(items, vaultapi.TaskItem{
			ID:              title,
			Title:           title,
			Path:            "25 Tasks/" + name,
			Status:          fixtureScalar(content, "status"),
			ClaudeSessionID: fixtureScalar(content, "claude_session_id"),
			MetricsSessions: fixtureMetricsSessionIDs(content),
			Goals:           fixtureListItems(content, "goals"),
		})
	}
	return items, nil
}

// GetTask implements vaultapi.Client — the document read, body included.
func (c *fixtureVault) GetTask(_ context.Context, id string) (vaultapi.TaskDocument, error) {
	return vaultapi.TaskDocument{
		ID:    id,
		Title: id,
		Body:  fixtureRead(filepath.Join(c.dir, "25 Tasks", id+".md")),
	}, nil
}

// ListGoals implements vaultapi.Client from `<dir>/24 Goals/*.md`.
func (c *fixtureVault) ListGoals(_ context.Context) ([]vaultapi.GoalItem, error) {
	goalNames := fixtureMarkdownNames(filepath.Join(c.dir, "24 Goals"))
	items := make([]vaultapi.GoalItem, 0, len(goalNames))
	for _, name := range goalNames {
		items = append(items, vaultapi.GoalItem{
			Title: strings.TrimSuffix(name, ".md"),
			Path:  "24 Goals/" + name,
		})
	}
	return items, nil
}

// ListTopics implements vaultapi.Client from `<dir>/23 Topics/*.md`, carrying
// the page's `## Goals` membership.
func (c *fixtureVault) ListTopics(_ context.Context) ([]vaultapi.TopicItem, error) {
	topicNames := fixtureMarkdownNames(filepath.Join(c.dir, "23 Topics"))
	items := make([]vaultapi.TopicItem, 0, len(topicNames))
	for _, name := range topicNames {
		content := fixtureRead(filepath.Join(c.dir, "23 Topics", name))
		items = append(items, vaultapi.TopicItem{
			Title: strings.TrimSuffix(name, ".md"),
			Path:  "23 Topics/" + name,
			Goals: fixtureGoalsSection(content),
		})
	}
	return items, nil
}

// GetPage implements vaultapi.Client from the fixture's own tree, so a spec can
// exercise the declaration forms the list endpoints do not project.
func (c *fixtureVault) GetPage(
	_ context.Context,
	_ string,
	path string,
) (vaultapi.PageDocument, error) {
	return vaultapi.PageDocument{
		Path:    path,
		Content: fixtureRead(filepath.Join(c.dir, filepath.FromSlash(path))),
	}, nil
}

// fixtureMarkdownNames lists the `.md` files in dir, sorted by name.
func fixtureMarkdownNames(dir string) []string {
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

// fixtureRead returns the file's content, or "" when it cannot be read.
func fixtureRead(path string) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(body)
}

// fixtureFrontmatter returns the lines between the first two `---` fences.
func fixtureFrontmatter(content string) []string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) != "---" {
			continue
		}
		if start >= 0 {
			return lines[start:i]
		}
		start = i + 1
	}
	return nil
}

// fixtureScalar returns the value of one frontmatter scalar key.
func fixtureScalar(content, key string) string {
	for _, line := range fixtureFrontmatter(content) {
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != key {
			continue
		}
		return strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return ""
}

// fixtureListItems returns the raw entries of one frontmatter list key, or nil
// for the inline empty form `[]`.
func fixtureListItems(content, key string) []string {
	var entries []string
	inList := false
	for _, line := range fixtureFrontmatter(content) {
		if !inList {
			name, value, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(name) != key {
				continue
			}
			if strings.TrimSpace(value) == "[]" {
				return nil
			}
			inList = true
			continue
		}
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "-") {
			break
		}
		entries = append(entries, trimmed)
	}
	return entries
}

// fixtureMetricsSessionIDs returns the session_id of every `metrics_sessions`
// entry, in order.
func fixtureMetricsSessionIDs(content string) []string {
	var ids []string
	inList := false
	for _, line := range fixtureFrontmatter(content) {
		if !inList {
			name, _, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(name) != "metrics_sessions" {
				continue
			}
			inList = true
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "-") && !strings.HasPrefix(line, " ") {
			break
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(trimmed, "-"), ":")
		if !ok || strings.TrimSpace(name) != "session_id" {
			continue
		}
		if id := strings.Trim(strings.TrimSpace(value), `"'`); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// fixtureGoalsSection returns every `[[title]]` listed under the page's
// `## Goals` heading, as bare titles.
func fixtureGoalsSection(content string) []string {
	var titles []string
	inSection := false
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if !inSection {
			if trimmed == "## Goals" {
				inSection = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			break
		}
		if !strings.HasPrefix(trimmed, "-") {
			continue
		}
		if title, ok := fixtureWikilinkTitle(trimmed); ok {
			titles = append(titles, title)
		}
	}
	return titles
}

// fixtureWikilinkTitle returns the `[[title]]` one list item names.
func fixtureWikilinkTitle(raw string) (string, bool) {
	entry := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "-"))
	if len(entry) >= 2 {
		first, last := entry[0], entry[len(entry)-1]
		if (first == '"' || first == '\'') && first == last {
			entry = strings.TrimSpace(entry[1 : len(entry)-1])
			entry = strings.ReplaceAll(entry, "''", "'")
		}
	}
	open := strings.Index(entry, "[[")
	if open < 0 {
		return "", false
	}
	rest := entry[open+2:]
	end := strings.Index(rest, "]]")
	if end < 0 {
		return "", false
	}
	inner := rest[:end]
	if alias := strings.Index(inner, "|"); alias >= 0 {
		inner = inner[:alias]
	}
	title := strings.TrimSpace(inner)
	if title == "" {
		return "", false
	}
	return title, true
}
