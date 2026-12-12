// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"os"
	stdtime "time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// The store's load-bearing claims are four: one record per session id, a
// store-stamped `observed_at`, a reload that still reads the record back, and a
// change signal that fires only for an ACCEPTED write — because a refused write
// emitting an event would make the stream disagree with the store.
var _ = Describe("Session record store", func() {
	var ctx context.Context
	var dir string
	var store pkg.SessionRecordStore
	var notifier pkg.AttentionChangeNotifier

	// now is the store's clock, and it is MOVABLE so the stamp can be checked
	// rather than raced against a wall clock.
	var now stdtime.Time
	clock := func() libtime.CurrentDateTimeGetter {
		return libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(now)
		})
	}

	record := func() pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID:   "5f2a1c34-0000-4000-8000-000000000001",
			Role:        pkg.WorkerSessionRecordRole,
			Owner:       "goal:Every Session Has One Observed-State Record",
			Task:        "attention-controller Stores One Observed Record per Session",
			Vault:       "private-personal",
			SessionType: pkg.HeadlessSessionRecordSessionType,
			Location: &pkg.SessionRecordLocation{
				Host: pkg.LocalSessionRecordLocationHost,
			},
			Activity: pkg.BusySessionRecordActivity,
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		now = stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
		var err error
		dir, err = os.MkdirTemp("", "session-record-store-*")
		Expect(err).To(BeNil())
		notifier = pkg.NewAttentionChangeNotifier()
		store = pkg.NewSessionRecordStore(dir, clock(), libtime.Duration(0), notifier)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(dir)).To(BeNil())
	})

	It("stores one record per session id, holding the second write's values", func() {
		first := record()
		first.Activity = pkg.StartingSessionRecordActivity
		stored, err := store.WriteObserved(ctx, first)
		Expect(err).To(BeNil())
		firstStamp := stored.ObservedAt

		now = now.Add(5 * stdtime.Second)
		second := record()
		second.Activity = pkg.IdleSessionRecordActivity
		stored, err = store.WriteObserved(ctx, second)
		Expect(err).To(BeNil())
		Expect(stdtime.Time(stored.ObservedAt).After(stdtime.Time(firstStamp))).To(BeTrue())

		read, found, err := store.Get(ctx, first.SessionID)
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())
		Expect(read.Activity).To(Equal(pkg.IdleSessionRecordActivity))
		Expect(read.ObservedAt).To(Equal(stored.ObservedAt))

		// ⚠️ Exactly one entry for that id — two writes, not two records.
		all, err := store.List(ctx)
		Expect(err).To(BeNil())
		Expect(all).To(HaveLen(1))
		Expect(all[0].SessionID).To(Equal(first.SessionID))
	})

	It("reads the record back after the store is reloaded from disk", func() {
		stored, err := store.WriteObserved(ctx, record())
		Expect(err).To(BeNil())

		// A second store over the same directory is what a process restart sees.
		reloaded := pkg.NewSessionRecordStore(
			dir, clock(), libtime.Duration(0), pkg.NewAttentionChangeNotifier(),
		)
		read, found, err := reloaded.Get(ctx, stored.SessionID)
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())
		Expect(read.Activity).To(Equal(pkg.BusySessionRecordActivity))
		Expect(read.ObservedAt).To(Equal(stored.ObservedAt))
	})

	It("stamps observed_at from the store clock, ignoring the caller's value", func() {
		caller := record()
		caller.ObservedAt = libtime.NewDateTime(
			2020, stdtime.January, 1, 0, 0, 0, 0, stdtime.UTC,
		)
		stored, err := store.WriteObserved(ctx, caller)
		Expect(err).To(BeNil())
		Expect(stored.ObservedAt).To(Equal(libtime.DateTime(now)))
	})

	It("reports absent for a session id that was never written", func() {
		_, found, err := store.Get(ctx, "5f2a1c34-0000-4000-8000-0000000000ff")
		Expect(err).To(BeNil())
		Expect(found).To(BeFalse())
	})

	It("refuses a session id that cannot be a filename", func() {
		bad := record()
		bad.SessionID = "../escape"
		_, err := store.WriteObserved(ctx, bad)
		Expect(err).NotTo(BeNil())
		Expect(errors.Is(err, pkg.ErrInvalidSessionID)).To(BeTrue())
	})

	It("refuses an activity of `unknown`, which is a read verdict only", func() {
		bad := record()
		bad.Activity = pkg.UnknownSessionRecordActivity
		_, err := store.WriteObserved(ctx, bad)
		Expect(err).NotTo(BeNil())
	})

	It("signals subscribers on a successful write", func() {
		changes, unsubscribe := notifier.Subscribe()
		defer unsubscribe()

		_, err := store.WriteObserved(ctx, record())
		Expect(err).To(BeNil())

		Eventually(changes, stdtime.Second).Should(Receive())
	})

	It("signals nothing when the write is refused", func() {
		changes, unsubscribe := notifier.Subscribe()
		defer unsubscribe()

		bad := record()
		bad.SessionID = "../escape"
		_, err := store.WriteObserved(ctx, bad)
		Expect(err).NotTo(BeNil())

		Consistently(changes, 100*stdtime.Millisecond).ShouldNot(Receive())
	})
})

// SC3 lives here rather than in a handler test because the boundary is a
// property of the projection: `unknown` is derived at the read from the
// store-stamped `observed_at`, never stored.
var _ = Describe("Session record projection", func() {
	const window = libtime.Duration(60 * stdtime.Second)

	stamped := func(at stdtime.Time) pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID: "5f2a1c34-0000-4000-8000-000000000001",
			Activity:  pkg.BusySessionRecordActivity,
			ObservedAt: libtime.NewDateTime(
				at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), 0,
				stdtime.UTC,
			),
		}
	}

	It("returns the written activity one second inside the window", func() {
		at := stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
		read := stamped(at).Project(libtime.DateTime(at.Add(59*stdtime.Second)), window)
		Expect(read.Live).To(BeTrue())
		Expect(read.Activity).To(Equal(pkg.BusySessionRecordActivity))
	})

	It("returns `unknown` one second past the window", func() {
		at := stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
		read := stamped(at).Project(libtime.DateTime(at.Add(61*stdtime.Second)), window)
		Expect(read.Live).To(BeFalse())
		Expect(read.Activity).To(Equal(pkg.UnknownSessionRecordActivity))
	})

	It("never returns `idle` for a stale record", func() {
		at := stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
		idle := stamped(at)
		idle.Activity = pkg.IdleSessionRecordActivity
		read := idle.Project(libtime.DateTime(at.Add(10*stdtime.Minute)), window)
		Expect(read.Activity).NotTo(Equal(pkg.IdleSessionRecordActivity))
		Expect(read.Activity).To(Equal(pkg.UnknownSessionRecordActivity))
	})

	It("reports a future-dated record as not live", func() {
		at := stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
		read := stamped(at).Project(libtime.DateTime(at.Add(-5*stdtime.Second)), window)
		Expect(read.Live).To(BeFalse())
		Expect(read.Activity).To(Equal(pkg.UnknownSessionRecordActivity))
	})
})
