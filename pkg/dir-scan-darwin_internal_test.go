// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin

package pkg

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"sort"
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("bulk directory scan", func() {
	var ctx context.Context
	var dir string
	var stamp stdtime.Time

	writeFile := func(rel string, content string) {
		path := filepath.Join(dir, rel)
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, stamp, stamp)).To(Succeed())
	}

	entriesByName := func(entries []dirScanEntry) map[string]dirScanEntry {
		result := make(map[string]dirScanEntry, len(entries))
		for _, entry := range entries {
			result[entry.Name] = entry
		}
		return result
	}

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		stamp = stdtime.Date(2026, 12, 18, 10, 0, 0, 123456789, stdtime.UTC)
		writeFile("a.events.jsonl", "one\ntwo\n")
		writeFile("b.json", `{"session_id":"s1"}`)
		nested := filepath.Join(dir, "nested")
		Expect(os.Mkdir(nested, 0o755)).To(Succeed())
		writeFile("nested/c.events.jsonl", "nested\n")
		Expect(os.Chtimes(nested, stamp, stamp)).To(Succeed())
	})

	It("returns the same name, size, and modTime as per-entry stat", func() {
		bulk, err := bulkScanDirPlatform(ctx, dir)
		Expect(err).NotTo(HaveOccurred())
		stat, err := statDirEntries(ctx, dir)
		Expect(err).NotTo(HaveOccurred())

		bulkMap := entriesByName(bulk)
		statMap := entriesByName(stat)
		Expect(bulkMap).To(HaveLen(len(statMap)))
		Expect(bulkMap).To(HaveKey("a.events.jsonl"))
		Expect(bulkMap).To(HaveKey("b.json"))
		Expect(bulkMap).To(HaveKey("nested"))
		// Non-recursive: the nested directory's contents are not entries.
		Expect(bulkMap).NotTo(HaveKey("c.events.jsonl"))
		Expect(bulkMap).NotTo(HaveKey("nested/c.events.jsonl"))

		for name, bulkEntry := range bulkMap {
			statEntry, ok := statMap[name]
			Expect(ok).To(BeTrue(), "missing stat entry for %s", name)
			Expect(bulkEntry.IsDir).To(Equal(statEntry.IsDir), "IsDir for %s", name)
			Expect(bulkEntry.Size).To(Equal(statEntry.Size), "Size for %s", name)
			Expect(bulkEntry.ModTime.UnixNano()).To(
				Equal(statEntry.ModTime.UnixNano()),
				"ModTime for %s",
				name,
			)
		}
	})

	It("marks a symlink and reports the link's own lstat size", func() {
		target := filepath.Join(GinkgoT().TempDir(), "target.jsonl")
		Expect(os.WriteFile(target, []byte("target content\n"), 0o600)).To(Succeed())
		Expect(os.Symlink(target, filepath.Join(dir, "link.jsonl"))).To(Succeed())

		bulk, err := bulkScanDirPlatform(ctx, dir)
		Expect(err).NotTo(HaveOccurred())
		stat, err := statDirEntries(ctx, dir)
		Expect(err).NotTo(HaveOccurred())

		bulkEntry, ok := entriesByName(bulk)["link.jsonl"]
		Expect(ok).To(BeTrue())
		statEntry, ok := entriesByName(stat)["link.jsonl"]
		Expect(ok).To(BeTrue())
		Expect(bulkEntry.Symlink).To(BeTrue())
		Expect(statEntry.Symlink).To(BeTrue())
		Expect(bulkEntry.Size).To(Equal(statEntry.Size))
		Expect(bulkEntry.Size).To(Equal(int64(len(target))))
	})

	It("lists only event logs directly beneath the dir, skipping subdirs and nested files", func() {
		logs, err := scanEventLogEntries(ctx, dir)
		Expect(err).NotTo(HaveOccurred())
		names := make([]string, 0, len(logs))
		for _, entry := range logs {
			names = append(names, entry.Name)
		}
		sort.Strings(names)
		Expect(names).To(Equal([]string{"a.events.jsonl"}))
	})

	It("falls back to per-entry stat when the bulk scan fails", func() {
		bulkScanDir = func(context.Context, string) ([]dirScanEntry, error) {
			return nil, stderrors.New("bulk scan failed")
		}
		DeferCleanup(func() { bulkScanDir = bulkScanDirPlatform })

		entries, err := scanDirEntries(ctx, dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entriesByName(entries)).To(HaveKey("a.events.jsonl"))
		Expect(entriesByName(entries)).To(HaveKey("nested"))
	})

	It("tolerates transient files appearing and disappearing during a scan", func() {
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			path := filepath.Join(dir, "transient.tmp")
			for {
				select {
				case <-stop:
					_ = os.Remove(path)
					return
				default:
				}
				_ = os.WriteFile(path, []byte("x"), 0o600)
				_ = os.Remove(path)
			}
		}()

		for i := 0; i < 50; i++ {
			entries, err := scanDirEntries(ctx, dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(entriesByName(entries)).To(HaveKey("a.events.jsonl"))
		}
		close(stop)
		Eventually(done, stdtime.Second).Should(BeClosed())
	})
})
