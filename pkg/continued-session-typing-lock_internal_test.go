// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// The per-session typing turn of #845 is keyed on the newest session id
// of the asker's continuation chain, so the old id and the new id of a
// continued session cannot type into the same pane at once.

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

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
		writeTranscript(
			root,
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
		)

		carrier := &paneCarrier{transcripts: NewTranscriptReader(root)}

		release, ok := carrier.AcquireTyping(context.Background(), oldID)
		Expect(ok).To(BeTrue())
		_, ok = carrier.AcquireTyping(context.Background(), newID)
		Expect(ok).To(BeFalse(),
			"a delivery on the new id must not type into the pane while the old id holds the turn")
		release()
		_, ok = carrier.AcquireTyping(context.Background(), newID)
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

		release, ok := carrier.AcquireTyping(context.Background(), oldID)
		Expect(ok).To(BeTrue())
		_, ok = carrier.AcquireTyping(context.Background(), newID)
		Expect(ok).To(BeTrue(),
			"an unclear chain never merges two conversations into one typing turn")
		release()
	})
})

// continuedTranscript answers the line proof from the shared composer box and
// the continuation chain from a real transcript root.
type continuedTranscript struct {
	*sharedTranscript
	chain continuationChainReader
}

func (t *continuedTranscript) ContinuationChain(sessionID string) transcriptChain {
	return t.chain.ContinuationChain(sessionID)
}

var _ = Describe("two deliveries of a continued session at the same moment", func() {
	const (
		oldID   = "aaaaaaaa-1111-4222-8333-444444444444"
		newID   = "bbbbbbbb-1111-4222-8333-444444444444"
		storeID = "abcdef0123456789"
		tty     = "/dev/ttys004"
	)

	It("types only once: one gets ok, the other gets busy", func() {
		root := GinkgoT().TempDir()
		dir := filepath.Join(root, "project")
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, oldID+".jsonl"),
			[]byte(`{"type":"continued-in","timestamp":"2026-01-02T10:00:00Z","sessionId":"`+oldID+
				`","continuedInSessionId":"`+newID+`"}`+"\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, newID+".jsonl"),
			[]byte(
				`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
			),
			0o600,
		)).To(Succeed())

		box := &sharedComposer{}
		base := &fakePaneWriter{
			sessionTTY: map[string]string{oldID: tty, newID: tty},
			entries: map[string]SessionEntry{
				oldID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
				newID: {SessionID: newID, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes: map[int]Pane{7: {PaneID: 7, TTYName: tty}},
		}
		chainReader, ok := NewTranscriptReader(root).(continuationChainReader)
		Expect(ok).To(BeTrue())
		carrier := &paneCarrier{
			writer: &sharedPaneWriter{fakePaneWriter: base, boxes: map[int]*sharedComposer{7: box}},
			transcripts: &continuedTranscript{
				sharedTranscript: &sharedTranscript{
					fakeTranscriptReader: &fakeTranscriptReader{
						offsets: map[string]int64{oldID: 100, newID: 100},
					},
					boxes: map[string]*sharedComposer{oldID: box, newID: box},
				},
				chain: chainReader,
			},
			submitWaitPolls: 3,
			submitAttempts:  2,
		}

		ctx := context.Background()
		secondDone := make(chan struct{})
		started := make(chan struct{})
		meetBefore, meetAfter := meet(secondDone), meet(secondDone)
		var startOnce sync.Once
		box.beforeText = func() {
			startOnce.Do(func() { close(started) })
			meetBefore()
		}
		box.afterText = meetAfter

		var wg sync.WaitGroup
		var oldVerdict, newVerdict DeliveryVerdict
		wg.Add(2)
		go func() {
			defer GinkgoRecover()
			defer wg.Done()
			// ⚠️ If the first delivery returns before typing, beforeText never
			// runs: release the second goroutine so the spec cannot hang.
			defer func() { startOnce.Do(func() { close(started) }) }()
			oldVerdict, _ = carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: oldID, StoreItemID: storeID}, "allow", false,
			)
		}()
		go func() {
			defer GinkgoRecover()
			defer wg.Done()
			defer close(secondDone)
			<-started
			newVerdict, _ = carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
			)
		}()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			Fail("the two deliveries did not finish within 10 s")
		}
		box.beforeText, box.afterText = nil, nil

		Expect([]DeliveryVerdict{oldVerdict, newVerdict}).To(ConsistOf(DeliveryOK, DeliveryBusy))
		Expect(box.submitted()).To(HaveLen(1),
			"the old id and the new id share one typing turn, so only one delivery types")
	})
})
