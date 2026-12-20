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
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("eventIngestJob bulk stat skip", func() {
	var ctx context.Context
	var stateDir string
	var sink *ingestWatcherSink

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

	BeforeEach(func() {
		ctx = context.Background()
		stateDir = GinkgoT().TempDir()
		sink = &ingestWatcherSink{}
	})

	It("skips a file whose size equals its cursor and ingests only the grown tail", func() {
		unchanged := record("unchanged", 100)
		oldLine := record("old", 100)
		newLine := record("new", 101)
		writeFile("unchanged.events.jsonl", unchanged)
		writeFile("grown.events.jsonl", oldLine+newLine)
		writeCursors(map[string]int64{
			"unchanged.events.jsonl": int64(len(unchanged)),
			"grown.events.jsonl":     int64(len(oldLine)),
		})

		job := NewEventIngestJob(stateDir, sink, nil, stdtime.Hour)
		Expect(job.IngestOnce(ctx)).To(Succeed())

		Expect(sink.openedItems()).To(Equal([]string{"new"}))

		// A second pass sees both files at their cursors and reads neither.
		Expect(job.IngestOnce(ctx)).To(Succeed())
		Expect(sink.openedItems()).To(Equal([]string{"new"}))
	})

	It("does not stat or open a file whose scanned size equals its cursor", func() {
		// A directory named like an event log cannot be read as a file: if
		// ingestFile runs, the read fails and the name lands in failed. With a
		// scanned size equal to the cursor it is skipped before ingestFile, so
		// the pass reports no failure.
		Expect(os.Mkdir(filepath.Join(stateDir, "blocked.events.jsonl"), 0o755)).To(Succeed())
		writeCursors(map[string]int64{"blocked.events.jsonl": 0})

		job := &eventIngestJob{stateDir: stateDir, sink: sink, interval: stdtime.Hour}
		failed, _, err := job.ingestPass(
			ctx,
			[]string{"blocked.events.jsonl"},
			map[string]int64{"blocked.events.jsonl": 0},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(BeEmpty())

		// The control: a scanned size differing from the cursor reaches
		// ingestFile, which fails to read the directory.
		failed, _, err = job.ingestPass(
			ctx,
			[]string{"blocked.events.jsonl"},
			map[string]int64{"blocked.events.jsonl": 1},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(Equal([]string{"blocked.events.jsonl"}))
	})
})
