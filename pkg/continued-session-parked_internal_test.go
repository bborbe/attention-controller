// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// SC2: a continued session (new id) whose own tty has no pane is delivered
// through the interactive session parked on it (registry record parkedJobId ==
// new id), when that session's transcript ends with a continued-in to the new
// id. SC3 controls: no parked record, a transcript with later events, and a
// parked record that no longer names the job all refuse instead of
// redirecting.

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// parkedPaneWriter adds the parked-session lookup to the fake pane writer.
type parkedPaneWriter struct {
	*fakePaneWriter
	parked map[string]SessionEntry
}

func (w *parkedPaneWriter) ParkedSessionFor(
	_ context.Context,
	jobID string,
) (SessionEntry, bool) {
	entry, ok := w.parked[jobID]
	return entry, ok
}

// parkedTranscript reads the continuation-end proof from a real transcript
// root and the turn state / line proof from the scripted fake.
type parkedTranscript struct {
	*fakeTranscriptReader
	end continuationEndReader
}

func (t *parkedTranscript) ContinuationEndsAt(sessionID string, nextID string) bool {
	return t.end.ContinuationEndsAt(sessionID, nextID)
}

// endReader is the real transcript reader's continuation-end proof.
func endReader(root string) continuationEndReader {
	reader, ok := NewTranscriptReader(root).(continuationEndReader)
	if !ok {
		panic("transcript reader does not implement continuationEndReader")
	}
	return reader
}

var _ = Describe("a continued session whose own tty has no pane", func() {
	const (
		oldID   = "aaaaaaaa-1111-4222-8333-444444444444"
		newID   = "bbbbbbbb-1111-4222-8333-444444444444"
		storeID = "abcdef0123456789"
		oldTTY  = "/dev/ttys096"
		newTTY  = "/dev/ttys097"
	)

	var (
		ctx  context.Context
		root string
	)

	BeforeEach(func() {
		ctx = context.Background()
		root = GinkgoT().TempDir()
	})

	writeTranscript := func(sessionID, content string) {
		dir := filepath.Join(root, "project")
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, sessionID+".jsonl"), []byte(content), 0o600,
		)).To(Succeed())
	}
	continuedIn := func(at string) string {
		return `{"type":"continued-in","timestamp":"` + at + `","sessionId":"` + oldID +
			`","continuedInSessionId":"` + newID + `"}` + "\n"
	}

	newCarrier := func(
		parked map[string]SessionEntry,
		atPrompt bool,
		onEnter func(),
	) (*paneCarrier, *fakePaneWriter, *fakeTranscriptReader) {
		base := &fakePaneWriter{
			sessionTTY: map[string]string{newID: newTTY, oldID: oldTTY},
			entries: map[string]SessionEntry{
				newID: {SessionID: newID, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws"},
				oldID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes:        map[int]Pane{12: {PaneID: 12, TTYName: oldTTY}},
			composer:     map[int]ComposerState{12: ComposerEmpty},
			composerLine: map[int]string{},
		}
		base.onEnter = onEnter
		fake := &fakeTranscriptReader{
			offsets:      map[string]int64{oldID: 100, newID: 100},
			holds:        map[string]bool{},
			holdsAny:     map[string]bool{},
			turnEnded:    map[string]bool{},
			atPrompt:     map[string]bool{newID: atPrompt},
			pollAnswered: map[string]bool{},
		}
		carrier := &paneCarrier{
			writer: &parkedPaneWriter{
				fakePaneWriter: base,
				parked:         parked,
			},
			transcripts: &parkedTranscript{
				fakeTranscriptReader: fake,
				end:                  endReader(root),
			},
			submitWaitPolls: 3,
			submitAttempts:  2,
		}
		return carrier, base, fake
	}

	parkedOld := map[string]SessionEntry{
		newID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
	}

	It("delivers to the parked interactive session's pane", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		carrier, writer, fake := newCarrier(parkedOld, true, nil)
		writer.onEnter = func() { fake.holdsAny[newID] = true }

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(writer.sent).NotTo(BeEmpty())
		Expect(writer.sent[0].pane).To(Equal(12),
			"the answer is typed into the parked interactive session's pane")
		Expect(writer.sent[0].text).To(ContainSubstring("allow"))
	})

	It("does not type while the live session is mid-turn, even when the old pane looks idle", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		carrier, writer, _ := newCarrier(parkedOld, false, nil)

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("mid-turn"))
		Expect(writer.sent).To(BeEmpty(),
			"the turn state is the live session's transcript, not the old pane")
	})

	It("refuses when no parked record names the new id (a session that really ended)", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		carrier, writer, _ := newCarrier(map[string]SessionEntry{}, true, nil)

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("no pane on " + newTTY))
		Expect(writer.sent).To(BeEmpty())
	})

	It("refuses when the parked transcript has events after the continued-in record", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z")+
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"later event"}}`+"\n")
		carrier, writer, _ := newCarrier(parkedOld, true, nil)

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("no pane on " + newTTY))
		Expect(writer.sent).To(BeEmpty())
	})

	It("refuses when the parked record no longer names the job (taken up again under the old id)", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		carrier, writer, _ := newCarrier(
			map[string]SessionEntry{newID: {SessionID: ""}}, true, nil,
		)

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("no pane on " + newTTY))
		Expect(writer.sent).To(BeEmpty())
	})
})

var _ = Describe("transcriptEndsWithContinuedIn", func() {
	const (
		oldID = "aaaaaaaa-1111-4222-8333-444444444444"
		newID = "bbbbbbbb-1111-4222-8333-444444444444"
	)
	record := func(id string) string {
		return `{"type":"continued-in","timestamp":"2026-01-02T10:00:00Z","sessionId":"` + oldID +
			`","continuedInSessionId":"` + id + `"}` + "\n"
	}

	It("reports true when the last record is a continued-in to the new id", func() {
		tail := []byte(`{"type":"user","timestamp":"2026-01-02T09:59:00Z","message":{"role":"user","content":"hello"}}` + "\n" + record(newID))
		Expect(transcriptEndsWithContinuedIn(tail, newID)).To(BeTrue())
	})

	It("reports false when a record follows the continued-in", func() {
		tail := []byte(record(newID) + `{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"later"}}` + "\n")
		Expect(transcriptEndsWithContinuedIn(tail, newID)).To(BeFalse())
	})

	It("reports false when the continued-in names another session", func() {
		tail := []byte(record("cccccccc-1111-4222-8333-444444444444"))
		Expect(transcriptEndsWithContinuedIn(tail, newID)).To(BeFalse())
	})
})
