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
}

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

// TopicOfGoal returns the topic page that declares goal under its `## Goals`
// heading.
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
	return TopicItem{}, false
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
