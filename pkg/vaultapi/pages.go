// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
)

// pagesTTL is how long a goal/topic snapshot is served before it is re-fetched.
//
// ⚠️ It is a TTL, not a file-mtime key, and that is the deliberate trade: the
// readers it replaces keyed their cache on each page's (mtime, size) because the
// bytes were on the local disk. There are no bytes here — vault-api owns the
// pages and its index has its own age (`index_age_seconds`) — so the only thing
// this layer can bound is how stale its own view may be.
//
// ⚠️ Five seconds is chosen against the callers, not picked freely: the board
// renders per request and resolves one page per card, so a longer TTL would show
// a manager's new goal stamp late on every card; a shorter one would put one
// list call behind every row. It must stay at or under the sweep tick, which the
// board's own freshness criterion pins.
const pagesTTL = 5 * time.Second

// Pages is a short-lived snapshot of the vault's goal and topic pages, with the
// lookups the controller needs from them.
//
// ⚠️ It replaces the on-disk page readers, so its answers keep their fail-open
// shape: a vault-api that cannot answer yields an error and the caller keeps its
// own fallback, rather than an empty set that reads like "the vault has no
// goals".
type Pages struct {
	client Client
	ttl    time.Duration

	mu       sync.Mutex
	loadedAt time.Time
	goals    []GoalItem
	topics   []TopicItem
	// lastErr is the failure of the most recent refresh attempt, or nil when the
	// last attempt succeeded. It is what Stale() reports.
	lastErr error

	// bodyGoals maps a goal title to the topic whose `## Goals` body lists it,
	// and bodyGoalsAt is when that index was built. It is the reverse index for
	// the declaration the topic list cannot carry: vault-api projects a topic's
	// frontmatter `goals:` and never its body, so a topic that groups its goals
	// under `### Lever A` exposes none of them.
	bodyGoals   map[string]string
	bodyGoalsAt time.Time
	// goalTopics and goalTopicsAt cache the topic each goal page names in its own
	// `topics:` frontmatter, keyed by goal title. A goal with no `topics:` caches
	// the empty string, so a page is read once per declarationTTL rather than on
	// every escalation.
	goalTopics   map[string]string
	goalTopicsAt map[string]time.Time
}

// declarationTTL bounds how stale the two declaration indexes may be.
//
// ⚠️ Longer than pagesTTL on purpose. The list snapshot is cheap and the board
// reads it per request, so it must follow a stamp within seconds. These indexes
// are built from whole page bodies — a topic page runs to hundreds of kilobytes —
// so a per-request rebuild would cost more than the routing it fixes. A goal
// gaining or losing its `topics:` declaration is a hand edit, not a hot path.
const declarationTTL = time.Minute

// bodySweepBudget is the total time one `## Goals` body sweep may take.
//
// ⚠️ It exists because the per-request timeout alone does not bound the sweep:
// `requestTimeout` is 5 s and the sweep reads every topic page, so 29 topics
// would stall the escalation path for up to ~145 s on a slow vault-api. The
// budget is the ceiling that matters — a sweep that cannot finish in it yields
// no index this pass, which fails open instead of delaying the routing.
const bodySweepBudget = 5 * time.Second

// NewPages returns a snapshot reader over client.
func NewPages(client Client) *Pages {
	return &Pages{client: client, ttl: pagesTTL}
}

// Stale reports whether the most recent refresh attempt failed, so callers can
// mark what they render as derived from an older view.
//
// ⚠️ It is the degraded-state signal, NOT a failure signal: the snapshot keeps
// serving its previous contents, so a stale snapshot is a correct answer that is
// merely older. Nothing restarts on it — the vault-denial watch deliberately
// does not listen here (see `deniedHandlerOption`'s note), because a vault-api
// outage must not become a restart loop.
func (p *Pages) Stale() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastErr != nil
}

// snapshot returns the cached goals and topics, refreshing them when the TTL has
// lapsed.
//
// ⚠️ A failed refresh keeps the previous snapshot and reports the error: the
// callers all fail open, and discarding a good snapshot because one poll missed
// would blank every goal link on the board for a transient outage.
func (p *Pages) snapshot(ctx context.Context) ([]GoalItem, []TopicItem, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client == nil {
		return nil, nil, nil
	}
	if !p.loadedAt.IsZero() && time.Since(p.loadedAt) < p.ttl {
		return p.goals, p.topics, nil
	}
	goals, err := p.client.ListGoals(ctx)
	if err != nil {
		glog.V(2).Infof("vault pages: list goals failed: %v", err)
		p.lastErr = err
		return p.goals, p.topics, err
	}
	topics, err := p.client.ListTopics(ctx)
	if err != nil {
		glog.V(2).Infof("vault pages: list topics failed: %v", err)
		p.lastErr = err
		return p.goals, p.topics, err
	}
	p.lastErr = nil
	p.goals = goals
	p.topics = topics
	p.loadedAt = time.Now()
	return p.goals, p.topics, nil
}

