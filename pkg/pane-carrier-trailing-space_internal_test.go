// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("composer trailing-space boundary", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		tty       = "/dev/ttys004"
	)

	// Captured from pane 15 on attention-controller v0.157.4 (2026-12-14): the
	// gate preview ends in a trailing space the composer parser trims.
	capturedRows := []string{
		"attention gate: fb10a573cbaf57cd056a0749b8d4efda " +
			"(42a9119b-9bad-4a0c-90d2-45f10b147163): idle+closer — pick — 1.",
		"Answer the 5 readiness gaps on card `fb10a573` " +
			"(recommended — plan ready to resume) · 2. Re-scope SC1 to the Go",
		"suite's owned",
	}
	capturedTrimmed := strings.Join(capturedRows, " ")
	capturedWant := capturedTrimmed + " "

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
			holds:     map[string]bool{sessionID: true},
			holdsAny:  map[string]bool{},
			turnEnded: map[string]bool{},
		}
		store = &fakePaneTypedLineStore{}
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			typedLines:         store,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
	})

	It("matches the captured pane-15 line whose trailing space the parser trims", func() {
		Expect(capturedWant).To(HaveLen(246))
		Expect(capturedTrimmed).To(HaveLen(245))
		Expect(capturedTrimmed).To(HaveSuffix("suite's owned"))

		obs := ComposerObservation{State: ComposerBusy, Live: true, Rows: capturedRows}
		Expect(composerHoldsLine(obs, capturedWant)).To(BeTrue())

		consumed, ok := composerPrefixLen(obs, capturedWant)
		Expect(ok).To(BeTrue())
		Expect(consumed).To(Equal(len(capturedWant)),
			"the trimmed terminal space is consumed, so recovery sends no remainder")
	})

	It("still refuses a draft that differs by any other character", func() {
		obs := ComposerObservation{State: ComposerBusy, Live: true, Rows: []string{
			capturedRows[0],
			capturedRows[1],
			"suite's owne",
		}}
		Expect(composerHoldsLine(obs, capturedWant)).To(BeFalse())
	})

	It("still refuses a draft with an internal space difference", func() {
		obs := ComposerObservation{State: ComposerBusy, Live: true, Rows: []string{
			capturedRows[0],
			capturedRows[1],
			"suite's  owned",
		}}
		Expect(composerHoldsLine(obs, capturedWant)).To(BeFalse())
	})

	It("still refuses a line with no trailing space when the composer adds one", func() {
		obs := ComposerObservation{
			State: ComposerBusy,
			Live:  true,
			Rows:  []string{capturedTrimmed + " "},
		}
		Expect(composerHoldsLine(obs, capturedTrimmed)).To(BeFalse())
	})

	It("sends Enter when the composer holds the trailing-space line without its space", func() {
		transcript.holds[sessionID] = false
		writer.onEnter = func() { transcript.holds[sessionID] = true }
		delivery := &PaneDelivery{
			SessionID:    sessionID,
			Pane:         7,
			PendingLine:  capturedWant,
			PendingAt:    50,
			HasPendingAt: true,
		}
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = capturedTrimmed

		verdict, reason := carrier.TypeIntoPane(ctx, delivery, capturedWant, true)

		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sent).To(HaveLen(1), "one Enter, never the text again")
		Expect(writer.sent[0].text).To(Equal("\r"))
	})

	It("completes a trailing-space draft without resending the stripped space", func() {
		transcript.holds[sessionID] = false
		store.lines = map[int]PaneTypedLine{
			7: {SessionID: sessionID, Line: capturedWant, Bare: true},
		}
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = capturedTrimmed
		writer.appendOnSend = true

		verdict, reason := carrier.TypeIntoPane(
			ctx,
			&PaneDelivery{SessionID: sessionID, Pane: 7},
			"attention gate: second",
			true,
		)

		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).NotTo(ContainSubstring("did not type"))
		Expect(writer.sent[0].text).To(Equal("\r"),
			"the stranded line is submitted first, with no space resent")
		for _, sent := range writer.sent {
			Expect(sent.text).NotTo(Equal(" "),
				"the parser would strip a resent trailing space again")
		}
		Expect(writer.sent[1].text).To(Equal("attention gate: second"))
	})

	It("leaves a human's near-miss draft byte-identical and sends nothing", func() {
		transcript.holds[sessionID] = false
		draft := strings.Replace(capturedTrimmed, "suite's owned", "suite's  owned", 1)
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = draft

		verdict, reason := carrier.TypeIntoPane(ctx, &PaneDelivery{
			SessionID:    sessionID,
			Pane:         7,
			PendingLine:  capturedWant,
			PendingAt:    50,
			HasPendingAt: true,
		}, capturedWant, true)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("did not type"))
		Expect(writer.sent).To(BeEmpty())
		Expect(writer.composerLine[7]).To(Equal(draft))
	})
})
