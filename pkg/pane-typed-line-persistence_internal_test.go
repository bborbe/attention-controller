// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakePaneTypedLineStore is an in-memory PaneTypedLineStore shared by two
// carriers, which is how a restart is modelled: the second carrier starts with
// an empty in-process map over the same durable rows.
type fakePaneTypedLineStore struct {
	lines    map[int]PaneTypedLine
	recorded []int
	cleared  []int
	err      error
}

func (f *fakePaneTypedLineStore) RecordTypedLine(
	_ context.Context,
	pane int,
	line PaneTypedLine,
) error {
	if f.err != nil {
		return f.err
	}
	if f.lines == nil {
		f.lines = map[int]PaneTypedLine{}
	}
	f.lines[pane] = line
	f.recorded = append(f.recorded, pane)
	return nil
}

func (f *fakePaneTypedLineStore) TypedLines(
	_ context.Context,
) (map[int]PaneTypedLine, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[int]PaneTypedLine{}
	for pane, line := range f.lines {
		out[pane] = line
	}
	return out, nil
}

func (f *fakePaneTypedLineStore) ClearTypedLine(_ context.Context, pane int) error {
	if f.err != nil {
		return f.err
	}
	delete(f.lines, pane)
	f.cleared = append(f.cleared, pane)
	return nil
}

