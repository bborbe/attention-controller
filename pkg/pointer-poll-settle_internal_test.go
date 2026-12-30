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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	It("keeps the typed delivery route when a confirmation poll lands after the typing", func() {
		item := pushHeldAnswer()
		// The transcript catches up with the typed line, as the TUI does.
		writer.onEnter = func() {
			transcript.holdsAny[pollSessionID] = true
		}

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		typed, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(typed.Outcome).To(Equal(DeliveredOutcome))
		Expect(typed.Carrier).NotTo(Equal(PointerPollCarrier))
		typedSends := len(writer.sent)
		Expect(typedSends).NotTo(BeZero())

		// The session confirms the answer afterwards with its own poll.
		transcript.pollAnswered[pollSessionID] = true
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(HaveLen(typedSends), "nothing is typed again")
		after, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(after.Carrier).To(Equal(typed.Carrier),
			"a confirmation poll after typing must not change the recorded delivery route")
		Expect(after.Carrier).NotTo(Equal(PointerPollCarrier))
		Expect(after.Outcome).To(Equal(DeliveredOutcome))
	})
})

var _ = Describe("transcriptPollAnswered", func() {
	const (
		itemID  = "bbbbbbbb111122223333444455556666"
		otherID = "dddddddd111122223333444455556666"
		thirdID = "eeeeeeee111122223333444455556666"
	)
	at := func(value string) time.Time {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		Expect(err).To(BeNil())
		return parsed
	}
	toolUse := func(id string, command string, ts string) string {
		encoded, err := json.Marshal(command)
		Expect(err).To(BeNil())
		return `{"type":"assistant","timestamp":"` + ts +
			`","message":{"role":"assistant","content":[{"type":"tool_use","id":"` + id +
			`","name":"Bash","input":{"command":` + string(encoded) + `}}]}}`
	}
	toolResult := func(id string, text string, ts string) string {
		return `{"type":"user","timestamp":"` + ts +
			`","message":{"role":"user","content":[{"tool_use_id":"` + id +
			`","type":"tool_result","content":"` + text + `","is_error":false}]}}`
	}
	toolResultError := func(id string, text string, ts string) string {
		return `{"type":"user","timestamp":"` + ts +
			`","message":{"role":"user","content":[{"tool_use_id":"` + id +
			`","type":"tool_result","content":"` + text + `","is_error":true}]}}`
	}
	lines := func(parts ...string) []byte {
		return []byte(strings.Join(parts, "\n") + "\n")
	}

	It("matches a poll tool_use and its ANSWERED result after the answer time", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-01-02T10:21:11.462Z"),
			toolResult(
				"tool-1",
				"ANSWERED: option: TEST yes\\nANSWERED_BY: operator",
				"2026-01-02T10:21:11.989Z",
			),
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

	It("matches the attention-ask.py script form a session really runs", func() {
		raw := lines(
			toolUse("tool-1",
				"python3 /opt/scripts/attention-ask.py poll "+itemID,
				"2026-01-02T10:21:11.462Z"),
			toolResult(
				"tool-1",
				"ANSWERED: option: TEST yes\\nANSWERED_BY: operator",
				"2026-01-02T10:21:11.989Z",
			),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeTrue())
	})

	It("matches a poll with a path to the attention-ask binary", func() {
		raw := lines(
			toolUse(
				"tool-1",
				"/usr/local/bin/attention-ask poll "+itemID,
				"2026-01-02T10:21:11.462Z",
			),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeTrue())
	})

	It("matches a poll inside a wrapper command", func() {
		raw := lines(
			toolUse(
				"tool-1",
				"/opt/scripts/wait-bounded.sh 28800 'python3 /x/scripts/attention-ask.py poll "+itemID+
					" | grep -q \"^ANSWERED\"'",
				"2026-01-02T10:21:11.462Z",
			),
			toolResult(
				"tool-1",
				"starting wait\\nANSWERED: option: TEST yes\\nTERMINAL: 0",
				"2026-01-02T10:21:11.989Z",
			),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeTrue())
	})

	It("matches a poll through a variable holding the script path", func() {
		raw := lines(
			toolUse("tool-1",
				"A=/x/scripts/attention-ask.py; python3 \"$A\" poll "+itemID,
				"2026-01-02T10:21:11.462Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeTrue())
	})

	It("does not match a poll of an id that only shares a prefix", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID+"ff", "2026-01-02T10:21:11.462Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse(),
			"the full 32-character id must follow poll")
	})

	It("does not match a command that polls several item ids", func() {
		raw := lines(
			toolUse("tool-1",
				"attention-ask poll "+itemID+"; attention-ask poll "+otherID,
				"2026-01-02T10:21:11.462Z"),
			toolResult(
				"tool-1",
				"ANSWERED: option: TEST yes\\nANSWERED: option: TEST yes",
				"2026-01-02T10:21:11.989Z",
			),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse(),
			"a result that cannot be tied to exactly one polled id is not a receipt")
	})

	It("does not match a DECLINED or NOT_OPERATOR_ANSWERED result", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-01-02T10:21:11.462Z"),
			toolResult(
				"tool-1",
				"DECLINED: no answer\\nNOT_OPERATOR_ANSWERED: x",
				"2026-01-02T10:21:11.989Z",
			),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse())
	})

	It("does not match an error result that mentions ANSWERED", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-01-02T10:21:11.462Z"),
			toolResultError("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse())
	})

	It("does not match a background poll whose result is only the launch line", func() {
		raw := lines(
			toolUse("tool-1", "attention-ask poll "+itemID, "2026-01-02T10:21:11.462Z"),
			toolResult(
				"tool-1",
				"Command running in background with ID: b4jszf96e. Output is being written to: /tmp/x.output",
				"2026-01-02T10:21:11.989Z",
			),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse())
	})

	It(
		"does not count a literal poll when the same command also polls other ids through a variable",
		func() {
			raw := lines(
				toolUse("tool-1",
					"attention-ask poll "+itemID+"; for c in "+otherID+" "+thirdID+
						"; do attention-ask poll $c; done",
					"2026-01-02T10:21:11.462Z"),
				toolResult(
					"tool-1",
					"OPEN\\nANSWERED: option: TEST yes",
					"2026-01-02T10:21:11.989Z",
				),
			)

			Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse(),
				"a poll call whose argument is a variable cannot be tied to this id")
		},
	)

	It("does not count a literal poll when the command also polls a quoted variable", func() {
		raw := lines(
			toolUse("tool-1",
				"attention-ask poll "+itemID+"; attention-ask poll \"$B\"",
				"2026-01-02T10:21:11.462Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse())
	})

	It("counts the same id polled twice when the result holds ANSWERED", func() {
		raw := lines(
			toolUse("tool-1",
				"attention-ask poll "+itemID+"; attention-ask poll "+itemID,
				"2026-01-02T10:21:11.462Z"),
			toolResult("tool-1", "OPEN\\nANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeTrue())
	})

	It("does not count an echo that only mentions the poll", func() {
		raw := lines(
			toolUse("tool-1", "echo \"attention-ask poll "+itemID+"\"", "2026-01-02T10:21:11.462Z"),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse(),
			"echo only mentions the poll text")
	})

	It("does not count a grep that only mentions the poll", func() {
		raw := lines(
			toolUse(
				"tool-1",
				"grep -rn \"attention-ask poll "+itemID+"\" /tmp/notes",
				"2026-01-02T10:21:11.462Z",
			),
			toolResult("tool-1", "ANSWERED: option: TEST yes", "2026-01-02T10:21:11.989Z"),
		)

		Expect(transcriptPollAnswered(raw, itemID, at("2026-01-02T10:15:20Z"))).To(BeFalse(),
			"grep only searches for the poll text")
	})
})

var _ = Describe("a polled answer settles with no pane and zero keys", func() {
	const polledSessionID = "aaaaaaaa-1111-2222-3333-444444444444"

	var (
		ctx     context.Context
		clock   libtime.CurrentDateTime
		store   AttentionStore
		writer  *fakePaneWriter
		carrier *paneCarrier
		job     AttentionWatcherJob
		root    string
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
		// No WezTerm pane on the session's tty: only the transcript's poll
		// result can settle this answer.
		writer = &fakePaneWriter{
			sessionTTY: map[string]string{polledSessionID: "/dev/ttys096"},
			entries: map[string]SessionEntry{
				polledSessionID: {
					SessionID:  polledSessionID,
					PID:        4242,
					Entrypoint: "cli",
					CWD:        "/tmp/ws",
				},
			},
			panes:        map[int]Pane{},
			composer:     map[int]ComposerState{},
			composerLine: map[int]string{},
		}
		root = GinkgoT().TempDir()
		reader := NewTranscriptReader(root)
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        reader,
			intents:            store,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
		job = NewAttentionWatcherJob(
			store, carrier, nil, time.Hour, clock,
			WithAttentionWatcherTranscripts(reader),
		)
	})

	It(
		"settles on a poll ANSWERED result in the attention-ask.py form with no pane and zero keys",
		func() {
			item, err := store.Push(ctx, PushRequest{
				ProducerID:      ProducerID(polledSessionID),
				ProducerKind:    SessionProducerKind,
				LivenessRef:     LivenessRef("session:" + polledSessionID),
				DedupKey:        "pointer-poll-no-pane",
				InterruptClass:  "pick",
				Payload:         "pick — 1. TEST yes · 2. TEST no",
				AnswerMechanism: MessageAnswerMechanism,
			})
			Expect(err).To(BeNil())
			answered, err := store.Answer(
				ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			Expect(answered.AnsweredAt).NotTo(BeNil())

			at := answered.AnsweredAt.Time().Add(time.Second).UTC().Format(time.RFC3339Nano)
			projectDir := filepath.Join(root, "project")
			Expect(os.MkdirAll(projectDir, 0o750)).To(Succeed())
			transcript := `{"type":"assistant","timestamp":"` + at +
				`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"python3 /x/scripts/attention-ask.py poll ` +
				string(item.ItemID) + `"}}]}}` + "\n" +
				`{"type":"user","timestamp":"` + at +
				`","message":{"role":"user","content":[{"tool_use_id":"tool-1","type":"tool_result","content":"ANSWERED: option: TEST yes","is_error":false}]}}` + "\n"
			Expect(os.WriteFile(
				filepath.Join(projectDir, polledSessionID+".jsonl"), []byte(transcript), 0o600,
			)).To(Succeed())

			Expect(job.DeliverOnce(ctx)).To(Succeed())

			Expect(writer.sent).To(BeEmpty(),
				"the session already read the answer through attention-ask poll; nothing may be typed")
			settled, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(settled.State).To(Equal(AnsweredState))
			Expect(settled.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Outcome).To(Equal(DeliveredOutcome))
			Expect(report.Carrier).To(Equal(PointerPollCarrier))
		},
	)

	It(
		"settles on a background task's output read with the ANSWERED line and types nothing",
		func() {
			item, err := store.Push(ctx, PushRequest{
				ProducerID:      ProducerID(polledSessionID),
				ProducerKind:    SessionProducerKind,
				LivenessRef:     LivenessRef("session:" + polledSessionID),
				DedupKey:        "pointer-poll-background-read",
				InterruptClass:  "pick",
				Payload:         "pick — 1. TEST yes · 2. TEST no",
				AnswerMechanism: MessageAnswerMechanism,
			})
			Expect(err).To(BeNil())
			answered, err := store.Answer(
				ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			Expect(answered.AnsweredAt).NotTo(BeNil())

			at := answered.AnsweredAt.Time().Add(time.Second).UTC().Format(time.RFC3339Nano)
			outputPath := "/tmp/attention-spec/tasks/task-a.output"
			command, err := json.Marshal(
				"sleep 5; /tmp/attention-spec/watch-card.sh /tmp/attention-spec/card.id four",
			)
			Expect(err).To(BeNil())
			launch, err := json.Marshal(
				"Command running in background with ID: task-a. Output is being written to: " +
					outputPath + ". You will be notified when it completes — do not poll.",
			)
			Expect(err).To(BeNil())
			readCommand, err := json.Marshal("cat " + outputPath)
			Expect(err).To(BeNil())
			answerText, err := json.Marshal(
				"TERMINAL: four spots 0\n" + string(item.ItemID) +
					"\nANSWERED: option: TEST yes\nANSWERED_BY: operator",
			)
			Expect(err).To(BeNil())
			transcript := `{"type":"assistant","timestamp":"` + at +
				`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-bg","name":"Bash","input":{"command":` +
				string(command) + `,"run_in_background":true}}]}}` + "\n" +
				`{"type":"user","timestamp":"` + at +
				`","message":{"role":"user","content":[{"tool_use_id":"tool-bg","type":"tool_result","content":` +
				string(launch) + `,"is_error":false}]}}` + "\n" +
				`{"type":"assistant","timestamp":"` + at +
				`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-cat","name":"Bash","input":{"command":` +
				string(readCommand) + `}}]}}` + "\n" +
				`{"type":"user","timestamp":"` + at +
				`","message":{"role":"user","content":[{"tool_use_id":"tool-cat","type":"tool_result","content":` +
				string(answerText) + `,"is_error":false}]}}` + "\n"
			projectDir := filepath.Join(root, "project")
			Expect(os.MkdirAll(projectDir, 0o750)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(projectDir, polledSessionID+".jsonl"), []byte(transcript), 0o600,
			)).To(Succeed())

			Expect(job.DeliverOnce(ctx)).To(Succeed())

			Expect(writer.sent).To(BeEmpty(),
				"the session already read the answer from the background task's output; nothing may be typed")
			settled, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(settled.State).To(Equal(AnsweredState))
			Expect(settled.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Outcome).To(Equal(DeliveredOutcome))
			Expect(report.Carrier).To(Equal(PointerPollCarrier))
		},
	)
})
