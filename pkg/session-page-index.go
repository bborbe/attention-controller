// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"slices"
	"strings"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// sessionPageIndex maps a manager session to the goal or topic page whose
// `claude_session_id` frontmatter names it.
//
// ⚠️ It exists because the task index answers only half the question. A worker
// session is anchored to a task file, and the task file carries the `goals:`
// list the card's goal and topic are derived from. A MANAGER session anchors no
// task at all — it is stamped on a goal or topic page instead — so the task
// lookup misses and the card renders no vault link whatsoever. Measured on the
// live board 2026-12-09: 0 of 12 manager rows carried any link while 6 of 7
// worker rows did.
//
// ⚠️ It is built ONCE per board read, never per item. The goal scope resolves one
// session at a time for a routing decision; this is a provenance lookup made once
// per card, and doing it per card would be one list call per row.
//
// ⚠️ It is deliberately STRICTER than the goal scope's own resolution. That one
// resolves a routing tier, where picking one of several claims fails open — the
// fleet manager picks the card up. A rendered link has no such fallback: a
// guessed goal is a WRONG link, which the board's own rule forbids ("an
// unresolvable value is absent, never a stand-in"). So a session claimed by two
// pages resolves nothing here.
type SessionPageIndex struct {
	goals  map[string][]string
	topics map[string][]string
}

// NewSessionPageIndex reads both page kinds from vault-api and records every
// non-empty `claude_session_id` stamp against the page that carries it.
//
// A vault-api that cannot answer yields no claims — the same degradation the
// provenance resolver already applies to its other vault reads: a card loses a
// link, and nothing invents one.
func NewSessionPageIndex(ctx context.Context, pages *vaultapi.Pages) *SessionPageIndex {
	index := &SessionPageIndex{
		goals:  map[string][]string{},
		topics: map[string][]string{},
	}
	if pages == nil {
		return index
	}
	goals, _ := pages.Goals(ctx)
	for _, goal := range goals {
		index.collect(goal.ClaudeSessionID, goal.Title, index.goals)
	}
	topics, _ := pages.Topics(ctx)
	for _, topic := range topics {
		index.collect(topic.ClaudeSessionID, topic.Title, index.topics)
	}
	// Sorted so the slice a session accumulates is deterministic: `Lookup`
	// resolves nothing when a session has two claims, and a caller that reads the
	// slice directly must not see the list order vault-api happened to return.
	for _, titles := range index.goals {
		slices.Sort(titles)
	}
	for _, titles := range index.topics {
		slices.Sort(titles)
	}
	return index
}

// collect appends one page title to into[session] when the page carries a stamp.
//
// ⚠️ The stamp is normalised through the same rule the page reader uses, never
// compared raw: the vault writes both `claude_session_id: abc` and
// `claude_session_id: "abc"`, and a raw comparison under-fires on the quoted
// form — silently, because an unmatched stamp reads as "this page names no
// session".
func (i *SessionPageIndex) collect(session, title string, into map[string][]string) {
	session = strings.Trim(strings.TrimSpace(session), `"'`)
	if session == "" || title == "" {
		return
	}
	into[session] = append(into[session], title)
}

// Lookup returns the goal or topic page stamped with sessionID, and reports
// whether exactly one page claims it.
//
// Exactly one claim in total wins. Two goals, two topics, or one of each all
// resolve nothing: the session cannot be said to manage a single page, and a
// link is a claim about which body of work the card belongs to.
func (i *SessionPageIndex) Lookup(sessionID string) (goal string, topic string, ok bool) {
	if i == nil || sessionID == "" {
		return "", "", false
	}
	goals := i.goals[sessionID]
	topics := i.topics[sessionID]
	if len(goals)+len(topics) != 1 {
		return "", "", false
	}
	if len(goals) == 1 {
		return goals[0], "", true
	}
	return "", topics[0], true
}

// LookupPaths is Lookup with the vault-relative paths the board renders links
// from. Both halves are empty when nothing resolved — an unresolvable value is
// absent, never a stand-in.
//
// ⚠️ The path is composed from the configured folder constants rather than taken
// from the item's own `path` field, because the caller renders a link the vault
// itself resolves; a page vault-api reports under a different folder would then
// produce a link the vault cannot open. The title is the identity both sides
// agree on.
func (i *SessionPageIndex) LookupPaths(
	sessionID string,
) (goalName, goalPath, topicName, topicPath string) {
	goal, topic, ok := i.Lookup(sessionID)
	if !ok {
		return "", "", "", ""
	}
	if goal != "" {
		return goal, goalDirName + "/" + goal + ".md", "", ""
	}
	return "", "", topic, topicDirName + "/" + topic + ".md"
}
