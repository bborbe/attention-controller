// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("unforwarded event file cache", func() {
	ctx := context.Background()

	openLine := func(ts float64, item string) string {
		return `{"type":"open","ts":` + fmt.Sprint(ts) + `,"item_id":"` + item +
			`","kind":"idle","event":"Stop","session_id":"s1","transcript":"/t.jsonl"}` + "\n"
	}

	writeFile := func(content string) string {
		path := filepath.Join(GinkgoT().TempDir(), "s1.events.jsonl")
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
		return path
	}

	readRecords := func(
		cache *unforwardedEventFileCache, path string, since float64,
	) []unforwardedEventRecord {
		fh, err := os.Open(path)
		Expect(err).To(BeNil())
		defer fh.Close()
		info, err := fh.Stat()
		Expect(err).To(BeNil())
		records, ok := cache.records(ctx, path, fh, info, since)
		Expect(ok).To(BeTrue())
		return records
	}

	It("reuses the cached records when the file is unchanged", func() {
		path := writeFile(openLine(1000, "a"))
		cache := newUnforwardedEventFileCache()
		Expect(readRecords(cache, path, 0)).To(HaveLen(1))

		// Same length, different bytes, same stamp: only a cache hit returns the
		// original record.
		info, err := os.Stat(path)
		Expect(err).To(BeNil())
		Expect(os.WriteFile(path, []byte(openLine(1000, "b")), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, info.ModTime(), info.ModTime())).To(Succeed())

		records := readRecords(cache, path, 0)
		Expect(records).To(HaveLen(1))
		Expect(records[0].ItemID).To(Equal("a"), "an unchanged stamp must not trigger a re-read")
	})

	It("reads only the appended lines when the file grew", func() {
		path := writeFile(openLine(1000, "a"))
		cache := newUnforwardedEventFileCache()
		Expect(readRecords(cache, path, 0)).To(HaveLen(1))

		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = fh.WriteString(openLine(2000, "b"))
		Expect(err).To(BeNil())
		Expect(fh.Close()).To(Succeed())

		records := readRecords(cache, path, 0)
		Expect(records).To(HaveLen(2))
		Expect(records[1].ItemID).To(Equal("b"))
	})

	It("drops records older than the window and keeps the newer ones", func() {
		path := writeFile(openLine(100, "old") + openLine(200, "new"))
		cache := newUnforwardedEventFileCache()

		records := readRecords(cache, path, 150)
		Expect(records).To(HaveLen(1))
		Expect(records[0].ItemID).To(Equal("new"))

		Expect(readRecords(cache, path, 150)).To(HaveLen(1))
	})

	It("re-reads in full when a grown file was rewritten", func() {
		path := writeFile(openLine(1000, "a"))
		cache := newUnforwardedEventFileCache()
		Expect(readRecords(cache, path, 0)).To(HaveLen(1))

		Expect(os.WriteFile(path, []byte(openLine(1000, "rewritten-longer")), 0o600)).To(Succeed())

		records := readRecords(cache, path, 0)
		Expect(records).To(HaveLen(1))
		Expect(records[0].ItemID).To(Equal("rewritten-longer"))
	})

	It("re-reads in full when the file shrank", func() {
		path := writeFile(openLine(1000, "a") + openLine(2000, "b"))
		cache := newUnforwardedEventFileCache()
		Expect(readRecords(cache, path, 0)).To(HaveLen(2))

		Expect(os.WriteFile(path, []byte(openLine(2000, "only")), 0o600)).To(Succeed())

		records := readRecords(cache, path, 0)
		Expect(records).To(HaveLen(1))
		Expect(records[0].ItemID).To(Equal("only"))
	})

	It("parses a numeric-string ts and ignores non-open lines", func() {
		path := writeFile(
			`{"type":"open","ts":"1000.5","item_id":"s","kind":"idle","event":"Stop"}` + "\n" +
				`{"type":"forward","ts":1001,"item_id":"f"}` + "\n",
		)
		cache := newUnforwardedEventFileCache()
		records := readRecords(cache, path, 0)
		Expect(records).To(HaveLen(1))
		Expect(float64(records[0].Ts)).To(Equal(1000.5))
	})

	It("prunes entries for files that no longer exist", func() {
		path := writeFile(openLine(1000, "a"))
		cache := newUnforwardedEventFileCache()
		Expect(readRecords(cache, path, 0)).To(HaveLen(1))
		cache.prune(map[string]bool{})

		Expect(cache.entries).To(BeEmpty())
		Expect(cache.total).To(Equal(0))
	})
})
