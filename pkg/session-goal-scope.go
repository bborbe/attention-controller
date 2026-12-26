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

// GoalScope answers one question the spawn edge cannot: does this session's work
// belong to a goal other than the one the manager serves?
//
// The spawn edge answers "who opened this" from LIVE stores, and every hop of it
// fails open, so the answer for one gate depended on the health of a manager that
// had nothing to do with it. Measured 2026-10-29: goal manager `49b471f1` was
// handed five gates raised by five sessions in four other goals in one afternoon.
// The vault answers "whose work is this" instead, and the stamps outlive the
// manager that wrote them.
//
// ⚠️ **It is a SECOND, INDEPENDENT input, never a replacement for the spawn
// edge.** The caller keeps the spawn edge's answer for every case this cannot
// resolve.
type GoalScope interface {
	// Foreign reports the goal that owns session when that goal is not the one
	// managerSession serves.
	//
	// ok is false when the question cannot be answered at all — an unconfigured
	// or unreadable vault, a manager session stamped on no goal page, a session
	// that anchors no task, or a task that declares no goal. ⚠️ **Every one of
	// those keeps the gate**: an unresolvable owner is not a reason to silence
	// it, which is the fail-open direction every other hop takes.
	Foreign(managerSession, session string) (goal string, foreign bool, ok bool)

	// SessionResolved reports whether the task index knows this session at all.
	//
	// ⚠️ This is the fact that separates the cron class from every other
	// `ok=false`. `Foreign` answers `ok=false` for a session with no task AND for
	// a real task that declares no goal; only the FIRST is unowned. Routing the
	// second to the Fleet Manager would drop a genuine task's card for the very
	// manager that owns it.
	SessionResolved(session string) bool

	// GoalOwner returns the manager session that serves the goal the session's
	// work belongs to, or ok=false when it cannot be resolved (no task, a task
	// with no goal, or a goal page with no stamp). It lets the Fleet Manager
	// fallback fire when the goal's own manager is not live: without it a spawner
	// that is foreign to the item's goal drops the card and the dead goal owner
	// never keeps it, so the card reaches no manager (the C2 no-live-manager class).
	GoalOwner(session string) (managerSession string, ok bool)

	// Subject returns the goal the session's work belongs to and that goal's
	// declaring topic — the manager-agnostic identity a target is computed from.
	// It is the reverse question to Foreign's: not "is this MINE", but "whose is
	// it at all", so no manager parameter is needed.
	//
	// Exactly one of goal and topic is non-empty when ok is true: a task-anchored
	// session resolves its goal (and the topic page that declares it), and a
	// manager session — which anchors no task — resolves from the page it is
	// stamped on, a goal page or a topic page.
	//
	// ⚠️ ok=false is the fail-open answer, not an error: no vault, an unreadable
	// vault, a session that anchors no task, a task that declares no goal, and a
	// session stamped on no page all mean "this session's subject cannot be
	// resolved here", and every caller keeps walking its own fallback chain.
	Subject(session string) (goal, topic string, ok bool)

	// TopicOf returns the topic page that declares goal, or ok=false when no
	// topic declares it. It is the reverse of the topic rung Subject returns:
	// here the goal is known and its declaring topic is what the escalation
	// chain needs to climb one tier.
	//
	// "Declared under a topic" means any one of: the topic page's frontmatter
	// `goals:` list names the goal, the topic page's `## Goals` body lists it
	// (including under a `###` sub-heading), or the goal page's own `topics:`
	// frontmatter names the topic. Pages.TopicOfGoal owns the order and the
	// reasoning; this interface states the contract so a reader does not have to
	// reverse-engineer it from the parser.
	TopicOf(goal string) (topic string, ok bool)
}

// TopicOwner is the OPTIONAL extension of GoalScope that names the manager
// session stamped on a topic page.
//
// ⚠️ It is a separate, optional interface rather than a GoalScope method for
// the same reason `TierManager` is: adding a method to GoalScope would break
// every existing fake for a fact most of them never need. A caller that needs
// it type-asserts and treats a missing implementation as "cannot resolve".
type TopicOwner interface {
	// TopicOwner returns the session stamped on the topic page titled topic.
	// ok is false when the topics cannot be read at all or no page is titled
	// topic; a page read with no stamp returns ("", true).
	TopicOwner(topic string) (managerSession string, ok bool)
}

