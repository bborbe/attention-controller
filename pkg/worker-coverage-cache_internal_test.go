// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs pin the coverage snapshot cache.
//
// ⚠️ Every board render called `Uncovered`, and every call rebuilt the subject
// index, walked the whole registry calling the liveness checker, and resolved
// every page session's name again. Measured 2026-12-24 on v0.180.7 (400 s
// profile, pid 87100): `workerCoverage.Uncovered` 2.03 s = 0.51% of one core.
// The snapshot is reused for one window (2 s, matching provenanceCacheWindow),
// then rebuilt; a manager exit still reads uncovered after the window.
type countingTaskIndex struct {
	titles      []string
	tasks       map[string]Task
	titleCalls  int
	lookupCalls int
}

func (f *countingTaskIndex) Lookup(sessionID string) (Task, bool) {
	f.lookupCalls++
	task, ok := f.tasks[sessionID]
	return task, ok
}

func (f *countingTaskIndex) SubjectTitles() []string {
	f.titleCalls++
	return f.titles
}

type countingLiveness struct {
	live  map[string]bool
	calls int
}

func (l *countingLiveness) IsLive(_ context.Context, sessionID string) bool {
	l.calls++
	return l.live[sessionID]
}

func (l *countingLiveness) Liveness(ctx context.Context, sessionID string) SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

var _ = Describe("worker coverage snapshot cache", func() {
	const (
		goalTitle  = "Strategy Prototypes Run Unattended in the Cluster"
		topicTitle = "Development Pipeline Throughput"
		worker     = "worker-session"
		manager    = "manager-session"
		other      = "other-session"
	)
	var (
		ctx      context.Context
		clock    libtime.CurrentDateTime
		tasks    *countingTaskIndex
		liveness *countingLiveness
		registry map[string]string
		coverage WorkerCoverage
	)

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(clock.Now())
		tasks = &countingTaskIndex{
			titles: []string{goalTitle, topicTitle},
			tasks: map[string]Task{
				worker: {Name: "Fix the Board", Goals: []string{goalTitle}},
				other:  {Name: "Another Task", Goals: []string{goalTitle}},
			},
		}
		liveness = &countingLiveness{live: map[string]bool{manager: true}}
		registry = map[string]string{
			worker:  "⚙ Fix the Board",
			manager: goalTitle + " Manager",
		}
		coverage = NewWorkerCoverage(tasks, liveness, clock)
	})

	It("reuses the snapshot and verdicts across renders within the window", func() {
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(BeEmpty(),
			"a live manager naming the task's goal covers the worker")
		Expect(tasks.titleCalls).To(Equal(1))
		Expect(tasks.lookupCalls).To(Equal(1))
		liveCalls := liveness.calls

		// Another render inside the window: same snapshot, cached verdicts, no
		// SubjectTitles rebuild, no liveness walk, no second Lookup.
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(BeEmpty())
		Expect(tasks.titleCalls).To(Equal(1), "an unchanged render must not rebuild the index")
		Expect(
			liveness.calls,
		).To(Equal(liveCalls), "an unchanged render must not re-check liveness")
		Expect(tasks.lookupCalls).To(Equal(1), "an unchanged render must reuse the verdict")
	})

	It("resolves a session first seen inside the window without rebuilding the snapshot", func() {
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(BeEmpty())
		Expect(coverage.Uncovered(ctx, registry, []string{worker, other})).To(BeEmpty())
		Expect(tasks.titleCalls).To(Equal(1))
		Expect(tasks.lookupCalls).To(Equal(2), "only the new session is looked up")
	})

	It("rebuilds the snapshot after the window and reflects a manager exit", func() {
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(BeEmpty())

		// The manager is gone from the registry and the window has lapsed.
		delete(registry, manager)
		clock.SetNow(clock.Now().Add(libtime.Duration(2 * time.Second)))
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(Equal(
			map[string]bool{worker: true},
		), "a worker whose manager exited must read uncovered after the window")
		Expect(tasks.titleCalls).To(Equal(2), "the snapshot must have been rebuilt")
	})

	It("reflects a manager that stopped being live after the window", func() {
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(BeEmpty())

		liveness.live[manager] = false
		clock.SetNow(clock.Now().Add(libtime.Duration(2 * time.Second)))
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(Equal(
			map[string]bool{worker: true},
		))
	})

	It("does not cache a snapshot built under a cancelled context", func() {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		// The liveness walks stop at ctx.Done, so this build is partial and must
		// not be cached: the next live call rebuilds and reads the manager.
		Expect(coverage.Uncovered(cancelled, registry, []string{worker})).To(Equal(
			map[string]bool{worker: true},
		))
		Expect(tasks.titleCalls).To(Equal(1))

		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(BeEmpty(),
			"a live call must rebuild, not serve the partial snapshot")
		Expect(tasks.titleCalls).To(Equal(2), "the partial snapshot must not have been cached")
	})

	It("rebuilds when the clock moves backwards instead of pinning the snapshot", func() {
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(BeEmpty())
		Expect(tasks.titleCalls).To(Equal(1))

		clock.SetNow(clock.Now().Add(-libtime.Duration(1 * time.Second)))
		Expect(coverage.Uncovered(ctx, registry, []string{worker})).To(BeEmpty())
		Expect(tasks.titleCalls).To(Equal(2), "a negative age must be treated as lapsed")
	})
})