var _ = Describe("pane typed-line persistence", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		tty       = "/dev/ttys004"
	)

	var (
		ctx        context.Context
		writer     *fakePaneWriter
		transcript *fakeTranscriptReader
		store      *fakePaneTypedLineStore
		carrier    *paneCarrier
	)

	BeforeEach(func() {
		ctx = context.Background()
		writer = &fakePaneWriter{
			sessionTTY: map[string]string{sessionID: tty},
			entries: map[string]SessionEntry{
				sessionID: {SessionID: sessionID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes: map[int]Pane{
				7: {PaneID: 7, TTYName: tty},
			},
			composer:     map[int]ComposerState{7: ComposerEmpty},
			composerLine: map[int]string{},
		}
		transcript = &fakeTranscriptReader{
			offsets:   map[string]int64{sessionID: 100},
			holds:     map[string]bool{sessionID: false},
			holdsAny:  map[string]bool{},
			turnEnded: map[string]bool{},
		}
		store = &fakePaneTypedLineStore{}
		// A fresh carrier with an EMPTY in-process map — the state after a restart.
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			typedLines:         store,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
	})

	// ⚠️ SC1 — the pane-keyed record is durable. The in-process map is empty
	// (the process restarted); the store still names the line an earlier
	// delivery typed, so a LATER delivery to the same pane claims and submits it
	// instead of refusing it as foreign text.
	It("restores the pane record after a restart and submits the stranded line", func() {
		store.lines = map[int]PaneTypedLine{
			7: {SessionID: sessionID, Line: "attention gate: first", Bare: true},
		}
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = "attention gate: first"

		verdict, reason := carrier.TypeIntoPane(
			ctx,
			&PaneDelivery{SessionID: sessionID, Pane: 7},
			"attention gate: second",
			true,
		)

		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).NotTo(ContainSubstring("did not type"))
		Expect(writer.sent[0].text).To(Equal("\r"),
			"the restored stranded line is submitted first, never retyped")
		Expect(writer.sent[1].text).To(Equal("attention gate: second"))
		Expect(writer.sent[len(writer.sent)-1].text).To(Equal("\r"))
		Expect(writer.composer[7]).To(Equal(ComposerEmpty))
	})

	// ⚠️ SC2 — the TUI can draw a long line short. The drawn draft is a strict
	// prefix of the recorded line, so it is this carrier's own: the remainder is
	// typed, then the whole line is submitted. Submitting the prefix would deliver
	// a truncated wake line.
	It("completes a draft the TUI drew short, then submits it", func() {
		// Reconstructed from the captured pane text (card 7ff36395…, pane 10,
		// 22:24:35): the composer drew 238 bytes ending "push only, no" while the
		// full line continues "…no merge".
		const full = "attention gate: 7ff36395553526f2db1a95e9b0585d08 " +
			"(5c68fd5d-f2c9-4fc1-ac9f-04c4f4f3a0cd): store:open-item — later " +
			"(on card `7ff36395553526f2db1a95e9b0585d08`): re-run the same " +
			"approve-run command to resume the pin-bump push — push only, no merge"
		short := full[:len(full)-6]
		Expect(short).To(HaveSuffix("push only, no"))
		store.lines = map[int]PaneTypedLine{
			7: {SessionID: sessionID, Line: full, Bare: true},
		}
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = short
		writer.appendOnSend = true

		verdict, reason := carrier.TypeIntoPane(
			ctx,
			&PaneDelivery{SessionID: sessionID, Pane: 7},
			"attention gate: second",
			true,
		)

		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).NotTo(ContainSubstring("did not type"))
		Expect(writer.sent[0].text).To(Equal(" merge"),
			"only the missing remainder is typed, never the whole line again")
		Expect(writer.sent[1].text).To(Equal("\r"), "then the completed line is submitted")
		Expect(writer.sent[2].text).To(Equal("attention gate: second"))
	})

	// ⚠️ SC2 negative — a draft that is NOT a prefix of the recorded line is
	// foreign text and stays untouched.
	It("never touches a draft that is not a prefix of the recorded line", func() {
		store.lines = map[int]PaneTypedLine{
			7: {SessionID: sessionID, Line: "attention gate: first", Bare: true},
		}
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = "half-typed operator draft"

		verdict, reason := carrier.TypeIntoPane(
			ctx,
			&PaneDelivery{SessionID: sessionID, Pane: 7},
			"attention gate: second",
			true,
		)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("composer holds text this delivery did not type"))
		Expect(writer.sent).To(BeEmpty())
		Expect(writer.composerLine[7]).To(Equal("half-typed operator draft"))
	})

	// ⚠️ SC3 — a `[Pasted text #N]` placeholder is opaque: the carrier cannot
	// prove it is its own, so it is never cleared and no keystroke is sent. The
	// delivery reports the ambiguity (retry → the watcher's uncertain path).
	It("never clears a [Pasted text #N] placeholder", func() {
		store.lines = map[int]PaneTypedLine{
			7: {SessionID: sessionID, Line: "attention gate: first", Bare: true},
		}
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = "[Pasted text #1]"

		verdict, reason := carrier.TypeIntoPane(
			ctx,
			&PaneDelivery{SessionID: sessionID, Pane: 7},
			"attention gate: second",
			true,
		)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("did not type"))
		Expect(writer.sent).To(BeEmpty(), "no clear, no type, no Enter")
		Expect(writer.composerLine[7]).To(Equal("[Pasted text #1]"))
		Expect(store.lines).To(HaveKey(7), "the record is not cleared either")
	})

	// ⚠️ SC5 — a human-authored draft present before the send is never
	// submitted and never cleared, byte-identical after the attempt.
	It("leaves a human-authored pre-send paste byte-identical", func() {
		store.lines = map[int]PaneTypedLine{
			7: {SessionID: sessionID, Line: "attention gate: first", Bare: true},
		}
		const human = "operator pasted this before the wake arrived"
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = human

		verdict, _ := carrier.TypeIntoPane(
			ctx,
			&PaneDelivery{SessionID: sessionID, Pane: 7},
			"attention gate: second",
			true,
		)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(writer.sent).To(BeEmpty())
		Expect(writer.composerLine[7]).To(Equal(human))
	})

	// The durable half: a typed line is recorded BEFORE the Enter, and a
	// confirmed submit clears the record.
	It("records the typed line and clears it once submitted", func() {
		verdict, reason := carrier.TypeIntoPane(
			ctx,
			&PaneDelivery{SessionID: sessionID, Pane: 7},
			"attention gate: third",
			true,
		)

		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(store.recorded).To(ContainElement(7))
		Expect(store.cleared).To(ContainElement(7))
		Expect(store.lines).NotTo(HaveKey(7))
	})

	// The record carries the card identity and the Enter state; a restart
	// restores them unchanged.
	It("persists and restores the card identity and Enter state of the typed line", func() {
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		const line = "Operator answer, via attention board: allow [abcdef0123456789]"
		carrier.rememberTyped(ctx, 7, typedLine{
			sessionID: sessionID, line: line, at: 50, hasAt: true,
			storeItemID: "abcdef0123456789", answerID: AnswerID("answer-1"),
			enterSent: true, enterCount: 2, enterAt: libtime.DateTime(t0),
		})
		record, ok := store.lines[7]
		Expect(ok).To(BeTrue())
		Expect(record.StoreItemID).To(Equal("abcdef0123456789"))
		Expect(record.AnswerID).To(Equal(AnswerID("answer-1")))
		Expect(record.EnterSent).To(BeTrue())
		Expect(record.EntersSent).To(Equal(2))
		Expect(record.LastEnterAt).NotTo(BeNil())
		Expect(record.LastEnterAt.Time()).To(Equal(t0))

		restarted := &paneCarrier{typedLines: store}
		restarted.ensureTypedRestored(ctx)
		restored, ok := restarted.typed[7]
		Expect(ok).To(BeTrue())
		Expect(restored.storeItemID).To(Equal("abcdef0123456789"))
		Expect(restored.answerID).To(Equal(AnswerID("answer-1")))
		Expect(restored.enterSent).To(BeTrue())
		Expect(restored.enterCount).To(Equal(2))
		Expect(restored.enterAt.Time()).To(Equal(t0))
	})

	It("restores an old record written before the new fields existed", func() {
		store.lines = map[int]PaneTypedLine{
			7: {SessionID: sessionID, Line: "attention gate: old", Bare: true, At: 50, HasAt: true},
		}
		restarted := &paneCarrier{typedLines: store}
		restarted.ensureTypedRestored(ctx)
		restored, ok := restarted.typed[7]
		Expect(ok).To(BeTrue())
		Expect(restored.line).To(Equal("attention gate: old"))
		Expect(restored.storeItemID).To(BeEmpty())
		Expect(restored.answerID).To(BeEmpty())
		Expect(restored.enterSent).To(BeFalse())
		Expect(restored.enterCount).To(BeZero())
		Expect(restored.enterAt.Time().IsZero()).To(BeTrue())
	})

	// The real store round-trip: the JSON encoding of the new fields (omitempty)
	// and the decoding of a record written before they existed.
	It("round-trips PaneTypedLine through the real store", func() {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		realStore := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		lastEnter := libtime.DateTime(t0)
		Expect(realStore.RecordTypedLine(ctx, 7, PaneTypedLine{
			SessionID: sessionID, Line: "answer line", At: 50, HasAt: true,
			StoreItemID: "abcdef0123456789", AnswerID: AnswerID("answer-1"),
			EnterSent: true, EntersSent: 2, LastEnterAt: &lastEnter,
		})).To(Succeed())
		Expect(realStore.RecordTypedLine(ctx, 8, PaneTypedLine{
			SessionID: sessionID, Line: "old line", Bare: true,
		})).To(Succeed())

		restarted := &paneCarrier{typedLines: realStore}
		restarted.ensureTypedRestored(ctx)
		Expect(restarted.typed[7].storeItemID).To(Equal("abcdef0123456789"))
		Expect(restarted.typed[7].answerID).To(Equal(AnswerID("answer-1")))
		Expect(restarted.typed[7].enterSent).To(BeTrue())
		Expect(restarted.typed[7].enterCount).To(Equal(2))
		Expect(restarted.typed[7].enterAt.Time()).To(Equal(t0))
		Expect(restarted.typed[8].line).To(Equal("old line"))
		Expect(restarted.typed[8].storeItemID).To(BeEmpty())
		Expect(restarted.typed[8].enterSent).To(BeFalse())
	})
})
