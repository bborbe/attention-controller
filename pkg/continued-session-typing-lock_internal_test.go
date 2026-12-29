// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// SC2: the per-session typing turn of #845 is keyed on the newest session id
// of the asker's continuation chain, so the old id and the new id of a
// continued session cannot type into the same pane at once.

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the typing turn of a continued session", func() {
	const (
		oldID = "aaaaaaaa-1111-4222-8333-444444444444"
		newID = "bbbbbbbb-1111-4222-8333-444444444444"
		other = "cccccccc-1111-4222-8333-444444444444"
	)

	writeTranscript := func(root, sessionID, content string) {
		dir := filepath.Join(root, "project")
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, sessionID+".jsonl"), []byte(content), 0o600,
		)).To(Succeed())
	}

	It("gives the old id and the new id one typing key", func() {
		root := GinkgoT().TempDir()
		writeTranscript(root, oldID,
			`{"type":"continued-in","timestamp":"2026-01-02T10:00:00Z","sessionId":"`+oldID+
				`","continuedInSessionId":"`+newID+`"}`+"\n")
		writeTranscript(root, newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n")

		carrier := &paneCarrier{transcripts: NewTranscriptReader(root)}

		release, ok := carrier.AcquireTyping(oldID)
		Expect(ok).To(BeTrue())
		_, ok = carrier.AcquireTyping(newID)
		Expect(ok).To(BeFalse(),
			"a delivery on the new id must not type into the pane while the old id holds the turn")
		release()
		_, ok = carrier.AcquireTyping(newID)
		Expect(ok).To(BeTrue(), "the new id takes the turn once the old id released it")
	})

	It("keeps the session's own turn when the chain is unclear", func() {
		root := GinkgoT().TempDir()
		writeTranscript(root, oldID,
			`{"type":"continued-in","timestamp":"2026-01-02T10:00:00Z","sessionId":"`+oldID+
				`","continuedInSessionId":"`+newID+`"}`+"\n"+
				`{"type":"continued-in","timestamp":"2026-01-02T10:01:00Z","sessionId":"`+oldID+
				`","continuedInSessionId":"`+other+`"}`+"\n")

		carrier := &paneCarrier{transcripts: NewTranscriptReader(root)}

		release, ok := carrier.AcquireTyping(oldID)
		Expect(ok).To(BeTrue())
		_, ok = carrier.AcquireTyping(newID)
		Expect(ok).To(BeTrue(),
			"an unclear chain never merges two conversations into one typing turn")
		release()
	})
})
