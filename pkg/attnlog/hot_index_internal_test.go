// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package attnlog

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The ingest job reads HotIndexFile on every 2 s tick to learn which session's
// event log was just written. Without the line a cold log waits for the 60 s
// full directory scan, by which time a permission gate has often cleared and
// the card is created with no question id.
var _ = Describe("appendEvent hot index", func() {
	It("appends a hot-index line naming the session", func() {
		dir := GinkgoT().TempDir()

		appendEvent(dir, "s1", map[string]any{"ts": 1.0})

		body, err := os.ReadFile(filepath.Join(dir, HotIndexFile))
		Expect(err).NotTo(HaveOccurred())
		var entry struct {
			SessionID string `json:"session_id"`
		}
		Expect(json.Unmarshal(bytes.TrimSpace(body), &entry)).To(Succeed())
		Expect(entry.SessionID).To(Equal("s1"))
	})
})
