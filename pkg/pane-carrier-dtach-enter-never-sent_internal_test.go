// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The Enter-never-sent path: an idle session after a busy turn, attempt 1 types
// the answer line but the Enter guard reads the composer as busy with other text
// and sends NO Enter; attempt 2 finds the composer empty and the transcript
// without the line. No Enter was ever sent, so the answer is NOT "sent": it must
// stay deliverable and be retried — never marked sent_unrecorded.
var _ = Describe("pane carrier dtach enter-never-sent path", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		storeID   = "abcdef0123456789abcdef0123456789"
		claudeTTY = "/dev/ttys040"
		socket    = "/tmp/cc-detach-501/cc-100.sock"
	)

	var (
		ctx        context.Context
		base       *fakePaneWriter
		writer     *fakeDtachWriter
		transcript *fakeTranscriptReader
		carrier    *paneCarrier
		delivery   *PaneDelivery
		line       string
	)

	BeforeEach(func() {
		ctx = context.Background()
		base = &fakePaneWriter{
			sessionTTY: map[string]string{sessionID: claudeTTY},
			entries: map[string]SessionEntry{
				sessionID: {SessionID: sessionID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes:        map[int]Pane{},
			composer:     map[int]ComposerState{},
			composerLine: map[int]string{},
			sessionPanes: map[string]SessionPaneResult{
				sessionID: {Found: false, Reason: "no-pane"},
			},
		}
		writer = &fakeDtachWriter{
			fakePaneWriter: base,
			sockets:        map[string]string{sessionID: socket},
			statuses:       map[string]string{sessionID: "idle"},
			terminals:      map[string]string{socket: "none"},
			screens:        []string{dtachScreen("")},
			screenOK:       true,
		}
		transcript = &fakeTranscriptReader{
			offsets:   map[string]int64{sessionID: 100},
			holds:     map[string]bool{sessionID: false},
			holdsAny:  map[string]bool{},
			turnEnded: map[string]bool{},
		}
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
		delivery = &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		line = "Operator answer, via attention board: TEST Option A [" + storeID + "]"
	})

	It(
		"keeps the answer retryable when attempt 1 typed the line without an Enter and attempt 2 finds nothing",
		func() {
			// Attempt 1: the text lands, but the composer reads busy with other text
			// at the Enter guard — the Enter is never sent.
			writer.onSend = func(text string) {
				if text == "\r" {
					writer.screens = []string{dtachScreen("")}
					return
				}
				writer.screens = []string{dtachScreen("some other text")}
			}
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("no Enter sent"))
			Expect(writer.sends).To(HaveLen(1), "the line was typed, no Enter")
			Expect(writer.sends[0]).To(Equal(dtachSent{socket: socket, text: line}))
			Expect(isUncertainDelivery(reason)).To(BeFalse(),
				"a refusal that sent no Enter is a genuine non-delivery")

			// Attempt 2: the composer no longer holds the line and the transcript does
			// not show it. No Enter was ever sent, so the answer is not "sent".
			writer.screens = []string{dtachScreen("")}
			verdict, reason = carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(isUncertainDelivery(reason)).To(BeFalse(),
				"no Enter was ever sent — the answer must not end as sent_unrecorded")
			Expect(reason).To(ContainSubstring("no Enter sent"))
			Expect(delivery.PendingLine).To(BeEmpty(),
				"the pending marker is cleared so the answer can be retried")

			// Attempt 3: the composer is empty — the answer is typed and submitted once.
			writer.onSend = func(text string) {
				if text == "\r" {
					writer.screens = []string{dtachScreen("")}
					transcript.holds[sessionID] = true
					return
				}
				writer.screens = []string{dtachScreen(text)}
			}
			verdict, reason = carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(writer.sends).To(HaveLen(3), "one line per attempt, one Enter")
			Expect(writer.sends[2]).To(Equal(dtachSent{socket: socket, text: "\r"}))
		},
	)

	It("does not prove non-delivery when the Enter guard refuses after an Enter was sent", func() {
		// The first Enter is sent and the pane then shows other text: attempt 2's
		// guard refuses, but an Enter already went out — the answer may be in the
		// session, so the marker must stay uncertain.
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("some other text")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).NotTo(ContainSubstring("no Enter sent"),
			"an Enter was already sent — never a safe-non-delivery marker")
		Expect(isUncertainDelivery(reason)).To(BeTrue())
		Expect(delivery.PendingEnterProven).To(BeFalse())
		Expect(delivery.PendingLine).NotTo(BeEmpty())
		Expect(writer.sends).To(HaveLen(2), "the line and one Enter")
	})

	It(
		"does not prove non-delivery when a re-entered submit refuses after an earlier Enter",
		func() {
			// dtachSubmit re-entered at attempt 1 (e.g. from dtachSubmitOwnLine) after
			// an earlier call already sent an Enter: the per-call attempt index must
			// not read as "no Enter was sent".
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			delivery.PendingEnterSent = true
			writer.screens = []string{dtachScreen("some other text")}
			verdict, reason := carrier.dtachSubmit(ctx, delivery, socket, line, false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).NotTo(ContainSubstring("no Enter sent"))
			Expect(isUncertainDelivery(reason)).To(BeTrue())
			Expect(delivery.PendingEnterProven).To(BeFalse())
		},
	)

	It("keeps the pending marker when the composer holds a late-drawing prefix", func() {
		// A proven marker is not proof when the composer now holds a prefix of
		// the line: the draft is still drawing, so the marker must stay.
		delivery.PendingLine = line
		delivery.PendingAt = 50
		delivery.HasPendingAt = true
		delivery.PendingEnterProven = true
		writer.screens = []string{dtachScreen(line[:len(line)/2])}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("did not type"))
		Expect(delivery.PendingLine).NotTo(BeEmpty())
		Expect(writer.sends).To(BeEmpty())
	})

	It("keeps the pending line uncertain after a draw timeout and never retypes", func() {
		// The draw wait never sees the text in the composer: the line may still
		// be in the pane, so the next attempt must stay uncertain, not clear the
		// marker and type a second copy.
		writer.onSend = func(text string) {
			if text == "\r" {
				return
			}
			writer.screens = []string{dtachScreen("")}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("submit not sent"))
		Expect(delivery.PendingEnterProven).To(BeFalse())
		Expect(delivery.PendingLine).NotTo(BeEmpty())
		Expect(writer.sends).To(HaveLen(1))

		writer.screens = []string{dtachScreen("")}
		verdict, reason = carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(isUncertainDelivery(reason)).To(BeTrue())
		Expect(reason).To(ContainSubstring("delivery uncertain"))
		Expect(writer.sends).To(HaveLen(1), "no second copy is typed")
	})

	It("never submits a second time a line the transcript already holds", func() {
		// Attempt 1 typed the line; the composer later cleared and the transcript
		// shows the line (it arrived). Attempt 2 must report delivered, not type again.
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen("some other text")}
		}
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
		Expect(verdict).To(Equal(DeliveryRetry))

		writer.screens = []string{dtachScreen("")}
		transcript.holds[sessionID] = true
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "TEST Option A", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("already delivered"))
		Expect(writer.sends).To(HaveLen(1), "no second line and no Enter")
	})
})
