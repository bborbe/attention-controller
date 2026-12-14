// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// stubTaskIndex answers Lookup from a fixed map. GoalScope needs nothing else
// from the index, so the other methods are unused and panic-free no-ops.
type stubTaskIndex struct {
	tasks map[string]pkg.Task
}

func (s *stubTaskIndex) Lookup(sessionID string) (pkg.Task, bool) {
	task, ok := s.tasks[sessionID]
	return task, ok
}

func (s *stubTaskIndex) SubjectTitles() []string { return nil }

func (s *stubTaskIndex) ApplyPaths(_ context.Context, _ []string) {}

func (s *stubTaskIndex) Reconcile(_ context.Context) {}

var _ = Describe("session goal scope", func() {
	var dir string

	writeGoal := func(name, sessionStamp string) {
		path := filepath.Join(dir, "24 Goals", name+".md")
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		body := "---\nstatus: in_progress\nclaude_session_id: " + sessionStamp + "\n---\n\n# Success Criteria\n"
		Expect(os.WriteFile(path, []byte(body), 0o644)).To(Succeed())
	}

	writeTopic := func(name, sessionStamp string, goals ...string) {
		path := filepath.Join(dir, "23 Topics", name+".md")
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		body := "---\npage_type: topic\nclaude_session_id: " + sessionStamp + "\n---\n\n## Goals\n\n"
		for _, goal := range goals {
			body += "- [[" + goal + "]] — closes a stage\n"
		}
		body += "\n## Related\n\n- [[NotAMember]]\n"
		Expect(os.WriteFile(path, []byte(body), 0o644)).To(Succeed())
	}

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
	})

	It("TestGoalScopeSessionResolved — separates no-task from task-with-no-goal", func() {
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-no-goal": {Goals: nil},
		}}
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks)

		Expect(scope.SessionResolved("w-no-goal")).To(BeTrue())
		Expect(scope.SessionResolved("exit-observer-keeper")).To(BeFalse())
		Expect(scope.SessionResolved("")).To(BeFalse())
		Expect(
			pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), nil).SessionResolved("w-no-goal"),
		).To(BeFalse())
	})

	It("TestGoalScopeResolvesTheManagersGoalFromItsPage", func() {
		writeGoal("Mine", "mgr-1")
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-mine":    {Goals: []string{"Mine"}},
			"w-foreign": {Goals: []string{"Other"}},
		}}
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks)

		goal, foreign, ok := scope.Foreign("mgr-1", "w-mine")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeFalse())
		Expect(goal).To(BeEmpty())

		goal, foreign, ok = scope.Foreign("mgr-1", "w-foreign")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeTrue())
		Expect(goal).To(Equal("Other"))
	})

	It("TestGoalScopeReadsAQuotedStamp", func() {
		// The vault writes both spellings. A raw comparison under-fires on this
		// one and reads as "this manager has no goal" rather than as an error.
		writeGoal("Mine", `"mgr-1"`)
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-foreign": {Goals: []string{"Other"}},
		}}
		_, foreign, ok := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks).
			Foreign("mgr-1", "w-foreign")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeTrue())
	})

	It("TestGoalScopeResolvesATopicManagersGoalsFromItsTopicPage", func() {
		// A topic manager is stamped on a topic page, not a goal page. `goalOf`
		// scans only `24 Goals/`, so before this fallback it resolved no goal and
		// `Foreign` failed open for every card the topic manager received — it
		// inherited the whole fleet's traffic.
		writeTopic("Echo Sky Run", "topic-mgr", "Ship One Level", "World 1 Plays")
		writeGoal("Ship One Level", "")
		writeGoal("World 1 Plays", "")
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-member":  {Goals: []string{"World 1 Plays"}},
			"w-foreign": {Goals: []string{"Someone Elses Goal"}},
		}}
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks)

		goal, foreign, ok := scope.Foreign("topic-mgr", "w-member")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeFalse())
		Expect(goal).To(BeEmpty())

		goal, foreign, ok = scope.Foreign("topic-mgr", "w-foreign")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeTrue())
		Expect(goal).To(Equal("Someone Elses Goal"))
	})

	// ⚠️ Two sessions, not one. `ownerTierOf` reaches the topic rung only when
	// `Subject` answers for the session the card is stamped with, and a single
	// fixture lets a fix keyed on that one id pass while the rung stays dead for
	// every other topic manager. Measured 2026-12-13: four live topic-manager
	// sessions resolved `topic:` 0 times.
	It("TestSubjectResolvesEveryTopicManagerToItsOwnTopic", func() {
		writeTopic("Fleet Services Have One Owner Each", "topic-mgr-a")
		writeTopic("Trading Strategy Factory", "topic-mgr-b")
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), &stubTaskIndex{})

		for session, want := range map[string]string{
			"topic-mgr-a": "Fleet Services Have One Owner Each",
			"topic-mgr-b": "Trading Strategy Factory",
		} {
			goal, topic, ok := scope.Subject(session)
			Expect(ok).To(BeTrue(), "session %s resolved no subject", session)
			Expect(goal).To(BeEmpty())
			Expect(topic).To(Equal(want))
		}

		// A session stamped on nothing still resolves nothing: the guard above
		// must not be satisfiable by answering every session.
		_, _, ok := scope.Subject("no-such-session")
		Expect(ok).To(BeFalse())
	})

	It("TestGoalScopeFiltersNonGoalTitlesOutOfATopicPage", func() {
		// A topic page's `## Goals` section is documented as mixing goals and
		// tasks. Without the goal-file filter those task titles would count as the
		// manager's goals, the set would be non-empty, and the fail-open would never
		// fire — handing the topic manager every card in the fleet.
		writeTopic("Mixed Topic", "topic-mgr", "Some Task", "Another Task")
		writeGoal("A Real Goal", "")
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-foreign": {Goals: []string{"Other"}},
		}}
		_, _, ok := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks).
			Foreign("topic-mgr", "w-foreign")
		Expect(ok).To(BeFalse())
	})

	It("TestGoalScopeKeepsFailingOpenWhenATopicPageDeclaresNoGoals", func() {
		writeTopic("Empty Topic", "topic-mgr")
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-foreign": {Goals: []string{"Other"}},
		}}
		_, _, ok := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks).
			Foreign("topic-mgr", "w-foreign")
		Expect(ok).To(BeFalse())
	})

	It("TestGoalScopeFailsOpenOnEveryUnresolvableBranch", func() {
		writeGoal("Mine", "mgr-1")
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-nogoal": {},
		}}
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks)

		// An unstamped manager.
		_, _, ok := scope.Foreign("nobody", "w-nogoal")
		Expect(ok).To(BeFalse())

		// A session anchoring no task.
		_, _, ok = scope.Foreign("mgr-1", "unknown")
		Expect(ok).To(BeFalse())

		// A task declaring no goal.
		_, _, ok = scope.Foreign("mgr-1", "w-nogoal")
		Expect(ok).To(BeFalse())

		// An unconfigured vault.
		_, _, ok = pkg.NewGoalScope(scopeCtx, pagesOfVault(""), tasks).Foreign("mgr-1", "w-nogoal")
		Expect(ok).To(BeFalse())

		// A vault directory that does not exist.
		_, _, ok = pkg.NewGoalScope(scopeCtx, pagesOfVault(filepath.Join(dir, "absent")), tasks).
			Foreign("mgr-1", "w-nogoal")
		Expect(ok).To(BeFalse())
	})

	It("TestGoalScopeResolvesAManagerProducerFromItsPage", func() {
		// A MANAGER raises cards too, and a manager session anchors no task, so
		// `tasks.Lookup` misses. Before this fallback `Foreign` answered ok=false
		// and `keeps()` failed open to EVERY manager — measured 2026-11-24: topic
		// manager `05238d74` produced two cards that reached goal managers
		// `146c4ab0` and `9eef5c06`, neither goal declared by its topic.
		writeGoal("Flagged Work", "goal-mgr")
		writeTopic("Trading Strategy Factory", "topic-mgr", "Strategy Development Factory MVP")
		writeGoal("Strategy Development Factory MVP", "factory-goal-mgr")
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-factory": {Goals: []string{"Strategy Development Factory MVP"}},
		}}
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks)

		// The topic manager's card, seen by a goal manager whose goal the topic
		// does NOT declare: foreign, and resolved — the misroute W1 recorded.
		goal, foreign, ok := scope.Foreign("goal-mgr", "topic-mgr")
		Expect(ok).To(BeTrue(), "a page-stamped manager must resolve, not fail open")
		Expect(foreign).To(BeTrue())
		Expect(goal).To(Equal("Strategy Development Factory MVP"))

		// The same card seen by the goal manager that DOES serve its goal: own.
		_, foreign, ok = scope.Foreign("factory-goal-mgr", "topic-mgr")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeFalse())

		// A producer that is neither task-anchored nor page-stamped stays
		// unresolvable — the unowned branch owns that case, not this helper.
		_, _, ok = scope.Foreign("goal-mgr", "32ef2f41-nobody")
		Expect(ok).To(BeFalse())
	})

	It("TestManagerProducerIsOwnedByTheGoalManagerOfItsGoal", func() {
		// A goal manager stamped on a goal page produces a card about that same
		// goal. It must be OWN, not foreign: the page-stamped fallback must not
		// turn a manager's own cards against it.
		writeGoal("Flagged Work", "goal-mgr")
		tasks := &stubTaskIndex{}
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks)

		_, foreign, ok := scope.Foreign("goal-mgr", "goal-mgr")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeFalse())

		// And another goal's manager sees it as foreign.
		writeGoal("Keep Vuln Lists", "other-mgr")
		_, foreign, ok = pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks).
			Foreign("other-mgr", "goal-mgr")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeTrue())
	})

	// ⚠️ The criterion this test exists for: the goal-page stamps are cached on
	// (mtime, size), so a page re-stamped in place must be seen on the next read
	// with no restart. The two stamps are the same byte length on purpose — only
	// `mtime` can detect the rewrite, so a size-only key fails here.
	It("TestGoalScopeSeesAReStampedGoalPage", func() {
		writeGoal("Mine", "mgr-1")
		tasks := &stubTaskIndex{tasks: map[string]pkg.Task{
			"w-mine": {Goals: []string{"Mine"}},
		}}
		scope := pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks)
		goal, foreign, ok := scope.Foreign("mgr-1", "w-mine")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeFalse())
		Expect(goal).To(BeEmpty())

		writeGoal("Mine", "mgr-2")

		goal, foreign, ok = pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks).
			Foreign("mgr-2", "w-mine")
		Expect(ok).To(BeTrue())
		Expect(foreign).To(BeFalse())
		Expect(goal).To(BeEmpty())

		// The old stamp no longer resolves: the cached page was replaced, not
		// merged with what it held before.
		_, _, ok = pkg.NewGoalScope(scopeCtx, pagesOfVault(dir), tasks).Foreign("mgr-1", "w-mine")
		Expect(ok).To(BeFalse())
	})
})
