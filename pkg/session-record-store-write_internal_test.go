// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("sessionRecordStore write coalescing", func() {
	var ctx context.Context
	var dir string
	var store *sessionRecordStore
	var now stdtime.Time

	record := func() SessionRecord {
		return SessionRecord{
			SessionID:   "5f2a1c34-0000-4000-8000-000000000001",
			Role:        WorkerSessionRecordRole,
			SessionType: HeadlessSessionRecordSessionType,
			Activity:    BusySessionRecordActivity,
		}
	}

	onDisk := func(sessionID string) SessionRecord {
		content, err := os.ReadFile(filepath.Join(dir, sessionID+sessionRecordFileSuffix))
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		var record SessionRecord
		ExpectWithOffset(1, json.Unmarshal(content, &record)).To(Succeed())
		return record
	}

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		now = stdtime.Date(2026, 12, 20, 12, 0, 0, 0, stdtime.UTC)
		store = &sessionRecordStore{
			dir: dir,
			now: libtime.CurrentDateTimeGetterFunc(
				func() libtime.DateTime { return libtime.DateTime(now) },
			),
			retention: libtime.Duration(stdtime.Hour),
			notifier:  NewAttentionChangeNotifier(),
		}
	})

	It("defers the disk write of an unchanged record and flushes it on the tick", func() {
		first, err := store.WriteObserved(ctx, record())
		Expect(err).NotTo(HaveOccurred())

		now = now.Add(2 * stdtime.Second)
		second, err := store.WriteObserved(ctx, record())
		Expect(err).NotTo(HaveOccurred())
		Expect(stdtime.Time(second.ObservedAt).After(stdtime.Time(first.ObservedAt))).To(BeTrue())

		// The snapshot answers with the fresh stamp immediately.
		read, found, err := store.Get(ctx, record().SessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(read.ObservedAt).To(Equal(second.ObservedAt))

		// The durable copy still carries the earlier stamp.
		Expect(onDisk(record().SessionID).ObservedAt).To(Equal(first.ObservedAt))

		// Once the refresh interval has passed, the tick writes the deferred copy.
		now = now.Add(sessionRecordRefreshInterval)
		Expect(store.tick(ctx)).To(Succeed())
		Expect(onDisk(record().SessionID).ObservedAt).To(Equal(second.ObservedAt))
	})

	It("writes a changed record immediately, even inside the refresh interval", func() {
		_, err := store.WriteObserved(ctx, record())
		Expect(err).NotTo(HaveOccurred())

		now = now.Add(stdtime.Second)
		changed := record()
		changed.Activity = IdleSessionRecordActivity
		stored, err := store.WriteObserved(ctx, changed)
		Expect(err).NotTo(HaveOccurred())

		Expect(onDisk(changed.SessionID).Activity).To(Equal(IdleSessionRecordActivity))
		Expect(onDisk(changed.SessionID).ObservedAt).To(Equal(stored.ObservedAt))
	})

	It("keeps a deferred record in the snapshot when a tick scans the directory", func() {
		_, err := store.WriteObserved(ctx, record())
		Expect(err).NotTo(HaveOccurred())

		now = now.Add(stdtime.Second)
		deferred, err := store.WriteObserved(ctx, record())
		Expect(err).NotTo(HaveOccurred())

		// The tick runs before the refresh interval has passed: the scan cannot
		// see the deferred record on disk, so the snapshot must keep it. List
		// reads the snapshot (not pending), so a missing pending merge fails here.
		Expect(store.tick(ctx)).To(Succeed())
		all, err := store.List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(all).To(HaveLen(1))
		Expect(all[0].ObservedAt).To(Equal(deferred.ObservedAt))
	})

	It("flushes a deferred record when Run stops", func() {
		first, err := store.WriteObserved(ctx, record())
		Expect(err).NotTo(HaveOccurred())

		now = now.Add(stdtime.Second)
		deferred, err := store.WriteObserved(ctx, record())
		Expect(err).NotTo(HaveOccurred())
		Expect(onDisk(record().SessionID).ObservedAt).To(Equal(first.ObservedAt))

		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			Expect(store.Run(runCtx)).To(Succeed())
		}()
		cancel()
		Eventually(done, stdtime.Second).Should(BeClosed())
		Expect(onDisk(record().SessionID).ObservedAt).To(Equal(deferred.ObservedAt))
	})

	It("keeps a write accepted during a directory scan over the stale scanned copy", func() {
		first, err := store.WriteObserved(ctx, record())
		Expect(err).NotTo(HaveOccurred())

		now = now.Add(stdtime.Second)
		changed := record()
		changed.Activity = IdleSessionRecordActivity
		stored, err := store.WriteObserved(ctx, changed)
		Expect(err).NotTo(HaveOccurred())

		// Simulate a scan that read the file before the second write: seed the
		// read cache with the old record under the CURRENT file stamp so
		// readAll returns the stale copy.
		store.cacheMu.Lock()
		current := store.cache[record().SessionID+sessionRecordFileSuffix].stamp
		store.cache[record().SessionID+sessionRecordFileSuffix] = sessionRecordCacheEntry{
			stamp:  current,
			record: first,
			valid:  true,
		}
		store.cacheMu.Unlock()

		// The tick's scan returns the stale copy; the merge of the store's own
		// accepted writes must keep the newer record in the snapshot.
		Expect(store.tick(ctx)).To(Succeed())
		read, found, err := store.Get(ctx, record().SessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(read.Activity).To(Equal(IdleSessionRecordActivity))
		Expect(read.ObservedAt).To(Equal(stored.ObservedAt))
	})

	It("compares records by value across every field", func() {
		left := SessionRecord{
			SessionID: "s1",
			Activity:  BusySessionRecordActivity,
			Question: &SessionRecordQuestion{
				ID:      "q1",
				Kind:    PermissionSessionRecordQuestionKind,
				Options: []string{"a", "b"},
			},
			Location:   &SessionRecordLocation{Host: LocalSessionRecordLocationHost, Pane: "1"},
			Closed:     &SessionRecordClosed{QuestionID: "q0", By: "pane"},
			ObservedAt: libtime.DateTime(now),
		}
		right := left
		Expect(sameSessionRecord(left, right)).To(BeTrue())
		Expect(sameSessionRecordContent(left, right)).To(BeTrue())

		changed := left
		changed.Question = &SessionRecordQuestion{
			ID:      "q1",
			Kind:    PermissionSessionRecordQuestionKind,
			Options: []string{"a", "c"},
		}
		Expect(sameSessionRecordContent(left, changed)).To(BeFalse())
		Expect(sameSessionRecord(left, changed)).To(BeFalse())

		later := left
		later.ObservedAt = libtime.DateTime(now.Add(stdtime.Second))
		Expect(sameSessionRecordContent(left, later)).To(BeTrue())
		Expect(sameSessionRecord(left, later)).To(BeFalse())
	})
})
