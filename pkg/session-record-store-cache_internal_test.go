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

var _ = Describe("sessionRecordStore readAll cache", func() {
	var ctx context.Context
	var dir string
	var store *sessionRecordStore
	var stamp stdtime.Time

	recordContent := func(sessionID string, activity SessionRecordActivity) []byte {
		content, err := json.Marshal(SessionRecord{
			SessionID: sessionID,
			Activity:  activity,
			ObservedAt: libtime.NewDateTime(
				2026, stdtime.December, 11, 9, 0, 0, 0, stdtime.UTC,
			),
		})
		Expect(err).NotTo(HaveOccurred())
		return content
	}

	write := func(name string, content []byte) {
		path := filepath.Join(dir, name)
		Expect(os.WriteFile(path, content, 0o600)).To(Succeed())
		Expect(os.Chtimes(path, stamp, stamp)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		stamp = stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
		store = &sessionRecordStore{
			dir:       dir,
			now:       libtime.NewCurrentDateTime(),
			retention: libtime.Duration(0),
			notifier:  NewAttentionChangeNotifier(),
		}
	})

	It("reuses a cached record when size and modTime are unchanged", func() {
		first := recordContent("session-a", BusySessionRecordActivity)
		write("a.json", first)
		rows, err := store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveKey("session-a"))

		// Same size (session-a/busy vs session-b/idle) and same mtime: the stamp
		// is unchanged, so the cached record is returned without a re-read.
		second := recordContent("session-b", IdleSessionRecordActivity)
		Expect(second).To(HaveLen(len(first)))
		write("a.json", second)
		rows, err = store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveKey("session-a"))
		Expect(rows).NotTo(HaveKey("session-b"))
	})

	It("re-reads a file whose modTime changed", func() {
		write("a.json", recordContent("session-a", BusySessionRecordActivity))
		_, err := store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())

		stamp = stamp.Add(stdtime.Second)
		write("a.json", recordContent("session-b", IdleSessionRecordActivity))
		rows, err := store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveKey("session-b"))
		Expect(rows).NotTo(HaveKey("session-a"))
	})

	It("re-reads a file whose size changed even with the same modTime", func() {
		write("a.json", recordContent("session-a", BusySessionRecordActivity))
		_, err := store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())

		write("a.json", recordContent("session-aa", BusySessionRecordActivity))
		rows, err := store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveKey("session-aa"))
		Expect(rows).NotTo(HaveKey("session-a"))
	})

	It("drops cached entries whose file vanished and adds new files", func() {
		write("a.json", recordContent("session-a", BusySessionRecordActivity))
		write("b.json", recordContent("session-b", BusySessionRecordActivity))
		rows, err := store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveLen(2))
		Expect(store.cache).To(HaveKey("a.json"))

		Expect(os.Remove(filepath.Join(dir, "a.json"))).To(Succeed())
		write("c.json", recordContent("session-c", BusySessionRecordActivity))
		rows, err = store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveLen(2))
		Expect(rows).To(HaveKey("session-b"))
		Expect(rows).To(HaveKey("session-c"))
		Expect(store.cache).NotTo(HaveKey("a.json"))
	})

	It("still prunes records past the retention bound in tick", func() {
		now := stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
		store.now = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(now)
		})
		store.retention = libtime.Duration(stdtime.Minute)
		old := SessionRecord{
			SessionID: "session-old",
			Activity:  BusySessionRecordActivity,
			ObservedAt: libtime.NewDateTime(
				2026, stdtime.December, 11, 7, 0, 0, 0, stdtime.UTC,
			),
		}
		content, err := json.Marshal(old)
		Expect(err).NotTo(HaveOccurred())
		write("session-old.json", content)

		Expect(store.tick(ctx)).To(Succeed())
		Expect(store.rows).To(BeEmpty())
		_, statErr := os.Stat(filepath.Join(dir, "session-old.json"))
		Expect(os.IsNotExist(statErr)).To(BeTrue())

		rows, err := store.readAll(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(BeEmpty())
		Expect(store.cache).NotTo(HaveKey("session-old.json"))
	})
})
