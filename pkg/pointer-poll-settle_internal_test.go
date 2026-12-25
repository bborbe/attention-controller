// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// SC1: a held answer the Stop-hook pointer delivered is settled on the poll
// result in the transcript — the session's `attention-ask poll <id>` returned
// ANSWERED — and the typed arm types no copy of an answer the session already
// read. The sequence is the 2026-12-25 live check (invented ids): the hook
// pointed and claimed, the session polled ANSWERED at 21:21:11, and the typed
// arm retried at 21:26:23 after the claim lease lapsed.

import (
	"context"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the pointer-poll read settles the answer", func() {
	const (
		pollSessionID = "aaaaaaaa-1111-2222-3333-444444444444"
		pollTTY       = "/dev/ttys004"
	)
	var (
		ctx        context.Context
		clock      libtime.CurrentDateTime
		store      AttentionStore
		writer     *fakePaneWriter
		transcript *fakeTranscriptReader
		carrier    *paneCarrier
		job        AttentionWatcherJob
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		)
		writer = &fakePaneWriter{
			sessionTTY: map[string]string{pollSessionID: pollTTY},
			entries: map[string]SessionEntry{
				pollSessionID: {
					SessionID:  pollSessionID,
					PID:        4242,
					Entrypoint: "cli",
					CWD:        "/tmp/ws",
				},
			},
			panes:        map[int]Pane{7: {PaneID: 7, TTYName: pollTTY}},
			composer:     map[int]ComposerState{7: ComposerEmpty},
			composerLine: map[int]string{},
		}
		transcript = &fakeTranscriptReader{
			offsets:      map[string]int64{pollSessionID: 100},
			holds:        map[string]bool{},
			holdsAny:     map[string]bool{},
			turnEnded:    map[string]bool{},
			pollAnswered: map[string]bool{},
		}
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			intents:            store,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
		job = NewAttentionWatcherJob(
			store, carrier, nil, time.Hour, clock,
			WithAttentionWatcherTranscripts(transcript),
		)
	})

	// pushHeldAnswer pushes and answers one message card for the throwaway
	// session and returns it as the held card the arm sees.
	pushHeldAnswer := func() *Item {
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(pollSessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + pollSessionID),
			DedupKey:        "pointer-poll-settle",
			InterruptClass:  "pick",
			Payload:         "pick — 1. TEST yes · 2. TEST no",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.State).To(Equal(OpenState), "the answered card is held")
		Expect(answered.AnswerID).NotTo(BeEmpty())
		return answered
	}

	It("settles on the transcript's poll ANSWERED result and types no copy", func() {
		item := pushHeldAnswer()
		transcript.pollAnswered[pollSessionID] = true

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(),
			"the session already read the answer through attention-ask poll; no copy may be typed")
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(AnsweredState))
		Expect(settled.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome))
		Expect(report.Carrier).To(Equal(PointerPollCarrier))
	})

	It("still types the answer when the transcript holds no poll result", func() {
		item := pushHeldAnswer()
		// The transcript catches up with the typed line, as the TUI does.
		writer.onEnter = func() {
			transcript.holdsAny[pollSessionID] = true
		}

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).NotTo(BeEmpty(),
			"with no poll result the typed route carries the answer as before")
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Carrier).NotTo(Equal(PointerPollCarrier))
	})
})

var _ = Describe("transcriptPollAnswered", func() {
	const (
		itemID  = "bbbbbbbb111122223333444455556666"
		otherID = "dddddddd111122223333444455556666"
	)
	at := func(value string) time.Time {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		Expect(err).To(BeNil())
		return parsed
	}
	toolUse := func(id string, command string, ts string) string {
		return `{"type":"assistant","timestamp":"` + ts +
			`","message":{"role":"assistant","content":[{"type":"tool_use","id":"` + id +
			`","name":"Bash","input":{"command":"` + command + `"}}]}}`
	}
	toolResult := func(id string, text string, ts string) string {
		return `{"type":"user","timestamp":"` + ts +
			`","message":{"role":"user","content":[{"tool_use_id":"` + id +
			`","type":"tool_result","content":"` + text + `","is_error":false}]}}`
	}
	lines := func(parts ...string) []byte {
		return []byte(strings.Join(parts, "\n") + "\n")
	}

	It("matches a poll tool_use and its ANSWERED result after the answer time", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-12-25T21:21:11.462Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes\\nANSWERED_BY: operator", "2026-12-25T21:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-12-25T21:15:20Z"))).To(BeTrue())
	})

	It("does not match a poll result recorded before the answer time", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-12-25T21:10:00.000Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-12-25T21:10:00.500Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-12-25T21:15:20Z"))).To(BeFalse(),
			"a poll for an earlier answer generation cannot settle a reopened card")
	})

	It("does not match the pointer text alone", func() {
		raw := lines(
			`{"type":"user","timestamp":"2026-12-25T21:21:09.075Z","message":{"role":"user","content":"Stop hook feedback:\n[claude-wrapper answer-pointer]: Board card ` +
				itemID + ` (pick — 1. TEST yes · 2. TEST no) was answered at 2026-12-25T21:15:20Z while you were busy. Read the answer with ` + "`attention-ask poll " + itemID + "`" + ` and act on it."}}`,
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-12-25T21:15:20Z"))).To(BeFalse(),
			"the pointer text carries the item id, so the id alone is not a read")
	})

	It("does not match the item id in a closer line", func() {
		raw := lines(
			`{"type":"assistant","timestamp":"2026-12-25T21:13:56.192Z","message":{"role":"assistant","content":[{"type":"text","text":"👤 You: pick — 1. TEST yes · 2. TEST no ` +
				itemID + `"}]}}`,
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-12-25T21:15:20Z"))).To(BeFalse())
	})

	It("does not match a poll for a different item", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+otherID, "2026-12-25T21:21:11.462Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-12-25T21:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-12-25T21:15:20Z"))).To(BeFalse())
	})

	It("does not match a poll result that is not ANSWERED", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-12-25T21:21:11.462Z"),
			toolResult("tool-1", "OPEN", "2026-12-25T21:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-12-25T21:15:20Z"))).To(BeFalse())
	})

	It("does not match an ANSWERED result for another tool_use", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-12-25T21:21:11.462Z"),
			toolResult("tool-2", "ANSWERED: option: TEST yes", "2026-12-25T21:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-12-25T21:15:20Z"))).To(BeFalse())
	})
})
