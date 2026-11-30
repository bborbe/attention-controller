// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// fakeTaskIndex is a scripted TaskIndex: a session -> task map plus the goal and
// topic titles a manager's name can resolve to.
type fakeTaskIndex struct {
	tasks  map[string]pkg.Task
	titles []string
}

func (f *fakeTaskIndex) Lookup(sessionID string) (pkg.Task, bool) {
	t, ok := f.tasks[sessionID]
	return t, ok
}

func (f *fakeTaskIndex) SubjectTitles() []string { return f.titles }

func (f *fakeTaskIndex) ApplyPaths(context.Context, []string) {}

func (f *fakeTaskIndex) Reconcile(context.Context) {}

// fakeTier returns a scripted permission tier or error.
type fakeTier struct {
	tier string
	err  error
}

func (f *fakeTier) ClassifyTool(context.Context, string, string) (string, error) {
	return f.tier, f.err
}

var errNoTier = stderrors.New("tier unknown")

var _ = Describe("HoldEventSink", func() {
	var ctx context.Context
	var book pkg.ManagerHoldBook
	var delegate *recordingSink
	var now stdtime.Time

	names := func(m map[string]string) pkg.SessionNamesFunc {
		return func(context.Context) (map[string]string, error) { return m, nil }
	}

	newSink := func(
		tasks pkg.TaskIndex,
		live pkg.SessionLivenessChecker,
		registry map[string]string,
		classifier pkg.PermissionTierClassifier,
	) pkg.EventIngestSink {
		return pkg.NewHoldEventSink(
			delegate,
			book,
			tasks,
			live,
			names(registry),
			classifier,
			fakeClock(now),
		)
	}

	// oneWorkerOneManager is the common shape: worker w1 has goal "Goal A", and
	// m1 is a live manager named after it.
	oneWorkerOneManager := func() (*fakeTaskIndex, map[string]string) {
		return &fakeTaskIndex{
			tasks:  map[string]pkg.Task{"w1": {Goals: []string{"Goal A"}}},
			titles: []string{"Goal A"},
		}, map[string]string{
			"w1": "worker one",
			"m1": "Goal A Manager",
		}
	}

	openRecord := func(sessionID, kind string) pkg.EventIngestRecord {
		return pkg.EventIngestRecord{
			ItemID:    "item-1",
			SessionID: sessionID,
			Kind:      kind,
			Open:      true,
			Detail:    "do the thing",
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		book = pkg.NewManagerHoldBook()
		delegate = &recordingSink{}
		now = stdtime.Date(2026, 11, 30, 12, 0, 0, 0, stdtime.UTC)
	})

	It("holds a worker gate whose goal manager is live (SC1/SC2)", func() {
		tasks, registry := oneWorkerOneManager()
		sink := newSink(tasks, &fixedLiveness{live: true}, registry, nil)
		Expect(sink.Open(ctx, openRecord("w1", "question"))).To(Succeed())
		Expect(book.Len()).To(Equal(1))
		Expect(delegate.opened).To(BeEmpty(), "a held gate must not reach the board")
	})

	It("does not hold when no owner is live (SC4)", func() {
		tasks, registry := oneWorkerOneManager()
		sink := newSink(tasks, &fixedLiveness{live: false}, registry, nil)
		Expect(sink.Open(ctx, openRecord("w1", "question"))).To(Succeed())
		Expect(book.Len()).To(Equal(0))
		Expect(delegate.opened).To(Equal([]string{"item-1"}))
	})

	It("never holds a manager's own gate (SC4)", func() {
		tasks := &fakeTaskIndex{tasks: map[string]pkg.Task{}, titles: []string{"Goal A"}}
		registry := map[string]string{"m1": "Goal A Manager"}
		sink := newSink(tasks, &fixedLiveness{live: true}, registry, nil)
		Expect(sink.Open(ctx, openRecord("m1", "question"))).To(Succeed())
		Expect(book.Len()).To(Equal(0))
		Expect(delegate.opened).To(Equal([]string{"item-1"}))
	})

	It("never holds an operator-tier permission gate (SC3)", func() {
		tasks, registry := oneWorkerOneManager()
		sink := newSink(tasks, &fixedLiveness{live: true}, registry,
			&fakeTier{tier: pkg.RoutineBashTierOperator})
		rec := openRecord("w1", "permission")
		rec.ToolName = "Bash"
		Expect(sink.Open(ctx, rec)).To(Succeed())
		Expect(book.Len()).To(Equal(0))
		Expect(delegate.opened).To(Equal([]string{"item-1"}))
	})

	It("holds a manager-tier permission gate (SC2)", func() {
		tasks, registry := oneWorkerOneManager()
		sink := newSink(tasks, &fixedLiveness{live: true}, registry,
			&fakeTier{tier: pkg.RoutineBashTierManager})
		rec := openRecord("w1", "permission")
		rec.ToolName = "Edit"
		Expect(sink.Open(ctx, rec)).To(Succeed())
		Expect(book.Len()).To(Equal(1))
	})

	It("never holds a permission gate whose tier cannot be determined (SC3 fail-open)", func() {
		tasks, registry := oneWorkerOneManager()
		sink := newSink(tasks, &fixedLiveness{live: true}, registry, &fakeTier{err: errNoTier})
		Expect(sink.Open(ctx, openRecord("w1", "permission"))).To(Succeed())
		Expect(book.Len()).To(Equal(0))
		Expect(delegate.opened).To(Equal([]string{"item-1"}))
	})

	It("releases a held gate on close without posting it (SC5 answered case)", func() {
		tasks, registry := oneWorkerOneManager()
		sink := newSink(tasks, &fixedLiveness{live: true}, registry, nil)
		rec := openRecord("w1", "question")
		Expect(sink.Open(ctx, rec)).To(Succeed())
		Expect(book.Len()).To(Equal(1))
		closeRec := rec
		closeRec.Open = false
		Expect(sink.Close(ctx, closeRec)).To(Succeed())
		Expect(book.Len()).To(Equal(0))
		Expect(delegate.closed).To(BeEmpty(), "a held card that closes is resolved, never shown")
	})

	// ⚠️ The manager's assertion that `answerer_kind: operator` is impossible
	// while a card is held is a STORE invariant, not a sink one: the sink never
	// posts a held card, so no operator can have answered it. It is asserted
	// where the close records are written, and the sink test above proves the
	// half it owns — a held card closes without ever reaching the board.
})