// Goals returns every goal page, and whether the snapshot is current.
func (p *Pages) Goals(ctx context.Context) ([]GoalItem, bool) {
	goals, _, err := p.snapshot(ctx)
	return goals, err == nil
}

// Topics returns every topic page, and whether the snapshot is current.
func (p *Pages) Topics(ctx context.Context) ([]TopicItem, bool) {
	_, topics, err := p.snapshot(ctx)
	return topics, err == nil
}

// GoalByTitle returns the goal page with this title.
func (p *Pages) GoalByTitle(ctx context.Context, title string) (GoalItem, bool) {
	if title == "" {
		return GoalItem{}, false
	}
	goals, _ := p.Goals(ctx)
	for _, goal := range goals {
		if goal.Title == title {
			return goal, true
		}
	}
	return GoalItem{}, false
}

// TopicByTitle returns the topic page with this title.
func (p *Pages) TopicByTitle(ctx context.Context, title string) (TopicItem, bool) {
	if title == "" {
		return TopicItem{}, false
	}
	topics, _ := p.Topics(ctx)
	for _, topic := range topics {
		if topic.Title == title {
			return topic, true
		}
	}
	return TopicItem{}, false
}

// GoalBySession returns the goal page stamped with session, and whether the
// snapshot could be read at all.
//
// ⚠️ Several pages may carry the same stamp. The first in title order wins, which
// is deterministic rather than meaningful — the vault writes one stamp per goal
// manager — and it must not depend on the order vault-api happened to return.
func (p *Pages) GoalBySession(ctx context.Context, session string) (GoalItem, bool) {
	if session == "" {
		return GoalItem{}, false
	}
	goals, _ := p.Goals(ctx)
	candidates := make([]GoalItem, 0, 1)
	for _, goal := range goals {
		if normaliseSession(goal.ClaudeSessionID) == session {
			candidates = append(candidates, goal)
		}
	}
	if len(candidates) == 0 {
		return GoalItem{}, false
	}
	slices.SortFunc(
		candidates,
		func(a, b GoalItem) int { return strings.Compare(a.Title, b.Title) },
	)
	return candidates[0], true
}

// TopicBySession returns the topic page stamped with session.
func (p *Pages) TopicBySession(ctx context.Context, session string) (TopicItem, bool) {
	if session == "" {
		return TopicItem{}, false
	}
	topics, _ := p.Topics(ctx)
	candidates := make([]TopicItem, 0, 1)
	for _, topic := range topics {
		if normaliseSession(topic.ClaudeSessionID) == session {
			candidates = append(candidates, topic)
		}
	}
	if len(candidates) == 0 {
		return TopicItem{}, false
	}
	slices.SortFunc(candidates, func(a, b TopicItem) int {
		return strings.Compare(a.Title, b.Title)
	})
	return candidates[0], true
}

// TopicOfGoal returns the topic page that declares goal, in the order the three
// declaration forms are authoritative.
//
// A goal is "declared under a topic" when any one of these holds, and the first
// match wins:
//
//  1. The topic page's own frontmatter `goals:` list — what vault-api projects as
//     TopicItem.Goals. This is the only form the topic list carries, so it costs
//     nothing to check and is checked first.
//  2. The topic page's `## Goals` body, including bullets under a `###`
//     sub-heading. vault-api never projects the body, so this needs a page read;
//     the resulting index is cached for declarationTTL and built once for every
//     topic rather than once per goal.
//  3. The goal page's own `topics:` frontmatter. This is the one form that lives
//     on the goal rather than the topic, so it is read per unresolved goal (one
//     page read, cached — including the negative answer).
//
// ⚠️ The order is load-bearing, not cosmetic. Form 1 is free, form 2 costs one
// bounded sweep, and form 3 costs one read per goal; putting them the other way
// round would pay the expensive read first for the 318 goals the body already
// answers. Measured 2026-12-13 in this vault: 318 goals are listed in some
// topic's `## Goals` body, 128 carry `topics:`, and 16 declare their topic only
// in frontmatter.
//
// ⚠️ A failed page read is not a negative answer: the index records only what it
// read, so a vault-api outage leaves the goal unresolved (fail open, the caller
// keeps its own fallback) rather than caching "no topic" for a minute.
func (p *Pages) TopicOfGoal(ctx context.Context, goal string) (TopicItem, bool) {
	if goal == "" {
		return TopicItem{}, false
	}
	topics, _ := p.Topics(ctx)
	for _, topic := range topics {
		if slices.Contains(topic.Goals, goal) {
			return topic, true
		}
	}
	if title, ok := p.topicFromGoalSection(ctx, topics, goal); ok {
		if topic, found := topicByTitle(topics, title); found {
			return topic, true
		}
	}
	if title, ok := p.topicFromGoalPage(ctx, goal); ok {
		if topic, found := topicByTitle(topics, title); found {
			return topic, true
		}
	}
	return TopicItem{}, false
}

