// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal spec for the posted-closer record cache: an unchanged
// `<sid>.posted.json` is read once (not re-read every cache TTL), its own ts
// freshness window is still evaluated on every call, and a changed file is
// re-read.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("postedCloserCached record cache", func() {
	It("reads an unchanged posted record once and still expires it on its own ts", func() {
		dir := GinkgoT().TempDir()
		sessionID := "11111111-2222-4333-8444-555555555555"
		now := time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC)
		write := func(ts time.Time, closer string) {
			raw, err := json.Marshal(map[string]any{
				"ts":     float64(ts.Unix()),
				"closer": closer,
			})
			Expect(err).To(BeNil())
			path := filepath.Join(dir, sessionID+".posted.json")
			Expect(os.WriteFile(path, raw, 0o600)).To(Succeed())
			stampModTime(path)
		}
		write(now, "👤 You: approve: deploy the release")

		caches := newWhoNeedsMeCaches(nil, "")
		reads := 0
		inner := caches.readFile
		caches.readFile = func(path string) ([]byte, error) {
			reads++
			return inner(path)
		}

		closer := caches.postedCloserCached(dir, sessionID, now)
		Expect(closer).ToNot(BeEmpty())
		Expect(reads).To(Equal(1))

		// Unchanged file: no re-read, even after the old 30 s TTL would have passed.
		Expect(caches.postedCloserCached(dir, sessionID, now.Add(2*time.Minute))).To(
			Equal(closer))
		Expect(reads).To(Equal(1), "an unchanged posted record must not be re-read")

		// The record's own ts is still evaluated: past postedCloserTTL it answers "".
		Expect(caches.postedCloserCached(
			dir, sessionID, now.Add(postedCloserTTL+time.Minute),
		)).To(Equal(""))
		Expect(reads).To(Equal(1))

		// A changed file is re-read.
		write(now.Add(5*time.Minute), "👤 You: you run: restart the daemon")
		closer2 := caches.postedCloserCached(dir, sessionID, now.Add(6*time.Minute))
		Expect(closer2).ToNot(BeEmpty())
		Expect(closer2).ToNot(Equal(closer))
		Expect(reads).To(Equal(2))
	})
})
