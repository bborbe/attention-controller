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

	"github.com/bborbe/run"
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
	// goalsOK and topicsOK report whether that list has ever been loaded. They
	// are per-list on purpose: one shared flag made a goals failure report the
	// topics as unreadable too, so a topic manager resolved no subject whenever
	// the goal list happened to miss — the asymmetry that let goal cards keep
	// routing while topic cards fell to the fleet (measured 2026-12-13).
	goalsOK  bool
	topicsOK bool
	// refreshRunner runs the background read. It is `run.BackgroundRunner` rather
	// than a bare `go` statement because that primitive already carries the
	// single-flight rule this needs — a burst of callers observing the same lapsed
	// TTL starts one refresh, not one each — and because a raw goroutine outside a
	// main entry point is barred by `go-concurrency/no-raw-go-func`.
	refreshRunner run.FuncRunner
	// lastErr is the failure of the most recent refresh attempt, or nil when the
	// last attempt succeeded. It is what Stale() reports.
	lastErr error
}

// NewPages returns a snapshot reader over client.
func NewPages(client Client) *Pages {
	return &Pages{client: client, ttl: pagesTTL, refreshRunner: newRefreshRunner()}
}

// NewPagesWithTTL returns a snapshot reader over client with an explicit
// freshness window.
//
// ⚠️ It exists for the specs, which must drive a refresh without sleeping for
// the production TTL, and for any caller whose freshness bound genuinely differs
// from the board's.
func NewPagesWithTTL(client Client, ttl time.Duration) *Pages {
	return &Pages{client: client, ttl: ttl, refreshRunner: newRefreshRunner()}
}

// newRefreshRunner returns the background runner a Pages uses for its reads.
//
// ⚠️ It is built on a background context, not the caller's: a caller returns as
// soon as it is served, so its cancellation would abort the very read the
// snapshot is refreshing for. The HTTP client's own bound is what limits it.
func newRefreshRunner() run.FuncRunner {
	return run.NewBackgroundRunner(context.Background())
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
// lapsed, and reports for each list whether it has ever been loaded.
//
// ⚠️ The refresh runs in the BACKGROUND once a snapshot exists, and that is
// load-bearing rather than an optimisation. These reads are slow — measured
// 2026-12-13 against the live vault-api, `/api/v1/topics` took 3–22 s and
// `/api/v1/goals` 0.04–4 s — while every caller is on a render or delivery path.
// Holding the lock across them, as this did, put a full read behind every board
// row; raising the timeout to cover the real latency would have made that worse,
// not better. A caller that already has a snapshot is served it immediately and
// the read happens behind it.
//
// ⚠️ The FIRST read is still synchronous, but on a SHORT bound: there is nothing
// to serve, so the request must pay something, and an empty answer would read as
// "the vault has no goals". What it must not do is pay the full page-list bound —
// measured 2026-12-13, letting the cold read use it stalled the board until the
// e2e suite's 10 s expectations failed. It gives up after `coldReadTimeout`, the
// snapshot stays empty, and the background refresh the next call starts fills it
// in with the full bound.
func (p *Pages) snapshot(ctx context.Context) ([]GoalItem, []TopicItem, bool, bool) {
	if p == nil || p.client == nil {
		return nil, nil, false, false
	}
	p.mu.Lock()
	cold := p.loadedAt.IsZero()
	p.mu.Unlock()
	if cold {
		coldCtx, cancel := context.WithTimeout(ctx, coldReadTimeout)
		p.refresh(coldCtx)
		cancel()
	}
	p.mu.Lock()
	goals, topics := p.goals, p.topics
	goalsOK, topicsOK := p.goalsOK, p.topicsOK
	start := !cold && time.Since(p.loadedAt) >= p.ttl
	p.mu.Unlock()
	if start {
		// The runner skips a call while one is already in flight, so this is the
		// single-flight guard and needs no flag of its own.
		_ = p.refreshRunner.Run(func(ctx context.Context) error {
			p.refresh(ctx)
			return nil
		})
	}
	return goals, topics, goalsOK, topicsOK
}

// refresh re-reads both lists and installs whichever succeeded.
//
// ⚠️ The two lists are independent. A goals failure must not discard the topics
// that were read, nor mark them unknown: the callers resolve a session through
// either, and a shared error made a topic manager look unowned whenever the goal
// list missed.
func (p *Pages) refresh(ctx context.Context) {
	goals, goalsErr := p.client.ListGoals(ctx)
	topics, topicsErr := p.client.ListTopics(ctx)

	p.mu.Lock()
	defer p.mu.Unlock()
	// The attempt clock advances whatever the outcome: a permanently failing read
	// must retry once per window, not once per caller.
	p.loadedAt = time.Now()
	if goalsErr == nil {
		p.goals = goals
		p.goalsOK = true
	}
	if topicsErr == nil {
		p.topics = topics
		p.topicsOK = true
	}
	switch {
	case goalsErr != nil:
		glog.V(2).Infof("vault pages: list goals failed: %v", goalsErr)
		p.lastErr = goalsErr
	case topicsErr != nil:
		glog.V(2).Infof("vault pages: list topics failed: %v", topicsErr)
		p.lastErr = topicsErr
	default:
		p.lastErr = nil
	}
}

// Goals returns every goal page, and whether one has ever been loaded.
func (p *Pages) Goals(ctx context.Context) ([]GoalItem, bool) {
	goals, _, ok, _ := p.snapshot(ctx)
	return goals, ok
}

// Topics returns every topic page, and whether one has ever been loaded.
func (p *Pages) Topics(ctx context.Context) ([]TopicItem, bool) {
	_, topics, _, ok := p.snapshot(ctx)
	return topics, ok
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
