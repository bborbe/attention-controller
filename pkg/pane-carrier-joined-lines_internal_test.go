// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("a composer holding joined carrier lines", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		tty       = "/dev/ttys004"
		cardA     = "aaaaaaaaaaaaaaaa"
		cardB     = "bbbbbbbbbbbbbbbb"
		answerA   = "Operator answer, via attention board: allow [" + cardA + "]"
		answerB   = "Operator answer, via attention board: deny [" + cardB + "]"
		gateLine  = "attention gate: cccccccccccccccc (worker): 5 minutes"
	)

	var (
		ctx     context.Context
		box     *sharedComposer
		base    *fakePaneWriter
		reader  *sharedTranscript
		store   *fakePaneTypedLineStore
		guard   *fakeAnswerGuard
		viaPane bool
		carrier *paneCarrier
	)

	newCarrier := func() *paneCarrier {
		var writer PaneTextWriter = &sharedPaneWriter{
			fakePaneWriter: base, boxes: map[int]*sharedComposer{7: box},
		}
		if !viaPane {
			writer = &sharedDtachWriter{
				fakeDtachWriter: &fakeDtachWriter{
					fakePaneWriter: base,
					sockets:        map[string]string{sessionID: "/tmp/a.sock"},
					statuses:       map[string]string{sessionID: "idle"},
				},
				box: box,
			}
		}
		c := &paneCarrier{
			writer:          writer,
			transcripts:     reader,
			typedLines:      store,
			submitWaitPolls: 3,
			submitAttempts:  2,
		}
		c.SetAnswerGuard(guard)
		return c
	}

	useRoute := func(pane bool) {
		viaPane = pane
		if !pane {
			base.panes = map[int]Pane{}
			base.sessionPanes = map[string]SessionPaneResult{
				sessionID: {Found: false, Reason: "no-pane"},
			}
		}
		carrier = newCarrier()
	}

	key := func() int {
		if viaPane {
			return 7
		}
		return dtachTypedKey(sessionID)
	}

	typed := func(line, card string) typedLine {
		return typedLine{
			sessionID: sessionID, line: line, bare: card == "", at: 100, hasAt: true,
			storeItemID: card,
		}
	}

	// join records the lines as typed one after the other with no Enter between.
	join := func(lines ...typedLine) {
		for _, line := range lines {
			carrier.rememberTyped(ctx, key(), line)
			box.text += line.line
		}
	}

	sendAnswer := func(card, text string) DeliveryVerdict {
		verdict, _ := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: sessionID, StoreItemID: card}, text, false,
		)
		return verdict
	}

	sendGate := func() DeliveryVerdict {
		verdict, _ := carrier.TypeIntoPane(ctx, &PaneDelivery{SessionID: sessionID}, gateLine, true)
		return verdict
	}

	BeforeEach(func() {
		ctx = context.Background()
		box = &sharedComposer{}
		base = &fakePaneWriter{
			sessionTTY: map[string]string{sessionID: tty},
			entries: map[string]SessionEntry{
				sessionID: {SessionID: sessionID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes: map[int]Pane{7: {PaneID: 7, TTYName: tty}},
		}
		reader = &sharedTranscript{
			fakeTranscriptReader: &fakeTranscriptReader{offsets: map[string]int64{sessionID: 100}},
			boxes:                map[string]*sharedComposer{sessionID: box},
		}
		store = &fakePaneTypedLineStore{}
		guard = &fakeAnswerGuard{waiting: true}
	})

	DescribeTable("is submitted with exactly one Enter, and each line counts as delivered once",
		func(pane bool, answerFirst bool, restart bool) {
			useRoute(pane)
			first, second := typed(answerA, cardA), typed(gateLine, "")
			if !answerFirst {
				first, second = second, first
			}
			join(first, second)
			if restart {
				carrier = newCarrier()
			}

			Expect(sendGate()).To(Equal(DeliveryOK))
			Expect(sendAnswer(cardA, "allow")).To(Equal(DeliveryOK))
			Expect(box.enters).To(Equal(1))
			Expect(box.submitted()).To(Equal([]string{first.line + second.line}))
			Expect(box.read()).To(BeEmpty())
			Expect(store.lines).To(BeEmpty())
		},
		Entry("pane, answer first", true, true, false),
		Entry("pane, gate line first", true, false, false),
		Entry("pane, answer first, after a restart", true, true, true),
		Entry("pane, gate line first, after a restart", true, false, true),
		Entry("dtach, answer first", false, true, false),
		Entry("dtach, gate line first", false, false, false),
		Entry("dtach, answer first, after a restart", false, true, true),
		Entry("dtach, gate line first, after a restart", false, false, true),
	)

	DescribeTable("submits two joined answers with one Enter", func(pane bool) {
		useRoute(pane)
		join(typed(answerA, cardA), typed(answerB, cardB))
		Expect(sendAnswer(cardB, "deny")).To(Equal(DeliveryOK))
		Expect(sendAnswer(cardA, "allow")).To(Equal(DeliveryOK))
		Expect(box.enters).To(Equal(1))
		Expect(box.submitted()).To(Equal([]string{answerA + answerB}))
		Expect(guard.calls).To(BeNumerically(">=", 2))
	},
		Entry("pane", true),
		Entry("dtach", false),
	)

	It("submits three joined lines with one Enter", func() {
		useRoute(true)
		join(typed(answerA, cardA), typed(gateLine, ""), typed(answerB, cardB))
		Expect(sendGate()).To(Equal(DeliveryOK))
		Expect(box.enters).To(Equal(1))
		Expect(box.submitted()).To(Equal([]string{answerA + gateLine + answerB}))
	})

	DescribeTable("is submitted before a later delivery types its own line", func(pane bool) {
		useRoute(pane)
		join(typed(answerA, cardA), typed(gateLine, ""))
		Expect(sendAnswer(cardB, "deny")).To(Equal(DeliveryOK))
		Expect(box.submitted()).To(Equal([]string{answerA + gateLine, answerB}))
		Expect(box.enters).To(Equal(2))
	},
		Entry("pane", true),
		Entry("dtach", false),
	)

	DescribeTable(
		"gets no Enter and keeps its text when a human touched it",
		func(pane bool, edit func(string) string) {
			useRoute(pane)
			join(typed(answerA, cardA), typed(gateLine, ""))
			box.text = edit(box.text)
			before := box.text
			Expect(sendGate()).To(Equal(DeliveryRetry))
			Expect(sendAnswer(cardA, "allow")).To(Equal(DeliveryRetry))
			Expect(box.enters).To(Equal(0))
			Expect(box.read()).To(Equal(before))
		},
		Entry("pane, prefix", true, func(s string) string { return "x" + s }),
		Entry("pane, suffix", true, func(s string) string { return s + " x" }),
		Entry(
			"pane, text between the lines",
			true,
			func(string) string { return answerA + " " + gateLine },
		),
		Entry("pane, one character missing", true, func(s string) string { return s[:len(s)-1] }),
		Entry("dtach, prefix", false, func(s string) string { return "x" + s }),
		Entry("dtach, suffix", false, func(s string) string { return s + " x" }),
		Entry("dtach, one character missing", false, func(s string) string { return s[:len(s)-1] }),
	)

	DescribeTable("gets no Enter when an answer in it no longer waits", func(pane bool) {
		useRoute(pane)
		join(typed(answerA, cardA), typed(gateLine, ""))
		guard.waiting = false
		Expect(sendGate()).To(Equal(DeliveryRetry))
		Expect(guard.last.StoreItemID).To(Equal(cardA))
		Expect(box.enters).To(Equal(0))
		Expect(box.read()).To(Equal(answerA + gateLine))
	},
		Entry("pane", true),
		Entry("dtach", false),
	)

	It("gets no Enter when one of its lines already reached the session", func() {
		useRoute(true)
		join(typed(answerA, cardA), typed(gateLine, ""))
		box.turns = []string{answerA}
		Expect(sendGate()).To(Equal(DeliveryRetry))
		Expect(box.enters).To(Equal(0))
	})

	It("gets no Enter when a slash command is part of it", func() {
		useRoute(true)
		join(typed("/compact", ""), typed(gateLine, ""))
		Expect(sendGate()).To(Equal(DeliveryRetry))
		Expect(box.enters).To(Equal(0))
	})

	It("ties an answer without an answer id to its card by the stamp in its line", func() {
		const stamp = "2026-01-02T03:04:05Z"
		useRoute(true)
		join(
			typed("Operator answer, via attention board: allow ["+cardA+" @ "+stamp+"]", cardA),
			typed(gateLine, ""),
		)
		Expect(sendGate()).To(Equal(DeliveryOK))
		Expect(guard.last.StoreItemID).To(Equal(cardA))
		Expect(guard.last.AnswerStamp).To(Equal(stamp))
	})

	It("gets no Enter when an answer in it names no card", func() {
		useRoute(true)
		untied := typed("Operator answer, via attention board: allow", "")
		untied.bare = false
		join(untied, typed(gateLine, ""))
		Expect(sendGate()).To(Equal(DeliveryRetry))
		Expect(box.enters).To(Equal(0))
	})

	DescribeTable("never gets a second Enter when the first one was swallowed",
		func(pane bool, restart bool) {
			useRoute(pane)
			box.swallowEnter = true
			join(typed(answerA, cardA), typed(gateLine, ""))
			for i := 0; i < 3; i++ {
				Expect(sendGate()).To(Equal(DeliveryRetry))
				if restart {
					carrier = newCarrier()
				}
			}
			Expect(sendAnswer(cardA, "allow")).To(Equal(DeliveryRetry))
			Expect(box.enters).To(Equal(1))
		},
		Entry("pane", true, false),
		Entry("pane, after a restart", true, true),
		Entry("dtach", false, false),
		Entry("dtach, after a restart", false, true),
	)

	// The two ids of a continued session hold separate typing turns, so both can
	// reach the same pane at once.
	DescribeTable("gets one Enter when two ids of one session recover it at the same time",
		func(swallow bool) {
			const otherID = "99999999-aaaa-bbbb-cccc-dddddddddddd"
			base.sessionTTY[otherID] = tty
			base.entries[otherID] = SessionEntry{
				SessionID: otherID, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws",
			}
			reader.offsets[otherID] = 100
			reader.boxes[otherID] = box
			useRoute(true)
			box.swallowEnter = swallow
			join(typed(answerA, cardA), typed(gateLine, ""))
			var during DeliveryVerdict
			carrier.SetAnswerGuard(&hookedAnswerGuard{fakeAnswerGuard: guard, onFirst: func() {
				during, _ = carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: otherID}, gateLine, true,
				)
			}})

			verdict, reason := carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: sessionID, StoreItemID: cardA}, "allow", false,
			)

			Expect(box.enters).To(Equal(1))
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).NotTo(ContainSubstring("no Enter sent"))
			if swallow {
				Expect(during).To(Equal(DeliveryRetry))
				return
			}
			Expect(during).To(Equal(DeliveryOK))
			Expect(sendAnswer(cardA, "allow")).To(Equal(DeliveryOK))
			Expect(box.enters).To(Equal(1))
			Expect(box.submitted()).To(Equal([]string{answerA + gateLine}))
		},
		Entry("the other Enter submits the text", false),
		Entry("the other Enter is swallowed", true),
	)

	It("gets no Enter when the Enter could not be recorded first", func() {
		useRoute(true)
		join(typed(answerA, cardA), typed(gateLine, ""))
		store.err = errors.New("banana")
		Expect(sendGate()).To(Equal(DeliveryRetry))
		Expect(box.enters).To(Equal(0))

		store.err = nil
		Expect(sendGate()).To(Equal(DeliveryOK))
		Expect(box.enters).To(Equal(1))
	})

	// Another id of the session can type its next line as soon as the joined text
	// left the composer, before the first delivery cleans up its record.
	DescribeTable("keeps the record of a line typed right after the joined text landed",
		func(next typedLine) {
			useRoute(true)
			join(typed(answerA, cardA), typed(gateLine, ""))
			carrier.transcripts = &hookedTranscript{sharedTranscript: reader, onLanded: func() {
				carrier.rememberTyped(ctx, 7, next)
			}}
			Expect(sendGate()).To(Equal(DeliveryOK))
			Expect(carrier.typed[7].line).To(Equal(next.line))
			Expect(carrier.typed[7].joinEntered).To(BeFalse())
			Expect(carrier.typed[7].earlier).To(BeEmpty())
			Expect(store.lines[7].Line).To(Equal(next.line))
			Expect(store.lines[7].Earlier).To(BeEmpty())
		},
		Entry("another line", typed(answerB, cardB)),
		Entry("the same gate line again", typed(gateLine, "")),
	)

	// The typed-line record alone carries the one Enter. A second mark per answer
	// could be written for some answers and not for others.
	DescribeTable(
		"marks no single answer as having got an Enter",
		func(recordErr error, enters int) {
			useRoute(true)
			intents := &fakeSubmitIntents{}
			carrier.intents = intents
			join(typed(answerA, cardA), typed(gateLine, ""), typed(answerB, cardB))
			store.err = recordErr
			sendGate()
			Expect(box.enters).To(Equal(enters))
			Expect(intents.enters).To(BeEmpty())
		},
		Entry("when the Enter is sent", nil, 1),
		Entry("when the Enter could not be recorded", errors.New("banana"), 0),
	)

	It("never types an answer again whose joined text left the composer without proof", func() {
		useRoute(true)
		box.swallowEnter = true
		join(typed(answerA, cardA), typed(gateLine, ""))
		Expect(sendGate()).To(Equal(DeliveryRetry))
		Expect(box.enters).To(Equal(1))
		// The text is gone, the transcript does not show it, and a restart left
		// only the intent, which carries no Enter mark.
		box.text = ""
		carrier = newCarrier()
		carrier.intents = &fakeSubmitIntents{
			intent: &SubmitIntent{Line: answerA, Offset: 100, HasOffset: true},
		}
		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: sessionID, StoreItemID: cardA}, "allow", false,
		)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(isUncertainDelivery(reason)).To(BeTrue())
		Expect(box.read()).To(BeEmpty())
		Expect(box.enters).To(Equal(1))
	})

	It("stays blocked when the record holds only the last line", func() {
		useRoute(true)
		store.lines = map[int]PaneTypedLine{
			7: {SessionID: sessionID, Line: gateLine, Bare: true, At: 100, HasAt: true},
		}
		box.text = answerA + gateLine
		Expect(sendGate()).To(Equal(DeliveryRetry))
		Expect(box.enters).To(Equal(0))
	})

	It("does not report a third delivery as possibly sent while the box waits", func() {
		useRoute(true)
		box.swallowEnter = true
		join(typed(answerA, cardA), typed(gateLine, ""))
		_, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: sessionID, StoreItemID: cardB}, "deny", false,
		)
		Expect(isUncertainDelivery(reason)).To(BeFalse())
		_, reason = carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: sessionID, StoreItemID: cardA}, "allow", false,
		)
		Expect(isUncertainDelivery(reason)).To(BeTrue())
	})

	It("recognises a join the terminal wrapped", func() {
		useRoute(true)
		join(typed(answerA, cardA), typed(gateLine, ""))
		text := answerA + gateLine
		_, ok := carrier.joinedLines(7, "", ComposerObservation{
			State: ComposerBusy, Live: true, Rows: []string{text[:70], text[70:]},
		})
		Expect(ok).To(BeTrue())
	})

	It("tells the answer arm that its line is part of a join until the Enter was sent", func() {
		useRoute(true)
		box.swallowEnter = true
		join(typed(answerA, cardA), typed(gateLine, ""))
		delivery := &PaneDelivery{SessionID: sessionID, StoreItemID: cardA}
		obs, ok := carrier.ObserveDeliveryComposer(ctx, delivery)
		Expect(ok).To(BeTrue())
		Expect(carrier.ComposerHoldsJoinedLine(ctx, delivery, obs, answerA)).To(BeTrue())
		Expect(carrier.ComposerHoldsJoinedLine(ctx, delivery, obs, answerB)).To(BeFalse())
		Expect(sendGate()).To(Equal(DeliveryRetry))
		Expect(carrier.ComposerHoldsJoinedLine(ctx, delivery, obs, answerA)).To(BeFalse())
	})
})

