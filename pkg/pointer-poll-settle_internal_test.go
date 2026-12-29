// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// SC1: a held answer the Stop-hook pointer delivered is settled on the poll
// result in the transcript — the session's `attention-ask poll <id>` returned
// ANSWERED — and the typed arm types no copy of an answer the session already
// read. The sequence is the live check shape (invented ids): the hook pointed
// and claimed, the session polled ANSWERED, and the typed arm retried after
// the claim lease lapsed.

import (
	"context"
	"errors"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// failingGetStore fails every card read, to pin the guard's fail-closed path.
type failingGetStore struct {
	AttentionStore
}

func (f failingGetStore) Get(ctx context.Context, itemID ItemID) (*Item, error) {
	return nil, errors.New("store read failed")
}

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

	// The delivery arm's guard re-reads the card directly before the Enter, so
	// an answer taken between the start of the attempt and the keystroke is
	// never pressed into the session.
	Describe("DeliveryAnswerStillWaiting", func() {
		deliveryFor := func(item *Item) *PaneDelivery {
			return &PaneDelivery{
				SessionID:   pollSessionID,
				StoreItemID: string(item.ItemID),
				AnswerID:    item.AnswerID,
			}
		}
		guard := func() DeliveryAnswerGuard {
			g, ok := job.(DeliveryAnswerGuard)
			Expect(ok).To(BeTrue(), "the watcher job implements the delivery answer guard")
			return g
		}

		It("is true while the card waits for the current answer", func() {
			item := pushHeldAnswer()
			Expect(guard().DeliveryAnswerStillWaiting(ctx, deliveryFor(item))).To(BeTrue())
		})

		It("is false once the transcript holds the poll ANSWERED result", func() {
			item := pushHeldAnswer()
			transcript.pollAnswered[pollSessionID] = true
			Expect(guard().DeliveryAnswerStillWaiting(ctx, deliveryFor(item))).To(BeFalse(),
				"the pointer poll already took the answer")
		})

		It("is false for a withdrawn card", func() {
			item := pushHeldAnswer()
			// A held card is closable once an arm has looked at the answer; the
			// arm-named close is the legal withdrawal.
			_, err := store.RecordAttempt(
				ctx, item.ItemID, attentionWatcherCarrier, RetriedOutcome, pollSessionID,
			)
			Expect(err).To(BeNil())
			_, err = store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())
			Expect(guard().DeliveryAnswerStillWaiting(ctx, deliveryFor(item))).To(BeFalse())
		})

		It("is false for a superseded answer", func() {
			item := pushHeldAnswer()
			delivery := deliveryFor(item)
			delivery.AnswerID = AnswerID("another-answer-generation")
			Expect(guard().DeliveryAnswerStillWaiting(ctx, delivery)).To(BeFalse())
		})

		// A delivery built for a pre-change answer (empty answer id) must not
		// pass once the card carries a newer answer generation.
		It("is false when a pre-change delivery meets a newer answer generation", func() {
			item := pushHeldAnswer()
			delivery := deliveryFor(item)
			delivery.AnswerID = ""
			Expect(guard().DeliveryAnswerStillWaiting(ctx, delivery)).To(BeFalse())
		})

		// A legacy delivery (a stranded answer line restored from a record written
		// before the answer id was stored) carries no answer id; its answered-at
		// stamp ties it to the card's current answer.
		It("is true for a legacy delivery tied by its answered-at stamp", func() {
			item := pushHeldAnswer()
			delivery := deliveryFor(item)
			delivery.AnswerID = ""
			delivery.AnswerStamp = item.AnsweredAt.Time().UTC().Format(time.RFC3339)
			Expect(guard().DeliveryAnswerStillWaiting(ctx, delivery)).To(BeTrue())
		})

		It("is false when the delivery's answered-at stamp differs from the card", func() {
			item := pushHeldAnswer()
			delivery := deliveryFor(item)
			delivery.AnswerStamp = "2000-01-01T00:00:00Z"
			Expect(guard().DeliveryAnswerStillWaiting(ctx, delivery)).To(BeFalse())
		})

		It("is false when the store read fails", func() {
			item := pushHeldAnswer()
			failing := NewAttentionWatcherJob(
				failingGetStore{AttentionStore: store}, carrier, nil, time.Hour, clock,
				WithAttentionWatcherTranscripts(transcript),
			)
			g, ok := failing.(DeliveryAnswerGuard)
			Expect(ok).To(BeTrue())
			Expect(g.DeliveryAnswerStillWaiting(ctx, deliveryFor(item))).To(BeFalse(),
				"a store read error fails closed")
		})

		It("is false for an answer already delivered", func() {
			item := pushHeldAnswer()
			transcript.pollAnswered[pollSessionID] = true
			Expect(job.DeliverOnce(ctx)).To(Succeed())
			// Clear the poll evidence so the delivered state itself is what the
			// guard refuses, not the pointer-poll branch.
			transcript.pollAnswered[pollSessionID] = false
			Expect(guard().DeliveryAnswerStillWaiting(ctx, deliveryFor(item))).To(BeFalse())
		})

		// A legacy delivery (no answer id) whose stamp differs from the card's
		// answered_at is a superseded answer: refused through the stamp branch.
		It("is false when a legacy delivery's answered-at stamp differs", func() {
			item := pushHeldAnswer()
			delivery := deliveryFor(item)
			delivery.AnswerID = ""
			delivery.AnswerStamp = "2000-01-01T00:00:00Z"
			Expect(guard().DeliveryAnswerStillWaiting(ctx, delivery)).To(BeFalse())
		})

		// A non-bare delivery that names no card (a stranded answer line restored
		// from a record written before the card id was stored) cannot be re-read,
		// so it fails closed. Bare wake lines skip the guard in the carrier.
		It("is false when the delivery names no card", func() {
			Expect(guard().DeliveryAnswerStillWaiting(ctx, &PaneDelivery{
				SessionID: pollSessionID,
			})).To(BeFalse())
		})

		It("is false for a missing card", func() {
			Expect(guard().DeliveryAnswerStillWaiting(ctx, &PaneDelivery{
				SessionID:   pollSessionID,
				StoreItemID: "ffffffffffffffffffffffffffffffff",
			})).To(BeFalse())
		})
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
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-01-02T10:21:11.462Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes\\nANSWERED_BY: operator", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeTrue())
	})

	It("does not match a poll result recorded before the answer time", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-01-02T10:10:00.000Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:10:00.500Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse(),
			"a poll for an earlier answer generation cannot settle a reopened card")
	})

	It("does not match the pointer text alone", func() {
		raw := lines(
			`{"type":"user","timestamp":"2026-01-02T10:21:09.075Z","message":{"role":"user","content":"Stop hook feedback:\n[claude-wrapper answer-pointer]: Board card ` +
				itemID + ` (pick — 1. TEST yes · 2. TEST no) was answered at 2026-01-02T10:15:20Z while you were busy. Read the answer with ` + "`attention-ask poll " + itemID + "`" + ` and act on it."}}`,
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse(),
			"the pointer text carries the item id, so the id alone is not a read")
	})

	It("does not match the item id in a closer line", func() {
		raw := lines(
			`{"type":"assistant","timestamp":"2026-01-02T10:13:56.192Z","message":{"role":"assistant","content":[{"type":"text","text":"👤 You: pick — 1. TEST yes · 2. TEST no ` +
				itemID + `"}]}}`,
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse())
	})

	It("does not match a poll for a different item", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+otherID, "2026-01-02T10:21:11.462Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse())
	})

	It("does not match a poll result that is not ANSWERED", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-01-02T10:21:11.462Z"),
			toolResult("tool-1", "OPEN", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse())
	})

	It("does not match an ANSWERED result for another tool_use", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-01-02T10:21:11.462Z"),
			toolResult("tool-2", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse())
	})
})
