// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// fixtureVaultClient serves a spec's own vault fixture through the vault-api
// client interface.
//
// ⚠️ It parses with the SAME functions the file-backed index uses — `taskSessionIDs`,
// `frontmatterList`, `goalSectionTitles` — rather than hand-rolled ones. A weaker
// stand-in would let the vault-api-backed index pass specs the file-backed one
// fails, which is worse than red: it would make a later "green" meaningless.
func fixtureVaultClient(dir string) vaultapi.Client {
	return &fixtureVault{dir: dir}
}

type fixtureVault struct{ dir string }

// ListTasks implements vaultapi.Client from `<dir>/25 Tasks/*.md`.
func (c *fixtureVault) ListTasks(
	_ context.Context,
	_ vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	items := make([]vaultapi.TaskItem, 0)
	for _, name := range fixtureMarkdownNames(filepath.Join(c.dir, taskDirName)) {
		content, err := os.ReadFile(filepath.Join(c.dir, taskDirName, name))
		if err != nil {
			// An unreadable entry contributes nothing, the same fail-open answer the
			// file-backed walk gives.
			continue
		}
		title := strings.TrimSuffix(name, ".md")
		items = append(items, vaultapi.TaskItem{
			ID:              title,
			Title:           title,
			Path:            filepath.Join(taskDirName, name),
			Status:          frontmatterValue(content, taskStatusKey),
			ClaudeSessionID: frontmatterValue(content, taskSessionKey),
			MetricsSessions: frontmatterMetricsSessionIDs(content),
			Goals:           frontmatterList(content, taskGoalsKey),
		})
	}
	return items, nil
}

// GetTask implements vaultapi.Client — the document read, body included.
func (c *fixtureVault) GetTask(_ context.Context, id string) (vaultapi.TaskDocument, error) {
	content, err := os.ReadFile(filepath.Join(c.dir, taskDirName, id+".md"))
	if err != nil {
		return vaultapi.TaskDocument{}, err
	}
	return vaultapi.TaskDocument{ID: id, Title: id, Body: string(content)}, nil
}

// ListGoals implements vaultapi.Client from `<dir>/24 Goals/*.md`.
func (c *fixtureVault) ListGoals(_ context.Context) ([]vaultapi.GoalItem, error) {
	items := make(
		[]vaultapi.GoalItem,
		0,
		len(fixtureMarkdownNames(filepath.Join(c.dir, goalDirName))),
	)
	for _, name := range fixtureMarkdownNames(filepath.Join(c.dir, goalDirName)) {
		items = append(items, vaultapi.GoalItem{
			Title: strings.TrimSuffix(name, ".md"),
			Path:  filepath.Join(goalDirName, name),
		})
	}
	return items, nil
}

// ListTopics implements vaultapi.Client from `<dir>/23 Topics/*.md`, carrying the
// page's `## Goals` membership parsed by the same function the file-backed index
// uses.
func (c *fixtureVault) ListTopics(_ context.Context) ([]vaultapi.TopicItem, error) {
	items := make([]vaultapi.TopicItem, 0)
	for _, name := range fixtureMarkdownNames(filepath.Join(c.dir, topicDirName)) {
		content, err := os.ReadFile(filepath.Join(c.dir, topicDirName, name))
		if err != nil {
			continue
		}
		items = append(items, vaultapi.TopicItem{
			Title: strings.TrimSuffix(name, ".md"),
			Path:  filepath.Join(topicDirName, name),
			Goals: goalSectionTitles(content),
		})
	}
	return items, nil
}

// GetPage implements vaultapi.Client from the fixture's own tree, so a spec can
// exercise the declaration forms vault-api's list endpoints do not project — a
// topic's `## Goals` body and a goal's `topics:`.
func (c *fixtureVault) GetPage(
	_ context.Context,
	_ string,
	path string,
) (vaultapi.PageDocument, error) {
	content, err := os.ReadFile(filepath.Join(c.dir, filepath.FromSlash(path)))
	if err != nil {
		return vaultapi.PageDocument{}, err
	}
	return vaultapi.PageDocument{Path: path, Content: string(content)}, nil
}

// fixtureMarkdownNames lists the `.md` files in dir.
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
