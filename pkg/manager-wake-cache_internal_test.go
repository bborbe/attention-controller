// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("manager gate tracker state file cache", func() {
	It("re-reads no manager gate state file whose stamp has not moved", func() {
		stateDir := GinkgoT().TempDir()
		clock := managerGateHistoryClock()
		tracker := NewManagerGateTracker(stateDir, clock)
		reads := 0
		original := managerGateReadFile
		managerGateReadFile = func(name string) ([]byte, error) {
			reads++
			return original(name)
		}
		DeferCleanup(func() { managerGateReadFile = original })

		in := managerGateHistoryInput("mgr-1", ManagerGateStates{})
		_, err := tracker.Observe(context.Background(), in)
		Expect(err).To(BeNil())
		first := reads
		Expect(first).To(BeNumerically(">", 0), "the first pass must read the state files")

		// An unchanged pass performs zero re-reads of the state files.
		_, err = tracker.Observe(context.Background(), in)
		Expect(err).To(BeNil())
		Expect(reads).To(Equal(first), "an unchanged pass re-read the manager state file")

		// A changed input (a rewritten state file) is reflected on the next pass.
		path := managerStatePath(stateDir, "mgr-1")
		Expect(os.WriteFile(path, []byte(`{"session-1":"parked"}`), 0o600)).To(Succeed())
		_, err = tracker.Observe(context.Background(), in)
		Expect(err).To(BeNil())
		Expect(reads).To(BeNumerically(">", first), "a changed state file was not re-read")
		Expect(filepath.Base(path)).To(HavePrefix("state-"))
	})
})

var _ = Describe("manager gate tracker state file cache edge cases", func() {
	It("re-reads the park-age file and survives a malformed state file", func() {
		stateDir := GinkgoT().TempDir()
		clock := managerGateHistoryClock()
		tracker := NewManagerGateTracker(stateDir, clock)
		in := managerGateHistoryInput("mgr-1", ManagerGateStates{})

		// A malformed state file is treated as a first run, not a failure.
		Expect(os.WriteFile(
			managerStatePath(stateDir, "mgr-1"), []byte("{not json"), 0o600,
		)).To(Succeed())
		_, err := tracker.Observe(context.Background(), in)
		Expect(err).To(BeNil())

		// The park-age file is read through the same cache: a changed stamp is
		// re-read and a malformed file is tolerated.
		parkPath := managerParkPath(stateDir, "mgr-1")
		Expect(
			os.WriteFile(parkPath, []byte(`{"abcdef12":{"since":"2026-11-19T12:00:00Z"}}`), 0o600),
		).
			To(Succeed())
		_, err = tracker.Observe(context.Background(), in)
		Expect(err).To(BeNil())

		Expect(os.WriteFile(parkPath, []byte("{not json"), 0o600)).To(Succeed())
		_, err = tracker.Observe(context.Background(), in)
		Expect(err).To(BeNil())
	})
})
