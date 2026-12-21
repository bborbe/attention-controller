// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("who-needs-me cached directory listing", func() {
	var ctx context.Context
	var now time.Time

	BeforeEach(func() {
		ctx = context.Background()
		now = time.Unix(1765000000, 0)
	})

	It("reuses the directory scan within the TTL and rescans once the TTL expires", func() {
		stateDir := GinkgoT().TempDir()
		writeLatencyFile(filepath.Join(stateDir, "s1.events.jsonl"), "x")
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		scans := 0
		orig := reader.caches.scanDir
		reader.caches.scanDir = func(ctx context.Context, dir string) ([]dirScanEntry, error) {
			scans++
			return orig(ctx, dir)
		}

		first := reader.caches.cachedDirEntries(ctx, stateDir, now)
		Expect(first).To(HaveLen(1))
		Expect(scans).To(Equal(1))

		second := reader.caches.cachedDirEntries(ctx, stateDir, now.Add(time.Second))
		Expect(second).To(HaveLen(1))
		Expect(scans).To(Equal(1), "unchanged directory within the TTL is not rescanned")

		// A new entry moves the directory mtime, but the cache is bounded by the
		// TTL alone: the state directory's mtime moves on almost every event-log
		// or marker create, so an mtime-keyed cache paid a ~9k-entry scan per read.
		writeLatencyFile(filepath.Join(stateDir, "s2.events.jsonl"), "y")
		moved := now.Add(2 * time.Second)
		Expect(os.Chtimes(stateDir, moved, moved)).To(Succeed())
		third := reader.caches.cachedDirEntries(ctx, stateDir, now.Add(time.Second))
		Expect(third).To(HaveLen(1))
		Expect(scans).To(Equal(1), "a moved directory mtime does not rescan before the TTL")

		// An in-place content change moves no directory mtime: the TTL refreshes.
		writeLatencyFile(filepath.Join(stateDir, "s2.events.jsonl"), "yy")
		fourth := reader.caches.cachedDirEntries(
			ctx, stateDir, now.Add(whoNeedsMeDirCacheTTL+time.Second),
		)
		Expect(fourth).To(HaveLen(2))
		Expect(scans).To(Equal(2))
	})

	It("loads event logs from the cached listing and sees appended and new records", func() {
		stateDir := GinkgoT().TempDir()
		path := filepath.Join(stateDir, "s1.events.jsonl")
		writeLatencyFile(path, latencyEvent("s1", "a1", "", "gate", now.Unix())+"\n")
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		scans := 0
		orig := reader.caches.scanDir
		reader.caches.scanDir = func(ctx context.Context, dir string) ([]dirScanEntry, error) {
			scans++
			return orig(ctx, dir)
		}

		Expect(reader.loadNeeds(ctx, now, nil, false)).To(HaveLen(1))
		Expect(scans).To(Equal(1))
		Expect(reader.loadNeeds(ctx, now, nil, false)).To(HaveLen(1))
		Expect(scans).To(Equal(1), "a second read reuses the cached listing")

		// Appending to an existing file moves no directory mtime; the per-file fold
		// cache still keys on the file's own size+mtime, so the record is seen now.
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = f.WriteString(latencyEvent("s1", "a2", "", "gate2", now.Unix()+1) + "\n")
		Expect(err).To(BeNil())
		Expect(f.Close()).To(Succeed())
		Expect(reader.loadNeeds(ctx, now, nil, false)).To(HaveLen(2))
		Expect(scans).To(Equal(1), "an append to an existing file needs no rescan")

		// A new event log is picked up on the first read after the TTL expires.
		writeLatencyFile(
			filepath.Join(stateDir, "s2.events.jsonl"),
			latencyEvent("s2", "b1", "", "new gate", now.Unix())+"\n",
		)
		moved := now.Add(5 * time.Second)
		Expect(os.Chtimes(stateDir, moved, moved)).To(Succeed())
		later := now.Add(whoNeedsMeDirCacheTTL + time.Second)
		Expect(reader.loadNeeds(ctx, later, nil, false)).To(HaveLen(3))
		Expect(scans).To(Equal(2))
	})

	It("bounds a stale scanned mtime to the TTL for an old event log modified in place", func() {
		stateDir := GinkgoT().TempDir()
		path := filepath.Join(stateDir, "s-old.events.jsonl")
		writeLatencyFile(
			path,
			latencyEvent("s-old", "a1", "", "old gate", now.Add(-48*time.Hour).Unix())+"\n",
		)
		old := now.Add(-48 * time.Hour)
		Expect(os.Chtimes(path, old, old)).To(Succeed())
		dirTime := now.Add(-48 * time.Hour)
		Expect(os.Chtimes(stateDir, dirTime, dirTime)).To(Succeed())
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		Expect(reader.loadNeeds(ctx, now, nil, true)).To(BeEmpty())

		// Append a fresh record in place: the directory mtime does not move, so the
		// cached listing's old file mtime still excludes it until the TTL expires.
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = f.WriteString(latencyEvent("s-old", "a2", "", "new gate", now.Unix()) + "\n")
		Expect(err).To(BeNil())
		Expect(f.Close()).To(Succeed())
		Expect(os.Chtimes(path, now, now)).To(Succeed())
		Expect(reader.loadNeeds(ctx, now, nil, true)).To(BeEmpty(),
			"within the TTL the cached scan still reports the old mtime")
		Expect(reader.loadNeeds(ctx, now.Add(whoNeedsMeDirCacheTTL+time.Second), nil, true)).
			To(HaveLen(2), "after the TTL the scan refreshes the in-place mtime")
	})

	It("loads tool markers from the cached listing", func() {
		stateDir := GinkgoT().TempDir()
		writeLatencyFile(
			filepath.Join(stateDir, "s1.tool.json"),
			latencyEvent("s1", "t1", "", "bash", now.Unix()),
		)
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		scans := 0
		orig := reader.caches.scanDir
		reader.caches.scanDir = func(ctx context.Context, dir string) ([]dirScanEntry, error) {
			scans++
			return orig(ctx, dir)
		}

		Expect(reader.loadTools(ctx, now)).To(HaveLen(1))
		Expect(reader.loadTools(ctx, now)).To(HaveLen(1))
		Expect(scans).To(Equal(1))
	})

	It("does not cache a failed directory scan", func() {
		stateDir := GinkgoT().TempDir()
		writeLatencyFile(
			filepath.Join(stateDir, "s1.events.jsonl"),
			latencyEvent("s1", "a1", "", "gate", now.Unix())+"\n",
		)
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		orig := reader.caches.scanDir
		calls := 0
		reader.caches.scanDir = func(ctx context.Context, dir string) ([]dirScanEntry, error) {
			calls++
			if calls == 1 {
				return nil, stderrors.New("scan failed")
			}
			return orig(ctx, dir)
		}

		Expect(reader.loadNeeds(ctx, now, nil, false)).To(BeEmpty())
		Expect(reader.loadNeeds(ctx, now, nil, false)).To(HaveLen(1))
		Expect(calls).To(Equal(2))
	})

	It("reuses the listing the event-ingest full pass took instead of scanning", func() {
		stateDir := GinkgoT().TempDir()
		writeLatencyFile(
			filepath.Join(stateDir, "s1.events.jsonl"),
			latencyEvent("s1", "a1", "", "gate", now.Unix())+"\n",
		)
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		scans := 0
		orig := reader.caches.scanDir
		reader.caches.scanDir = func(ctx context.Context, dir string) ([]dirScanEntry, error) {
			scans++
			return orig(ctx, dir)
		}

		// The event-ingest full pass refreshes the shared listing.
		_, _, err := sharedStateDirListing(stateDir).refresh(ctx, stateDir, now, nil)
		Expect(err).To(BeNil())

		Expect(reader.loadNeeds(ctx, now.Add(time.Second), nil, false)).To(HaveLen(1))
		Expect(scans).To(Equal(0),
			"a request inside the full-pass listing's age must not scan the directory")
	})

	It("sees an event log named in hot.jsonl created after the listing was taken", func() {
		stateDir := GinkgoT().TempDir()
		writeLatencyFile(
			filepath.Join(stateDir, "s1.events.jsonl"),
			latencyEvent("s1", "a1", "", "gate", now.Unix())+"\n",
		)
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		scans := 0
		orig := reader.caches.scanDir
		reader.caches.scanDir = func(ctx context.Context, dir string) ([]dirScanEntry, error) {
			scans++
			return orig(ctx, dir)
		}
		_, _, err := sharedStateDirListing(stateDir).refresh(ctx, stateDir, now, nil)
		Expect(err).To(BeNil())

		writeLatencyFile(
			filepath.Join(stateDir, "s2.events.jsonl"),
			latencyEvent("s2", "b1", "", "new gate", now.Unix())+"\n",
		)
		writeLatencyFile(
			filepath.Join(stateDir, eventIngestHotIndexFile),
			fmt.Sprintf(`{"session_id":"s2","ts":%d}`+"\n", now.Unix()),
		)

		Expect(reader.loadNeeds(ctx, now.Add(time.Second), nil, false)).To(HaveLen(2))
		Expect(scans).To(Equal(0),
			"the hot index merge must stat only the named log, not rescan the directory")
	})

	It("ignores a hot.jsonl session id that could escape the state dir", func() {
		stateDir := GinkgoT().TempDir()
		outsideDir := GinkgoT().TempDir()
		writeLatencyFile(
			filepath.Join(outsideDir, "outside.events.jsonl"),
			latencyEvent("evil", "e1", "", "gate", now.Unix())+"\n",
		)
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		scans := 0
		orig := reader.caches.scanDir
		reader.caches.scanDir = func(ctx context.Context, dir string) ([]dirScanEntry, error) {
			scans++
			return orig(ctx, dir)
		}
		_, _, err := sharedStateDirListing(stateDir).refresh(ctx, stateDir, now, nil)
		Expect(err).To(BeNil())

		writeLatencyFile(
			filepath.Join(stateDir, eventIngestHotIndexFile),
			fmt.Sprintf(
				`{"session_id":"../%s/outside","ts":%d}`+"\n",
				filepath.Base(outsideDir),
				now.Unix(),
			),
		)

		Expect(reader.loadNeeds(ctx, now.Add(time.Second), nil, false)).To(BeEmpty(),
			"a traversal session id must never become a file path")
		Expect(scans).To(Equal(0))
	})
})
