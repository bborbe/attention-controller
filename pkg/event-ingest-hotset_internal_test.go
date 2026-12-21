// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The full bulk scan of the attention state directory costs ~75 ms, so the 2 s
// tick must not run it on every tick. These specs pin the hot-set contract that
// replaces it: the tick stats only recently active logs, a hot log that grew is
// ingested, a cold log modified later waits for the next full scan, and the
// full scan still runs on the backstop.
var _ = Describe("eventIngestJob hot set", func() {
	var ctx context.Context
	var stateDir string
	var sink *ingestWatcherSink
	var job *eventIngestJob

	record := func(id string, ts int) string {
		return fmt.Sprintf(
			`{"item_id":%q,"session_id":"s1","type":"open","kind":"permission","ts":%d}`+"\n",
			id,
			ts,
		)
	}

	writeFile := func(name string, content string) {
		Expect(
			os.WriteFile(filepath.Join(stateDir, name), []byte(content), 0o600),
		).To(Succeed())
	}

	writeCursors := func(offsets map[string]int64) {
		body, err := json.Marshal(eventIngestCursors{
			Offsets: offsets,
			Marks:   map[string]float64{},
		})
		Expect(err).NotTo(HaveOccurred())
		writeFile(eventIngestCursorFile, string(body))
	}

	setModTime := func(name string, modTime time.Time) {
		Expect(os.Chtimes(filepath.Join(stateDir, name), modTime, modTime)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		stateDir = GinkgoT().TempDir()
		sink = &ingestWatcherSink{}
		job = &eventIngestJob{stateDir: stateDir, sink: sink, interval: time.Hour}
	})

	It("stats only the hot set and does not re-read a cold file", func() {
		hotLine := record("hot", 100)
		coldLine := record("cold", 100)
		writeFile("hot.events.jsonl", hotLine)
		writeFile("cold.events.jsonl", coldLine)
		// cold is already fully read and its mtime is old, so the full pass
		// leaves it out of the hot set.
		writeCursors(map[string]int64{"cold.events.jsonl": int64(len(coldLine))})
		setModTime("cold.events.jsonl", time.Now().Add(-2*time.Hour))

		state := newEventIngestRunState()
		Expect(job.fullPass(ctx, state)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"hot"}))
		Expect(state.hot).To(HaveKey("hot.events.jsonl"))
		Expect(state.hot).NotTo(HaveKey("cold.events.jsonl"))

		// The cold file changes after the full pass, so its size now differs
		// from its cursor — but it is not hot, so the tick must not read it.
		writeFile("cold.events.jsonl", record("cold2", 101))
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"hot"}))
	})

	It("ingests a hot file that grew on the next tick without a full scan", func() {
		writeFile("hot.events.jsonl", record("a", 100))
		state := newEventIngestRunState()
		Expect(job.fullPass(ctx, state)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"a"}))
		Expect(state.hot).To(HaveKey("hot.events.jsonl"))
		lastFull := state.lastFull

		writeFile("hot.events.jsonl", record("a", 100)+record("b", 101))
		Expect(job.tick(ctx, state, false)).To(Succeed())

		Expect(sink.openedItems()).To(Equal([]string{"a", "b"}))
		Expect(state.lastFull).To(Equal(lastFull))
	})

	It("picks up a cold file modified later on the next full scan", func() {
		coldLine := record("cold", 100)
		writeFile("cold.events.jsonl", coldLine)
		writeCursors(map[string]int64{"cold.events.jsonl": int64(len(coldLine))})
		setModTime("cold.events.jsonl", time.Now().Add(-2*time.Hour))

		state := newEventIngestRunState()
		Expect(job.fullPass(ctx, state)).To(Succeed())
		Expect(sink.openedItems()).To(BeEmpty())
		Expect(state.hot).NotTo(HaveKey("cold.events.jsonl"))

		writeFile("cold.events.jsonl", coldLine+record("cold2", 101))
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(BeEmpty())

		state.lastFull = time.Now().Add(-eventIngestFullPassInterval - time.Second)
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"cold2"}))
	})

	It("ingests a cold file named by the hot index on the next tick", func() {
		coldLine := record("cold", 100)
		writeFile("cold.events.jsonl", coldLine)
		writeCursors(map[string]int64{"cold.events.jsonl": int64(len(coldLine))})
		setModTime("cold.events.jsonl", time.Now().Add(-2*time.Hour))

		state := newEventIngestRunState()
		Expect(job.fullPass(ctx, state)).To(Succeed())
		Expect(sink.openedItems()).To(BeEmpty())
		Expect(state.hot).NotTo(HaveKey("cold.events.jsonl"))

		// The hook writer appends the event line and then the hot-index line
		// naming the session. The tick reads the index and ingests the cold log
		// without waiting for the 60 s full scan.
		writeFile("cold.events.jsonl", coldLine+record("cold2", 101))
		writeFile(eventIngestHotIndexFile, `{"session_id":"cold","ts":101}`+"\n")
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"cold2"}))

		// The index line is consumed once: the next tick sees no new line.
		writeFile("cold.events.jsonl", coldLine+record("cold2", 101)+record("cold3", 102))
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"cold2"}))
	})

	It(
		"stats the hot set once per hot-scan interval and ingests hot-index names every tick",
		func() {
			writeFile("hot.events.jsonl", record("a", 100))
			state := newEventIngestRunState()
			Expect(job.fullPass(ctx, state)).To(Succeed())
			Expect(sink.openedItems()).To(Equal([]string{"a"}))

			// The first tick after a full pass stats the hot set (lastHotScan unset).
			Expect(job.tick(ctx, state, false)).To(Succeed())
			Expect(state.lastHotScan).NotTo(BeZero())

			// A hot-set file that grows inside the interval is not seen yet...
			writeFile("hot.events.jsonl", record("a", 100)+record("b", 101))
			Expect(job.tick(ctx, state, false)).To(Succeed())
			Expect(sink.openedItems()).To(Equal([]string{"a"}))

			// ...until the interval elapses.
			state.lastHotScan = time.Now().Add(-eventIngestHotScanInterval - time.Second)
			Expect(job.tick(ctx, state, false)).To(Succeed())
			Expect(sink.openedItems()).To(Equal([]string{"a", "b"}))
		},
	)

	It("ingests a hot-index name on a tick that does not scan the hot set", func() {
		writeFile("s1.events.jsonl", record("a", 100))
		state := newEventIngestRunState()
		Expect(job.fullPass(ctx, state)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"a"}))
		// A hot scan runs on this tick, setting lastHotScan.
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(state.lastHotScan).NotTo(BeZero())

		// The next tick does not scan the hot set; the hot-index line still
		// brings the new record in.
		writeFile("s1.events.jsonl", record("a", 100)+record("b", 101))
		writeFile(eventIngestHotIndexFile, `{"session_id":"s1","ts":101}`+"\n")
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"a", "b"}))
	})

	It("ignores a hot-index line that names no valid session", func() {
		writeFile("s1.events.jsonl", record("a", 100))
		state := newEventIngestRunState()
		Expect(job.fullPass(ctx, state)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"a"}))

		writeFile(eventIngestHotIndexFile, `{"session_id":"../escape","ts":101}`+"\n")
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"a"}))
	})

	It("runs a full pass on the backstop to pick up a newly created log", func() {
		writeFile("s1.events.jsonl", record("a", 100))
		state := newEventIngestRunState()
		Expect(job.fullPass(ctx, state)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"a"}))

		// A newly created log is not in the hot set, so a plain tick misses it.
		writeFile("s2.events.jsonl", record("b", 100))
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"a"}))

		state.lastFull = time.Now().Add(-eventIngestFullPassInterval - time.Second)
		Expect(job.tick(ctx, state, false)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"a", "b"}))
		Expect(state.lastFull).To(BeTemporally("~", time.Now(), time.Second))
	})
})