// hookedAnswerGuard runs onFirst inside its first call: the moment between the
// carrier's checks and its Enter.
type hookedAnswerGuard struct {
	*fakeAnswerGuard
	onFirst func()
}

func (g *hookedAnswerGuard) DeliveryAnswerStillWaiting(
	ctx context.Context,
	delivery *PaneDelivery,
) bool {
	if hook := g.onFirst; hook != nil {
		g.onFirst = nil
		hook()
	}
	return g.fakeAnswerGuard.DeliveryAnswerStillWaiting(ctx, delivery)
}

// hookedTranscript runs onLanded once, when it first proves the last line of a
// submitted text: the moment between the proof and the carrier's clean-up.
type hookedTranscript struct {
	*sharedTranscript
	onLanded func()
	proven   int
}

func (t *hookedTranscript) HoldsLine(sessionID, line string, since *int64) bool {
	if !t.sharedTranscript.HoldsLine(sessionID, line, since) {
		return false
	}
	t.proven++
	if hook := t.onLanded; hook != nil && t.proven == 2 {
		t.onLanded = nil
		hook()
	}
	return true
}

// HoldsLineAcrossContinuation keeps the landing hook on the continuation path:
// the embedded fake would otherwise skip the counter.
func (t *hookedTranscript) HoldsLineAcrossContinuation(
	sessionID, line string, since *int64, _ string, _ time.Time,
) bool {
	return t.HoldsLine(sessionID, line, since)
}
