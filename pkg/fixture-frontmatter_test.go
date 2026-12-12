// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "strings"

// This file holds the frontmatter parsers the fixtures use to stand in for
// vault-api. They are TEST-ONLY on purpose: production reads every one of these
// facts from vault-api's typed endpoints, and a parser left in production code
// would be a second definition of a task that drifts from the first.
//
// ⚠️ The fixtures parse with these SAME functions rather than hand-rolled ones.
// A weaker stand-in would let the vault-api-backed index pass specs the old
// file-backed one failed, which is worse than red: it would make a later "green"
// meaningless.

// frontmatterValue returns the value of the scalar `key` in content's YAML
// frontmatter block, or "" when there is no block, the block is never closed,
// or the key is absent.
func frontmatterValue(content []byte, key string) string {
	for _, line := range frontmatterLines(content) {
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != key {
			continue
		}
		return strings.Clone(strings.TrimSpace(value))
	}
	return ""
}

// frontmatterLines returns the lines between the first two lines that are
// exactly `---`, or nil when there is no such pair.
func frontmatterLines(content []byte) []string {
	block := frontmatterBlock(content)
	if block == nil {
		return nil
	}
	return strings.Split(strings.ReplaceAll(string(block), "\r\n", "\n"), "\n")
}

// frontmatterBlock returns the bytes between the first two lines that are
// exactly `---`, or nil when there is no such pair. It returns a sub-slice of
// content and never copies it.
func frontmatterBlock(content []byte) []byte {
	start := -1
	for pos := 0; pos < len(content); {
		line, next := contentLine(content, pos)
		if isFrontmatterDelimiter(line) {
			if start >= 0 {
				return content[start:pos]
			}
			start = next
		}
		pos = next
	}
	return nil
}

// contentLine returns the line beginning at pos and the offset of the line that
// follows it, with any trailing carriage return trimmed.
func contentLine(content []byte, pos int) ([]byte, int) {
	rest := content[pos:]
	if i := indexNewline(rest); i >= 0 {
		return trimCarriageReturn(rest[:i]), pos + i + 1
	}
	return trimCarriageReturn(rest), len(content)
}

// indexNewline returns the offset of the first '\n' in b, or -1.
func indexNewline(b []byte) int {
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			return i
		}
	}
	return -1
}

// trimCarriageReturn drops one trailing '\r', the CRLF line ending.
func trimCarriageReturn(b []byte) []byte {
	if len(b) > 0 && b[len(b)-1] == '\r' {
		return b[:len(b)-1]
	}
	return b
}

// isFrontmatterDelimiter reports whether line is exactly the `---` fence.
func isFrontmatterDelimiter(line []byte) bool {
	return len(line) == 3 && line[0] == '-' && line[1] == '-' && line[2] == '-'
}

// frontmatterList returns the entries of the list `key` in content's YAML
// frontmatter block, or nil when there is no block, the key is absent, or the
// key line carries the inline empty form `[]`.
//
//nolint:unparam // key mirrors frontmatterValue's shape; one key is passed today
func frontmatterList(content []byte, key string) []string {
	var entries []string
	inList := false
	for _, line := range frontmatterLines(content) {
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
		entries = append(entries, strings.Clone(trimmed))
	}
	return entries
}

// frontmatterMetricsSessionIDs returns the session_id of every entry in the
// `metrics_sessions` list, in order.
func frontmatterMetricsSessionIDs(content []byte) []string {
	var ids []string
	inList := false
	for _, line := range frontmatterLines(content) {
		if !inList {
			name, value, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(name) != metricsSessionKey {
				continue
			}
			if strings.TrimSpace(value) == "[]" {
				return nil
			}
			inList = true
			continue
		}
		if !lineContinuesList(line) {
			break
		}
		if id, ok := metricsSessionIDFromLine(line); ok {
			ids = append(ids, strings.Clone(id))
		}
	}
	return ids
}

// lineContinuesList reports whether a frontmatter line still belongs to the list
// above it: a blank line, a `-` item, or an indented continuation of one.
func lineContinuesList(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	return strings.HasPrefix(trimmed, "-") ||
		strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
}

// metricsSessionIDFromLine returns the session id on one `metrics_sessions` list
// line, or ok false for a line that carries another field (`started_at`) or none.
func metricsSessionIDFromLine(line string) (string, bool) {
	name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
	if !ok {
		return "", false
	}
	name = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "-"))
	if name != metricsSessionIDKey {
		return "", false
	}
	id := normalizeSessionID(value)
	return id, id != ""
}

// goalSectionTitles returns the titles listed under the `## Goals` heading of a
// topic page, as bare wikilinks (`- [[Title]]`).
//
// The section runs from the line after that heading to the next line whose
// trimmed form starts with `#`, or to the end of the file; only lines inside it
// whose trimmed form starts with `-` contribute an entry.
func goalSectionTitles(content []byte) []string {
	var titles []string
	inSection := false
	lines := strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inSection {
			if trimmed == topicGoalsHeading {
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
		title, ok := wikilinkTitle(trimmed)
		if !ok {
			continue
		}
		titles = append(titles, title)
	}
	return titles
}
