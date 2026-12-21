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

	"github.com/bborbe/errors"
	"github.com/bborbe/validation"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The ingest tails every event log every two seconds. On 2026-11-16 that was
// 6676 files and 162 MB, and reading each in full to discover that nothing had
// been appended was 55% of the process's allocation and 17% of its CPU. These
// specs pin the property that made the read cheap: a file already at its cursor
// is not read at all, and a file that grew is read from the cursor rather than
// from the beginning.
var _ = Describe("readRootFileFrom", func() {
	var dir string

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
	})

	write := func(name string, body string) {
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)).To(Succeed())
	}

	read := func(name string, offset int64) ([]byte, int64, error) {
		root, err := os.OpenRoot(dir)
		Expect(err).To(BeNil())
		defer func() { Expect(root.Close()).To(Succeed()) }()
		return readRootFileFrom(root, name, offset)
	}

	It("reads nothing from a file already at its cursor", func() {
		write("a.events.jsonl", "one\ntwo\n")
		content, start, err := read("a.events.jsonl", int64(len("one\ntwo\n")))
		Expect(err).To(BeNil())
		// The whole point: no content, and the cursor unmoved. A read that
		// returned the file again would satisfy the "no new records" assertion
		// below while still paying for the bytes.
		Expect(content).To(BeEmpty())
		Expect(start).To(Equal(int64(len("one\ntwo\n"))))
	})

	It("reads only the bytes appended past the cursor", func() {
		write("a.events.jsonl", "one\ntwo\n")
		content, start, err := read("a.events.jsonl", int64(len("one\n")))
		Expect(err).To(BeNil())
		Expect(string(content)).To(Equal("two\n"))
		// start is what the caller measures record offsets from, so it must be
		// the cursor, not zero.
		Expect(start).To(Equal(int64(len("one\n"))))
	})

	It("re-reads from the beginning when the file is shorter than the cursor", func() {
		write("a.events.jsonl", "one\n")
		content, start, err := read("a.events.jsonl", 4096)
		Expect(err).To(BeNil())
		// A truncated or replaced log: start 0 is how the caller learns it
		// rewound, and applies the settled-ts mark to what it re-reads.
		Expect(start).To(Equal(int64(0)))
		Expect(string(content)).To(Equal("one\n"))
	})

	It("reads the whole file when the cursor is zero", func() {
		write("a.events.jsonl", "one\ntwo\n")
		content, start, err := read("a.events.jsonl", 0)
		Expect(err).To(BeNil())
		Expect(start).To(Equal(int64(0)))
		Expect(string(content)).To(Equal("one\ntwo\n"))
	})
})