// NewGoalScope returns a GoalScope reading vaultDir's goal and task pages.
//
// ⚠️ The goal pages' stamps come from the shared page-stamp cache, keyed on each
// file's (mtime, size), so a page is re-read only when its bytes changed — never
// on a TTL. A TTL would go stale exactly when a new manager opens, the moment
// the answer matters most; an mtime key cannot, because stamping the page moves
// its mtime. Measured 2026-12-10 on v0.137.1: the per-call re-read made
// `goalOf` 1.31 GB of `alloc_space` in one profiling window.
func NewGoalScope(
	ctx context.Context,
	pages *vaultapi.Pages,
	tasks TaskIndex,
	opts ...GoalScopeOption,
) GoalScope {
	s := &goalScope{ctx: ctx, pages: pages, tasks: tasks}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// GoalScopeOption configures a goalScope at construction.
//
// ⚠️ **It is an option on the concrete type, never a decorator.** A wrapper that
// implemented only GoalScope would make the `TierManager` assertion in
// `pkg/owner-tier.go` fail silently and NextTier would stop lifting — the
// 2026-12-06T23:29:12Z incident, where a goal manager's own card was left on a
// tier nobody answers.
type GoalScopeOption func(*goalScope)

// WithDeniedHandler is GONE: the hook now lives on `vaultapi.Pages`
// (`vaultapi.WithPagesErrorHandler`), because that is where the vault reads
// happen. It is not kept as a no-op — a no-op option would silently disarm the
// vault-denial watch on any caller that still passed it.

type goalScope struct {
	// ctx is held because the GoalScope interface takes none: its callers ask
	// "whose work is this" synchronously, mid-render, and threading a context
	// through every one of them would change an interface used in two dozen
	// specs for no behavioural gain. The scope is built once per process with
	// the process's own context, which is what the reads below run under.
	ctx   context.Context
	pages *vaultapi.Pages
	tasks TaskIndex
}

// Foreign implements GoalScope.
func (s *goalScope) Foreign(managerSession, session string) (string, bool, bool) {
	if s.pages == nil || managerSession == "" || session == "" || s.tasks == nil {
		return "", false, false
	}
	managerGoals := s.goalsOf(managerSession)
	if len(managerGoals) == 0 {
		// An operator-started manager writes no task row, so a page stamp is the
		// only place it is identified — and an unreadable or unstamped vault leaves
		// the scope unresolved rather than empty. Excluding on that would be a
		// fleet-wide silence produced by a missing page.
		return "", false, false
	}
	task, ok := s.tasks.Lookup(session)
	if !ok {
		// The producer is not a task-anchored worker — it may be a MANAGER, and a
		// manager raises cards too. Measured 2026-11-24: topic manager `05238d74`
		// produced two cards that reached goal managers `146c4ab0` and `9eef5c06`,
		// neither goal declared by its topic. `tasks.Lookup` missed, `Foreign`
		// answered ok=false, and `keeps()` failed open to EVERY manager.
		//
		// Its subject is stamped on its own page, so resolve from there instead of
		// failing open. `goalsOf` covers both stamps — a goal page and a topic page.
		return s.foreignBySubject(session, managerGoals)
	}
	if len(task.Goals) == 0 {
		// The task anchors a session but declares no goal. Distinct from foreign
		// on the Python side (`owner-unknown`), and here it simply keeps.
		return "", false, false
	}
	for _, goal := range task.Goals {
		if slices.Contains(managerGoals, goal) {
			return "", false, true
		}
	}
	return task.Goals[0], true, true
}

// foreignBySubject answers Foreign for a producer that anchors no task — a
// MANAGER, whose subject is stamped on a goal or topic page rather than written
// into a task row.
//
// ⚠️ ok stays false when the page yields no goal at all: a session that is
// neither task-anchored nor page-stamped is genuinely unresolvable, and the
// caller's unowned branch owns that case. This helper only stops a RESOLVABLE
// manager from being treated as unresolvable, which is what let its cards
// through to every manager.
func (s *goalScope) foreignBySubject(session string, managerGoals []string) (string, bool, bool) {
	producerGoals := s.goalsOf(session)
	if len(producerGoals) == 0 {
		return "", false, false
	}
	for _, goal := range producerGoals {
		if slices.Contains(managerGoals, goal) {
			return "", false, true
		}
	}
	return producerGoals[0], true, true
}

// SessionResolved implements GoalScope.
func (s *goalScope) SessionResolved(session string) bool {
	if s.tasks == nil || session == "" {
		return false
	}
	_, ok := s.tasks.Lookup(session)
	return ok
}

// GoalOwner implements GoalScope.
func (s *goalScope) GoalOwner(session string) (string, bool) {
	if s.tasks == nil || session == "" {
		return "", false
	}
	task, ok := s.tasks.Lookup(session)
	if !ok || len(task.Goals) == 0 {
		return "", false
	}
	for _, goal := range task.Goals {
		if mgr, _ := s.managerOfGoal(goal); mgr != "" {
			return mgr, true
		}
	}
	return "", false
}

// Subject implements GoalScope.
func (s *goalScope) Subject(session string) (string, string, bool) {
	if s.pages == nil || session == "" || s.tasks == nil {
		return "", "", false
	}
	if task, ok := s.tasks.Lookup(session); ok {
		if task.GoalName != "" {
			return task.GoalName, task.TopicName, true
		}
		// A task that declares no goal names no manager tier. It is a real
		// answer ("nothing here"), so the caller's spawner walk and fleet
		// fallback decide — not this function.
		return "", "", false
	}
	if goal := s.goalOf(session); goal != "" {
		return goal, "", true
	}
	if topic := s.topicOf(session); topic != "" {
		return "", topic, true
	}
	return "", "", false
}

// TopicOf implements GoalScope.
//
// A goal is declared under a topic when the topic page's frontmatter `goals:`
// names it, when the topic page's `## Goals` body lists it (a `###` sub-heading
// included), or when the goal page's own `topics:` frontmatter names the topic —
// in that order, which is the cost order. Pages.TopicOfGoal carries the full
// rationale and the measured populations.
func (s *goalScope) TopicOf(goal string) (string, bool) {
	if s.pages == nil || goal == "" {
		return "", false
	}
	topic, ok := s.pages.TopicOfGoal(s.ctx, goal)
	if !ok {
		return "", false
	}
	return topic.Title, true
}

// TopicOwner implements TopicOwner.
//
// ⚠️ `ok` is false when the topics cannot be read at all, and the returned
// manager is empty for a page read with no stamp — the same split
// `managerOfGoal` keeps: an unstamped page is "no owner", an unreadable
// snapshot is "cannot tell".
func (s *goalScope) TopicOwner(topic string) (string, bool) {
	topics, known := s.topicPages()
	if !known {
		return "", false
	}
	for _, page := range topics {
		if page.Title == topic {
			return sweepGateOwnerID(page.ClaudeSessionID), true
		}
	}
	return "", false
}

// IsManagerOf reports whether session is ITSELF the manager of target's tier —
// the session stamped on the goal page for a goal, or on the topic page for a
// topic. A worker whose work merely belongs to that tier is not its manager, and
// that is the distinction the store's own-tier guard needs.
//
// ⚠️ The goal rung reads `managerOfGoal`, not `GoalOwner`: the manager is the
// session stamped on the goal page, whether or not it also anchors a task.
//
// ⚠️ `known` is false when the page cannot be read, which is NOT "not the
// manager". `NextTier` lifts on unknown, because the alternative — treating an
// unreadable page as a worker's — stores a manager's card on a tier nobody can
// answer. Measured 2026-12-06: the board was denied the vault (`operation not
// permitted`) while its in-memory task index still resolved the manager's goal.
func (s *goalScope) IsManagerOf(session string, target Target) (bool, bool) {
	if session == "" {
		return false, true
	}
	if s.pages == nil {
		// No vault to read: nothing about the tier can be proven.
		return false, false
	}
	value := string(target)
	switch {
	case strings.HasPrefix(value, GoalTargetPrefix):
		manager, known := s.managerOfGoal(strings.TrimPrefix(value, GoalTargetPrefix))
		return manager == session, known
	case strings.HasPrefix(value, TopicTargetPrefix):
		name, known := s.topicPageNameOf(session)
		return name == strings.TrimPrefix(value, TopicTargetPrefix), known
	}
	return false, true
}

// goalPages returns the goal pages and whether the snapshot could be read.
func (s *goalScope) goalPages() ([]vaultapi.GoalItem, bool) {
	if s.pages == nil {
		return nil, false
	}
	return s.pages.Goals(s.ctx)
}

// topicPages returns the topic pages and whether the snapshot could be read.
func (s *goalScope) topicPages() ([]vaultapi.TopicItem, bool) {
	if s.pages == nil {
		return nil, false
	}
	return s.pages.Topics(s.ctx)
}

// managerOfGoal returns the session stamped on the goal's own page, and whether
// the page could be resolved at all.
//
// ⚠️ It is the reverse of `goalOf` (session → goal): here the goal NAME is known
// and the manager that serves it is what the caller needs. An unstamped page
// yields ("", true) — read, and no owner — while an unresolvable page yields
// ("", false). The caller must not collapse the two: `IsManagerOf` lifts on the
// second and keeps a worker's card on the first.
func (s *goalScope) managerOfGoal(goal string) (string, bool) {
	goals, known := s.goalPages()
	if !known {
		return "", false
	}
	for _, page := range goals {
		if page.Title == goal {
			return sweepGateOwnerID(page.ClaudeSessionID), true
		}
	}
	// A goal the vault does not hold is the same answer the unreadable file used
	// to give: nothing here can say who owns it.
	return "", false
}

// goalOf returns the title of the goal page stamped with sessionID, or "".
//
// ⚠️ Only an explicit `claude_session_id` counts. Several pages may carry the
// same stamp; the first in TITLE order wins, which is deterministic rather than
// meaningful — the vault writes one stamp per goal manager — and it must not
// depend on the order vault-api happened to return.
//
// ⚠️ The stamp is normalised through `sweepGateOwnerID`, not compared raw: the
// vault writes both `claude_session_id: abc` and `claude_session_id: "abc"`, and
// a raw comparison under-fires on the quoted form — silently, because an
// unmatched stamp reads as "this manager has no goal" rather than as an error.
func (s *goalScope) goalOf(sessionID string) string {
	goals, _ := s.goalPages()
	names := make([]string, 0, 1)
	for _, page := range goals {
		if sweepGateOwnerID(page.ClaudeSessionID) == sessionID {
			names = append(names, page.Title)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	return names[0]
}

// goalsOf returns every goal the manager session serves.
//
// A goal manager is stamped on a goal page and serves exactly that goal. A TOPIC
// manager is stamped on a topic page instead and serves every goal that page
// declares. `goalOf` looks only at goal pages, so without this fallback a topic
// manager resolved no goal at all and `Foreign` failed open for every card typed
// to it. Measured 2026-11-23: topic manager `a2fcfcc8` (subject "Echo Sky Run")
// kept every card in the fleet because its stamp sat on the topic page and no
// goal page carries it.
func (s *goalScope) goalsOf(sessionID string) []string {
	if goal := s.goalOf(sessionID); goal != "" {
		return []string{goal}
	}
	return s.topicGoalsOf(sessionID)
}

// topicGoalsOf returns the goals declared by the topic page stamped with
// sessionID, or nil when no topic page carries that stamp.
func (s *goalScope) topicGoalsOf(sessionID string) []string {
	topics, _ := s.topicPages()
	names := make([]string, 0, 1)
	declared := map[string][]string{}
	for _, page := range topics {
		if sweepGateOwnerID(page.ClaudeSessionID) != sessionID {
			continue
		}
		names = append(names, page.Title)
		declared[page.Title] = page.Goals
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	return s.existingGoals(declared[names[0]])
}

// topicOf returns the title of the topic page stamped with sessionID, or "".
func (s *goalScope) topicOf(sessionID string) string {
	name, _ := s.topicPageNameOf(sessionID)
	return name
}

// topicPageNameOf returns the title of the topic page stamped with sessionID,
// and whether the topics could be read at all.
//
// ⚠️ It matches the stamp through `sweepGateOwnerID`, never raw: the vault
// writes both `claude_session_id: abc` and `claude_session_id: "abc"`, and a
// raw comparison under-fires on the quoted form — silently.
//
// ⚠️ known is false when the snapshot cannot be read: an unread list might hold
// the page stamped with sessionID, so its absence proves nothing. `IsManagerOf`
// lifts on unknown rather than treating it as a worker.
func (s *goalScope) topicPageNameOf(sessionID string) (string, bool) {
	topics, known := s.topicPages()
	if !known {
		return "", false
	}
	names := make([]string, 0, 1)
	for _, page := range topics {
		if sweepGateOwnerID(page.ClaudeSessionID) == sessionID {
			names = append(names, page.Title)
		}
	}
	// Every page was read and none carries the stamp: a real "no topic".
	if len(names) == 0 {
		return "", true
	}
	slices.Sort(names)
	return names[0], true
}

// existingGoals keeps only the titles that name a goal page.
//
// ⚠️ The filter is load-bearing, not tidiness. A topic page's `## Goals` section
// is documented as mixing goals and tasks — `task-index.go` records a real page
// listing eight entries, all tasks and no goals. Returning those task titles as
// the manager's goal set would make the set non-empty, so the fail-open in
// `Foreign` would never fire for a topic manager that serves no goals at all,
// and the topic manager would be handed every card in the fleet. That is the
// exact defect this change exists to fix, reached from the other side.
func (s *goalScope) existingGoals(titles []string) []string {
	if len(titles) == 0 {
		return nil
	}
	known := s.goalNames()
	var goals []string
	for _, title := range titles {
		if _, ok := known[title]; ok {
			goals = append(goals, title)
		}
	}
	return goals
}

// goalNames returns the titles of every goal page.
func (s *goalScope) goalNames() map[string]struct{} {
	goals, _ := s.goalPages()
	known := make(map[string]struct{}, len(goals))
	for _, page := range goals {
		known[page.Title] = struct{}{}
	}
	return known
}
