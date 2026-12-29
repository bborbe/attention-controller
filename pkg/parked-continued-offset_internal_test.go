// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// A delivery to a continued session that has no pane of its own goes to the
// interactive session parked on it. The byte mark must still name the live
// session's transcript file (not the parked session's frozen one), and the
// answer must never be typed twice or wait without end.

import (
	"context"
	"os"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// parkedProofTranscript keeps the real continuation-chain, continuation-end and
// byte-mark proof (the files on disk) while the turn state and line proof stay
// scripted.
type parkedProofTranscript struct {
	*fakeTranscriptReader
	real *transcriptReader
}

func (t *parkedProofTranscript) ContinuationChain(sessionID string) transcriptChain {
	return t.real.ContinuationChain(sessionID)
}

func (t *parkedProofTranscript) ContinuationEndsAt(sessionID, nextID string) bool {
	return t.real.ContinuationEndsAt(sessionID, nextID)
}

func (t *parkedProofTranscript) OffsetAcrossContinuation(
	sessionID string,
) (transcriptProofMark, bool) {
	return t.real.OffsetAcrossContinuation(sessionID)
}

func (t *parkedProofTranscript) HoldsLineAcrossContinuation(
	sessionID, line string,
	since *int64,
	sinceSessionID string,
	notBefore time.Time,
) bool {
	return t.real.HoldsLineAcrossContinuation(sessionID, line, since, sinceSessionID, notBefore)
}

var _ = Describe("a byte mark on a delivery to a parked session's pane", func() {
	const (
		oldID   = "aaaaaaaa-1111-4222-8333-444444444444"
		newID   = "bbbbbbbb-1111-4222-8333-444444444444"
		storeID = "abcdef0123456789"
		oldTTY  = "/dev/ttys096"
		newTTY  = "/dev/ttys097"
		pane    = 12
	)

	var (
		ctx  context.Context
		root string
		t0   time.Time
	)

	BeforeEach(func() {
		ctx = context.Background()
		root = GinkgoT().TempDir()
		t0 = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	})

	appendTo := func(path, content string) {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		defer func() { Expect(file.Close()).To(Succeed()) }()
		_, err = file.WriteString(content)
		Expect(err).To(BeNil())
	}

	newCarrier := func(
		store *fakePaneTypedLineStore,
		now *time.Time,
		swallow bool,
		onEnter func(),
	) (*paneCarrier, *fakePaneWriter) {
		base := &fakePaneWriter{
			sessionTTY: map[string]string{newID: newTTY, oldID: oldTTY},
			entries: map[string]SessionEntry{
				newID: {SessionID: newID, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws"},
				oldID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes:        map[int]Pane{pane: {PaneID: pane, TTYName: oldTTY}},
			composer:     map[int]ComposerState{pane: ComposerEmpty},
			composerLine: map[int]string{},
			swallowEnter: swallow,
			onEnter:      onEnter,
		}
		fake := &fakeTranscriptReader{
			offsets:      map[string]int64{oldID: 100, newID: 100},
			holds:        map[string]bool{},
			holdsAny:     map[string]bool{},
			turnEnded:    map[string]bool{},
			atPrompt:     map[string]bool{newID: true},
			pollAnswered: map[string]bool{},
		}
		realReader, ok := NewTranscriptReader(root).(*transcriptReader)
		Expect(ok).To(BeTrue())
		carrier := &paneCarrier{
			writer: &parkedPaneWriter{
				fakePaneWriter: base,
				parked: map[string]SessionEntry{
					newID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
				},
			},
			transcripts: &parkedProofTranscript{
				fakeTranscriptReader: fake,
				real:                 realReader,
			},
			typedLines:      store,
			submitWaitPolls: 2,
			submitAttempts:  2,
			now:             func() time.Time { return *now },
		}
		return carrier, base
	}

	It(
		"proves the answer in the live session's transcript when the pane is the parked session's",
		func() {
			const stamp = "2026-12-29T12:01:00Z"
			answer := "Operator answer, via attention board: allow [" + storeID + " @ " + stamp + "]"
			writeTranscript(root, oldID, continuationLine(t0, oldID, newID))
			writeTranscript(root, newID, timedUserLine(t0.Add(time.Minute), answer))
			now := t0
			carrier, writer := newCarrier(&fakePaneTypedLineStore{}, &now, false, nil)

			verdict, reason := carrier.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: newID, StoreItemID: storeID, AnswerStamp: stamp},
				"allow",
				false,
			)

			Expect(verdict).To(Equal(DeliveryOK), reason)
			Expect(reason).To(ContainSubstring("already delivered"))
			Expect(writer.sent).To(BeEmpty(), "nothing is typed into the parked pane")
		},
	)

	It(
		"waits inside the bound for a mark from the old file, is uncertain past it with the record cleared, and the next answer is delivered into the parked pane",
		func() {
			const line = "attention gate: two cards wait"
			const next = "attention gate: one card waits"
			writeTranscript(root, oldID, continuationLine(t0, oldID, newID))
			writeTranscript(root, newID, timedUserLine(t0.Add(time.Minute), "output"))
			at := libtime.DateTime(t0)
			store := &fakePaneTypedLineStore{lines: map[int]PaneTypedLine{
				pane: {
					SessionID: newID, Line: line, Bare: true, At: 10, HasAt: true,
					AtSessionID: oldID, AtTime: &at,
				},
			}}
			now := t0.Add(time.Second)
			carrier, writer := newCarrier(store, &now, false, nil)
			delivery := &PaneDelivery{
				SessionID: newID, PendingLine: line, PendingAt: 10, HasPendingAt: true,
				PendingAtSessionID: oldID, PendingAtTime: t0,
			}

			verdict, reason := carrier.TypeIntoPane(ctx, delivery, line, true)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("transcript still behind — waiting"))
			Expect(writer.sent).To(BeEmpty(), "nothing typed")

			now = t0.Add(AttentionDeliveryBound + time.Second)
			verdict, reason = carrier.TypeIntoPane(ctx, delivery, line, true)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("delivery uncertain"))
			Expect(writer.sent).To(BeEmpty(), "nothing typed")
			Expect(store.lines).NotTo(HaveKey(pane), "the record is cleared")

			verdict, reason = carrier.TypeIntoPane(ctx, &PaneDelivery{SessionID: newID}, next, true)
			Expect(verdict).To(Equal(DeliveryOK), reason)
			Expect(writer.sent).To(HaveLen(2))
			Expect(
				writer.sent[0].pane,
			).To(Equal(pane), "the next answer goes to the parked session's pane")
			Expect(writer.sent[0].text).To(Equal(next))
		},
	)

	It(
		"types an answer into the parked pane once, keeps the live file's mark in the record, and submits it after a restart without a second copy",
		func() {
			const stamp = "2026-12-29T12:01:00Z"
			answer := "Operator answer, via attention board: allow [" + storeID + " @ " + stamp + "]"
			writeTranscript(root, oldID, continuationLine(t0, oldID, newID))
			newPath := writeTranscript(root, newID, timedUserLine(t0.Add(time.Minute), "output"))
			store := &fakePaneTypedLineStore{}
			now := t0
			carrier, writer := newCarrier(store, &now, true, nil)

			verdict, _ := carrier.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: newID, StoreItemID: storeID, AnswerStamp: stamp},
				"allow",
				false,
			)
			Expect(verdict).To(Equal(DeliveryRetry), "the Enter was swallowed")
			Expect(writer.sent).NotTo(BeEmpty())
			Expect(len(writer.sent)).To(BeNumerically("<=", 1+2),
				"the line once and at most submitAttempts Enters")
			answerSends := 0
			for _, sent := range writer.sent {
				Expect(sent.pane).To(Equal(pane), "everything goes to the parked session's pane")
				if sent.text == answer {
					answerSends++
					continue
				}
				Expect(sent.text).To(Equal("\r"), "no second copy of the answer text")
			}
			Expect(answerSends).To(Equal(1), "the answer text is typed exactly once")
			record, ok := store.lines[pane]
			Expect(ok).To(BeTrue())
			Expect(record.AtSessionID).To(Equal(newID),
				"the mark belongs to the live session's file, not the parked session's")
			Expect(record.AtTime).NotTo(BeNil())
			Expect(record.AtTime.Time()).To(Equal(t0))

			// A restart: a fresh carrier over the same record; the composer still
			// holds the line, and the Enter now lands it in the live transcript.
			now = t0.Add(time.Second)
			restarted, restartedWriter := newCarrier(store, &now, false, func() {
				appendTo(newPath, timedUserLine(t0.Add(2*time.Minute), answer))
			})
			restartedWriter.composer[pane] = ComposerBusy
			restartedWriter.composerLine[pane] = answer
			verdict, reason := restarted.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: newID, StoreItemID: storeID, AnswerStamp: stamp},
				"allow",
				false,
			)
			Expect(verdict).To(Equal(DeliveryOK), reason)
			Expect(
				restartedWriter.sent,
			).To(HaveLen(1), "only the Enter, never a second copy of the line")
			Expect(restartedWriter.sent[0].pane).To(Equal(pane))
			Expect(restartedWriter.sent[0].text).To(Equal("\r"))

			verdict, reason = restarted.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: newID, StoreItemID: storeID, AnswerStamp: stamp},
				"allow",
				false,
			)
			Expect(verdict).To(Equal(DeliveryOK), reason)
			Expect(reason).To(ContainSubstring("already delivered"))
			Expect(restartedWriter.sent).To(HaveLen(1), "nothing is sent a second time")
		},
	)
})