// topicByTitle returns the topic page with this title.
func topicByTitle(topics []TopicItem, title string) (TopicItem, bool) {
	for _, topic := range topics {
		if topic.Title == title {
			return topic, true
		}
	}
	return TopicItem{}, false
}

// topicFromGoalSection answers form 2: the topic whose `## Goals` body lists goal.
//
// ⚠️ The sweep is over topics, not goals, and it is cached — 29 page reads build
// the whole index. Doing it per goal would be 29 reads per unresolved card, the
// defect this task exists to avoid rather than trade for.
func (p *Pages) topicFromGoalSection(
	ctx context.Context,
	topics []TopicItem,
	goal string,
) (string, bool) {
	if p == nil || p.client == nil {
		return "", false
	}
	p.mu.Lock()
	if !p.bodyGoalsAt.IsZero() && time.Since(p.bodyGoalsAt) < declarationTTL {
		title, ok := p.bodyGoals[goal]
		p.mu.Unlock()
		return title, ok
	}
	p.mu.Unlock()

	// ⚠️ The sweep carries its own total budget, not just the client's per-request
	// one. `requestTimeout` is 5 s, so an un-budgeted sweep over 29 topics would
	// block this caller for up to ~145 s whenever vault-api is slow — and this is
	// the escalation path, where a stall delays the very routing it is fixing.
	// A blown budget degrades to "index not built this pass", never to a stall.
	sweepCtx, cancel := context.WithTimeout(ctx, bodySweepBudget)
	defer cancel()

	index := make(map[string]string, len(topics))
	read := 0
	for _, topic := range topics {
		if err := sweepCtx.Err(); err != nil {
			glog.V(2).Infof("vault pages: topic body sweep stopped early: %v", err)
			break
		}
		page, err := p.client.GetPage(sweepCtx, topic.Path)
		if err != nil {
			glog.V(2).Infof("vault pages: read topic page %s failed: %v", topic.Path, err)
			continue
		}
		read++
		for _, title := range goalSectionTitles(page.Content) {
			if _, seen := index[title]; !seen {
				index[title] = topic.Title
			}
		}
	}
	if read == 0 {
		// Nothing was readable: leave the previous index in place rather than
		// caching an empty one, which would read as "no topic lists any goal".
		return "", false
	}
	// ⚠️ Cache only a COMPLETE sweep. A partial index cached for a minute would
	// silently un-resolve every goal living in a topic this pass could not read,
	// which is the defect this change fixes arriving through the back door. A
	// partial answer is still returned, uncached, so the caller gets what is known.
	if read == len(topics) {
		p.mu.Lock()
		p.bodyGoals = index
		p.bodyGoalsAt = time.Now()
		p.mu.Unlock()
	}
	title, ok := index[goal]
	return title, ok
}

// topicFromGoalPage answers form 3: the topic named by the goal page's own
// `topics:` frontmatter.
//
// ⚠️ The negative answer is cached too. 342 of this vault's 470 goals carry no
// `topics:`, so without caching the miss every escalation for one of them would
// re-read its page — the same per-card cost, just hidden behind a different
// branch.
func (p *Pages) topicFromGoalPage(ctx context.Context, goal string) (string, bool) {
	if p == nil || p.client == nil {
		return "", false
	}
	p.mu.Lock()
	if at, ok := p.goalTopicsAt[goal]; ok && time.Since(at) < declarationTTL {
		title := p.goalTopics[goal]
		p.mu.Unlock()
		return title, title != ""
	}
	p.mu.Unlock()

	path := p.goalPath(ctx, goal)
	if path == "" {
		return "", false
	}
	page, err := p.client.GetPage(ctx, path)
	if err != nil {
		glog.V(2).Infof("vault pages: read goal page %s failed: %v", path, err)
		return "", false
	}
	title := ""
	if topics := frontmatterTopics(page.Content); len(topics) > 0 {
		title = topics[0]
	}
	p.mu.Lock()
	if p.goalTopics == nil {
		p.goalTopics = map[string]string{}
	}
	if p.goalTopicsAt == nil {
		p.goalTopicsAt = map[string]time.Time{}
	}
	p.goalTopics[goal] = title
	p.goalTopicsAt[goal] = time.Now()
	p.mu.Unlock()
	return title, title != ""
}