// The job is the only writer of its cursor file, so the parsed cursors stay in
// memory across passes: re-reading and unmarshalling the file on every 2 s tick
// was 0.07 s per 30 s of CPU (measured 2026-12-20).
var _ = Describe("eventIngestJob cursor cache", func() {
	var ctx context.Context
	var stateDir string
	var sink *ingestWatcherSink

	write := func(name, content string) {
		Expect(os.WriteFile(filepath.Join(stateDir, name), []byte(content), 0o600)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		stateDir = GinkgoT().TempDir()
		sink = &ingestWatcherSink{}
	})

	It("keeps the parsed cursors in memory instead of re-reading the file every pass", func() {
		line := `{"item_id":"i1","session_id":"s1","type":"open","kind":"permission","ts":100}` + "\n"
		write("s1.events.jsonl", line)
		body, err := json.Marshal(eventIngestCursors{
			Offsets: map[string]int64{"s1.events.jsonl": int64(len(line))},
			Marks:   map[string]float64{},
		})
		Expect(err).NotTo(HaveOccurred())
		write(eventIngestCursorFile, string(body))

		job := NewEventIngestJob(stateDir, sink, nil, stdtime.Hour)
		Expect(job.IngestOnce(ctx)).To(Succeed())
		Expect(sink.openedItems()).To(BeEmpty())

		// A rewrite of the cursor file on disk is not re-read: the in-memory
		// cursors are authoritative for this job.
		write(eventIngestCursorFile, `{"offsets":{},"marks":{}}`)
		Expect(job.IngestOnce(ctx)).To(Succeed())
		Expect(sink.openedItems()).To(BeEmpty())
	})

	It("retries a transient cursor read error instead of latching empty cursors", func() {
		line := `{"item_id":"i1","session_id":"s1","type":"open","kind":"permission","ts":100}` + "\n"
		write("s1.events.jsonl", line)
		// A directory where the cursor file belongs makes the read fail
		// transiently (EISDIR, not "absent").
		Expect(os.Mkdir(filepath.Join(stateDir, eventIngestCursorFile), 0o755)).To(Succeed())

		job := NewEventIngestJob(stateDir, sink, nil, stdtime.Hour)
		Expect(job.IngestOnce(ctx)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"i1"}))

		// The cursor file becomes readable: the next pass must load it and see
		// the event log already at its cursor, not re-forward the record.
		Expect(os.Remove(filepath.Join(stateDir, eventIngestCursorFile))).To(Succeed())
		body, err := json.Marshal(eventIngestCursors{
			Offsets: map[string]int64{"s1.events.jsonl": int64(len(line))},
			Marks:   map[string]float64{},
		})
		Expect(err).NotTo(HaveOccurred())
		write(eventIngestCursorFile, string(body))
		Expect(job.IngestOnce(ctx)).To(Succeed())
		Expect(sink.openedItems()).To(HaveLen(1))
	})

	It("saves the cursor file at most once per save interval", func() {
		line := `{"item_id":"i1","session_id":"s1","type":"open","kind":"permission","ts":100}` + "\n"
		write("s1.events.jsonl", line)
		readOffsets := func() int64 {
			content, err := os.ReadFile(filepath.Join(stateDir, eventIngestCursorFile))
			ExpectWithOffset(1, err).NotTo(HaveOccurred())
			var cursors eventIngestCursors
			ExpectWithOffset(1, json.Unmarshal(content, &cursors)).To(Succeed())
			return cursors.Offsets["s1.events.jsonl"]
		}

		job, ok := NewEventIngestJob(stateDir, sink, nil, stdtime.Hour).(*eventIngestJob)
		Expect(ok).To(BeTrue())
		Expect(job.IngestOnce(ctx)).To(Succeed())
		Expect(readOffsets()).To(Equal(int64(len(line))), "the first advance writes at once")

		// A second advance inside the interval stays in memory: the file keeps
		// the earlier cursor.
		line2 := `{"item_id":"i2","session_id":"s1","type":"open","kind":"permission","ts":101}` + "\n"
		write("s1.events.jsonl", line+line2)
		Expect(job.IngestOnce(ctx)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"i1", "i2"}))
		Expect(readOffsets()).To(Equal(int64(len(line))))

		// Once the interval has passed, the next pass writes the full set.
		job.saveMu.Lock()
		job.cursorsSavedAt = stdtime.Now().Add(-eventIngestCursorSaveInterval - stdtime.Second)
		job.saveMu.Unlock()
		Expect(job.IngestOnce(ctx)).To(Succeed())
		Expect(readOffsets()).To(Equal(int64(len(line) + len(line2))))
	})
})

// isPermanentIngestError is the gate that decides whether the cursor may move
// past a record. Getting it wrong in one direction re-reads and re-pushes a
// record forever; in the other it silently drops work that could still land.
var _ = Describe("isPermanentIngestError", func() {
	It("treats the sink's own schema rejection as permanent", func() {
		err := errors.Wrap(
			context.Background(),
			validation.Error,
			"validate push request failed",
		)
		Expect(isPermanentIngestError(err)).To(BeTrue())
	})

	It("treats an unrecognised failure as retryable", func() {
		// A store outage must never advance a cursor past work that has not
		// landed, so anything that is not a declared validation failure retries.
		err := errors.New(context.Background(), "store unavailable")
		Expect(isPermanentIngestError(err)).To(BeFalse())
	})
})
