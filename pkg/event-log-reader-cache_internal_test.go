// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs pin the event-log reader's cached os.Root.
//
// ⚠️ Every board render stats every producer's log through `Size`, and every
// `Size` opened and closed an os.Root — measured 2026-12-24 on v0.180.7
// (400 s profile, pid 87100): `eventLogReader.Size` 2.35 s = 0.59% of one
// core, of which `os.OpenRoot` 1.71 s and `Root.Close` 0.41 s. The root is
// opened once and reused; a failed open is not cached.
var _ = Describe("event log reader root cache", func() {
	It("opens the state dir root once across Size and ReadFrom calls", func() {
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(dir, eventLogName(ProducerID("p"))),
			[]byte(`{"item_id":"a"}`+"\n"),
			0o600,
		)).To(Succeed())
		opens := 0
		reader := &eventLogReader{
			stateDir: dir,
			openRoot: func(path string) (*os.Root, error) {
				opens++
				return os.OpenRoot(path)
			},
		}

		_, ok := reader.Size(ProducerID("p"))
		Expect(ok).To(BeTrue())
		_, ok = reader.Size(ProducerID("p"))
		Expect(ok).To(BeTrue())
		data, err := reader.ReadFrom(context.Background(), ProducerID("p"), 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(data).NotTo(BeEmpty())
		Expect(opens).To(Equal(1), "the state dir root must be opened once, not per call")
	})

	It("does not cache a failed open, so a state dir that appears later is picked up", func() {
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(dir, eventLogName(ProducerID("p"))),
			[]byte(`{"item_id":"a"}`+"\n"),
			0o600,
		)).To(Succeed())
		opens := 0
		reader := &eventLogReader{
			stateDir: dir,
			openRoot: func(path string) (*os.Root, error) {
				opens++
				if opens == 1 {
					return nil, errors.New("state dir absent")
				}
				return os.OpenRoot(path)
			},
		}

		_, ok := reader.Size(ProducerID("p"))
		Expect(ok).To(BeFalse(), "a failed open reads as an absent log")
		_, ok = reader.Size(ProducerID("p"))
		Expect(ok).To(BeTrue(), "the retry must open the root again and succeed")
		Expect(opens).To(Equal(2), "a failed open must not be cached")
	})
})