// goalPath returns the vault-relative path of the goal page with this title.
//
// ⚠️ Taken from the goal list, never assembled from the title: the goals
// directory is a vault-api setting (`GOALS_DIR`, default "24 Goals") and a title
// may contain a slash, which would turn a constructed path into a different
// page.
func (p *Pages) goalPath(ctx context.Context, goal string) string {
	goals, _ := p.Goals(ctx)
	for _, item := range goals {
		if item.Title == goal {
			return item.Path
		}
	}
	return ""
}

// goalSectionTitles returns the `[[goal]]` titles listed under a page's
// `## Goals` heading.
//
// The section runs from the line after the heading to the next `#` or `##`
// heading. ⚠️ A `###` sub-heading does NOT end it: topics routinely group their
// goals under `### Lever A` / `### Lever B`, and a reader that stops at the first
// `###` sees only the ungrouped minority — measured 2026-12-13, the goal this
// task was filed for sits under `### Lever A` in
// `23 Topics/Development Pipeline Throughput.md`.
func goalSectionTitles(content string) []string {
	var titles []string
	inSection := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			level := headingLevel(trimmed)
			if inSection && level <= 2 {
				break
			}
			if level == 2 && strings.TrimSpace(strings.TrimPrefix(trimmed, "##")) == "Goals" {
				inSection = true
			}
			continue
		}
		if !inSection || !strings.HasPrefix(trimmed, "-") {
			continue
		}
		if title := wikilinkTitle(trimmed); title != "" {
			titles = append(titles, title)
		}
	}
	return titles
}

// frontmatterTopics returns the `[[topic]]` titles in a page's frontmatter
// `topics:` key, accepting both the block-list and the inline-list form.
func frontmatterTopics(content string) []string {
	var titles []string
	inTopics := false
	for _, line := range frontmatterLines(content) {
		trimmed := strings.TrimSpace(line)
		switch {
		case !isIndented(line) && !strings.HasPrefix(trimmed, "-"):
			inTopics = strings.HasPrefix(trimmed, "topics:")
			if !inTopics {
				continue
			}
			// An inline list ends the key on its own line: `topics: ['[[X]]']`.
			if rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "topics:")); rest != "" {
				titles = append(titles, wikilinkTitles(rest)...)
				inTopics = false
			}
		case inTopics && strings.HasPrefix(trimmed, "-"):
			if title := wikilinkTitle(trimmed); title != "" {
				titles = append(titles, title)
			}
		}
	}
	return titles
}

// frontmatterLines returns the lines between a page's first two `---` fences, or
// nil when the page carries no frontmatter block.
func frontmatterLines(content string) []string {
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return nil
	}
	for i, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			return lines[1 : i+1]
		}
	}
	return nil
}

// isIndented reports whether a line starts with whitespace, which is how a
// frontmatter list item is told from a top-level key.
func isIndented(line string) bool {
	return strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
}

// headingLevel counts the leading `#` of an ATX heading.
func headingLevel(trimmed string) int {
	level := 0
	for _, r := range trimmed {
		if r != '#' {
			break
		}
		level++
	}
	return level
}

// wikilinkTitle returns the first `[[target]]` in s, without its alias.
func wikilinkTitle(s string) string {
	titles := wikilinkTitles(s)
	if len(titles) == 0 {
		return ""
	}
	return titles[0]
}

// wikilinkTitles returns every `[[target]]` in s, without aliases.
func wikilinkTitles(s string) []string {
	var titles []string
	for {
		start := strings.Index(s, "[[")
		if start < 0 {
			return titles
		}
		s = s[start+2:]
		end := strings.Index(s, "]]")
		if end < 0 {
			return titles
		}
		target := s[:end]
		s = s[end+2:]
		if pipe := strings.Index(target, "|"); pipe >= 0 {
			target = target[:pipe]
		}
		if target = strings.TrimSpace(target); target != "" {
			titles = append(titles, target)
		}
	}
}

// GoalTitles returns the titles of every goal page.
func (p *Pages) GoalTitles(ctx context.Context) map[string]struct{} {
	goals, _ := p.Goals(ctx)
	titles := make(map[string]struct{}, len(goals))
	for _, goal := range goals {
		titles[goal.Title] = struct{}{}
	}
	return titles
}

// normaliseSession strips the quoting the vault writes around a
// `claude_session_id` value.
//
// ⚠️ The comparison is normalised on both sides, never raw: the vault writes both
// `claude_session_id: abc` and `claude_session_id: "abc"`, and a raw comparison
// under-fires on the quoted form — silently, because an unmatched stamp reads as
// "this manager has no goal" rather than as an error.
func normaliseSession(value string) string {
	return strings.Trim(strings.TrimSpace(value), `"'`)
}
