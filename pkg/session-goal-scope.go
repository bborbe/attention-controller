// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/golang/glog"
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

	// TopicOf returns the topic page that declares goal under its `## Goals`
	// heading, or ok=false when no topic lists it. It is the reverse of the
	// topic rung Subject returns: here the goal is known and its declaring
	// topic is what the escalation chain needs to climb one tier.
	TopicOf(goal string) (topic string, ok bool)
}

// NewGoalScope returns a GoalScope reading vaultDir's goal and task pages.
//
// ⚠️ It re-reads the goal pages on every call rather than caching them. The
// vault holds a few dozen small files, this runs at most once per (manager, item)
// pair per pass, and a cache would go stale exactly when a new manager opens —
// the moment the answer matters most.
func NewGoalScope(vaultDir string, tasks TaskIndex, opts ...GoalScopeOption) GoalScope {
	s := &goalScope{vaultDir: vaultDir, tasks: tasks}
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

// WithDeniedHandler reports a vault read that failed because access was denied
// (`EPERM` / `EACCES`) — never a missing path.
//
// ⚠️ **The per-call answer stays fail-open.** GoalScope's contract declares
// `ok=false` for an unreadable vault, and every caller keeps walking its fallback
// chain. This callback is a side channel for the recovery watcher, not a change
// to what the call returns.
func WithDeniedHandler(fn func(error)) GoalScopeOption {
	return func(s *goalScope) {
		s.onDenied = fn
	}
}

type goalScope struct {
	vaultDir string
	tasks    TaskIndex
	onDenied func(error)
}

// reportDenied hands a denied vault read to the watcher, if one is configured.
//
// Only a permission failure counts: a missing file or directory is a legal
// `ok=false` answer, not evidence that the grant is gone.
func (s *goalScope) reportDenied(err error) {
	if s.onDenied == nil || err == nil {
		return
	}
	if errors.Is(err, os.ErrPermission) {
		s.onDenied(err)
	}
}

// Foreign implements GoalScope.
func (s *goalScope) Foreign(managerSession, session string) (string, bool, bool) {
	if s.vaultDir == "" || managerSession == "" || session == "" || s.tasks == nil {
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
	if s.vaultDir == "" || session == "" || s.tasks == nil {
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
func (s *goalScope) TopicOf(goal string) (string, bool) {
	if s.vaultDir == "" || goal == "" {
		return "", false
	}
	dir := filepath.Join(s.vaultDir, topicDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		glog.V(2).Infof("goal scope: read %s failed: %v", dir, err)
		s.reportDenied(err)
		return "", false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			glog.V(2).Infof("goal scope: read %s failed: %v", entry.Name(), err)
			s.reportDenied(err)
			continue
		}
		if slices.Contains(goalSectionTitles(content), goal) {
			return strings.TrimSuffix(entry.Name(), ".md"), true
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
	if s.vaultDir == "" {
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

// managerOfGoal returns the session stamped on the goal's own page, and whether
// the page could be read at all.
//
// ⚠️ It is the reverse of `goalOf` (session → goal): here the goal NAME is known
// and the manager that serves it is what the caller needs. An unstamped page
// yields ("", true) — read, and no owner — while an unreadable page yields
// ("", false). The caller must not collapse the two: `IsManagerOf` lifts on the
// second and keeps a worker's card on the first.
func (s *goalScope) managerOfGoal(goal string) (string, bool) {
	content, err := os.ReadFile(filepath.Join(s.vaultDir, goalDirName, goal+".md"))
	if err != nil {
		glog.V(2).Infof("goal scope: read goal %s failed: %v", goal, err)
		s.reportDenied(err)
		return "", false
	}
	return sweepGateOwnerID(frontmatterValue(content, taskSessionKey)), true
}

// goalOf returns the title of the goal page stamped with sessionID, or "".
//
// ⚠️ Only an explicit `claude_session_id` counts, and an unreadable directory or
// file yields "". Several pages may carry the same stamp; the first in filename
// order wins, which is deterministic rather than meaningful — the vault writes
// one stamp per goal manager.
//
// ⚠️ The stamp is normalised through `sweepGateOwnerID`, not compared raw: the
// vault writes both `claude_session_id: abc` and `claude_session_id: "abc"`, and
// a raw comparison under-fires on the quoted form — silently, because an
// unmatched stamp reads as "this manager has no goal" rather than as an error.
func (s *goalScope) goalOf(sessionID string) string {
	dir := filepath.Join(s.vaultDir, goalDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		glog.V(2).Infof("goal scope: read %s failed: %v", dir, err)
		s.reportDenied(err)
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			glog.V(2).Infof("goal scope: read %s failed: %v", entry.Name(), err)
			s.reportDenied(err)
			continue
		}
		if sweepGateOwnerID(frontmatterValue(content, taskSessionKey)) != sessionID {
			continue
		}
		return strings.TrimSuffix(entry.Name(), ".md")
	}
	return ""
}

// goalsOf returns every goal the manager session serves.
//
// A goal manager is stamped on a goal page and serves exactly that goal. A TOPIC
// manager is stamped on a topic page instead and serves every goal that page
// declares. `goalOf` scans only `24 Goals/`, so without this fallback a topic
// manager resolved no goal at all and `Foreign` failed open for every card typed
// to it. Measured 2026-11-23: topic manager `a2fcfcc8` (subject "Echo Sky Run")
// kept every card in the fleet because `23 Topics/Echo Sky Run.md` carries its
// stamp and no goal page does.
func (s *goalScope) goalsOf(sessionID string) []string {
	if goal := s.goalOf(sessionID); goal != "" {
		return []string{goal}
	}
	return s.topicGoalsOf(sessionID)
}

// topicGoalsOf returns the goals declared by the topic page stamped with
// sessionID, or nil when no topic page carries that stamp.
func (s *goalScope) topicGoalsOf(sessionID string) []string {
	content, ok := s.topicPageOf(sessionID)
	if !ok {
		return nil
	}
	return s.existingGoals(goalSectionTitles(content))
}

// topicOf returns the title of the topic page stamped with sessionID, or "".
func (s *goalScope) topicOf(sessionID string) string {
	name, _ := s.topicPageNameOf(sessionID)
	return name
}

// topicPageOf returns the content of the topic page stamped with sessionID.
func (s *goalScope) topicPageOf(sessionID string) ([]byte, bool) {
	name, known := s.topicPageNameOf(sessionID)
	if !known || name == "" {
		return nil, false
	}
	content, err := os.ReadFile(filepath.Join(s.vaultDir, topicDirName, name+".md"))
	if err != nil {
		glog.V(2).Infof("goal scope: read topic %s failed: %v", name, err)
		s.reportDenied(err)
		return nil, false
	}
	return content, true
}

// topicPageNameOf returns the title of the topic page stamped with sessionID,
// and whether the topics could be read at all.
//
// ⚠️ It matches the stamp through `sweepGateOwnerID`, never raw: the vault
// writes both `claude_session_id: abc` and `claude_session_id: "abc"`, and a
// raw comparison under-fires on the quoted form — silently.
//
// ⚠️ known is false when the topics directory or any one page cannot be read:
// an unread page might be the one stamped with sessionID, so its absence proves
// nothing. `IsManagerOf` lifts on unknown rather than treating it as a worker.
func (s *goalScope) topicPageNameOf(sessionID string) (string, bool) {
	dir := filepath.Join(s.vaultDir, topicDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		glog.V(2).Infof("goal scope: read %s failed: %v", dir, err)
		s.reportDenied(err)
		return "", false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			glog.V(2).Infof("goal scope: read %s failed: %v", entry.Name(), err)
			s.reportDenied(err)
			return "", false
		}
		if sweepGateOwnerID(frontmatterValue(content, taskSessionKey)) != sessionID {
			continue
		}
		return strings.TrimSuffix(entry.Name(), ".md"), true
	}
	// Every page was read and none carries the stamp: a real "no topic".
	return "", true
}

// existingGoals keeps only the titles that name a file under `24 Goals/`.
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

// goalNames returns the titles of the pages under `24 Goals/`.
func (s *goalScope) goalNames() map[string]struct{} {
	known := map[string]struct{}{}
	entries, err := os.ReadDir(filepath.Join(s.vaultDir, goalDirName))
	if err != nil {
		glog.V(2).Infof("goal scope: read goals dir failed: %v", err)
		s.reportDenied(err)
		return known
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		known[strings.TrimSuffix(entry.Name(), ".md")] = struct{}{}
	}
	return known
}
