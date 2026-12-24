// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the parts of the held-answer notice that need the
// unexported pieces: the transcript-line check (a fake TranscriptReader) and
// the open-card census attribution.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("undelivered notice transcript and census", func() {
	const (
		sessionID = "11111111-2222-4333-8444-555555555555"
		refusal   = "dtach session 11111111 composer holds text this delivery did not type — no socket write sent"
	)

	var (
		ctx   context.Context
		clock libtime.CurrentDateTime
	)

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
	})

	newStoreWithDB := func(reader TranscriptReader) (AttentionStore, *countingUpdateDB) {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		counting := &countingUpdateDB{DB: db}
		return NewAttentionStore(
			counting,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
			WithTranscriptLineReader(reader),
		), counting
	}

	newStore := func(reader TranscriptReader) AttentionStore {
		store, _ := newStoreWithDB(reader)
		return store
	}

	pushHeld := func(store AttentionStore) Item {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        "held-internal-1",
			InterruptClass:  "pick",
			Payload:         "pick — 1. Option A · 2. Option B",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "Option B"}, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptWithReason(
			ctx, pushed.ItemID, AttentionWatcherCarrier, RetriedOutcome, refusal, sessionID,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptCount(ctx, pushed.ItemID, DeliveryRetry, refusal)
		Expect(err).To(BeNil())
		return *answered
	}

	It("raises no notice when the transcript already holds the rendered answer line", func() {
		reader := &fakeTranscriptReader{holdsAny: map[string]bool{sessionID: true}}
		store := newStore(reader)
		held := pushHeld(store)

		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(ClosedState))
		Expect(reader.holdCalls).To(HaveLen(1),
			"the close checked the transcript for the rendered answer line")

		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		for _, item := range board {
			Expect(string(item.DedupKey)).NotTo(HavePrefix(UndeliveredNoticeDedupPrefix),
				"an answer already in the transcript raises no notice")
		}
	})

	It("raises the notice when the transcript does not hold the line", func() {
		reader := &fakeTranscriptReader{}
		store := newStore(reader)
		held := pushHeld(store)

		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(ClosedState))
		Expect(reader.holdCalls).To(HaveLen(1))

		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		notices := 0
		for _, item := range board {
			if string(item.DedupKey) == string(UndeliveredNoticeDedupPrefix)+held.ItemID.String() {
				notices++
			}
		}
		Expect(notices).To(Equal(1))
	})

	It("does not count the notice as an open question of the asking session", func() {
		store := newStore(nil)
		held := pushHeld(store)
		_, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		counts := openQuestionCountBySessionID(ctx, board)
		Expect(counts[sessionID]).To(Equal(0),
			"the notice is not attributed to the asking session")
		Expect(counts[string(UndeliveredNoticeProducerID)]).To(Equal(1),
			"the notice is attributed to the controller's non-session producer")
	})

	It("does not read the transcript or open a write for a card that is not closeable", func() {
		reader := &fakeTranscriptReader{holdsAny: map[string]bool{sessionID: true}}
		store, counting := newStoreWithDB(reader)
		held := pushHeld(store)
		// A delivered attempt makes the card non-closeable: the answer already
		// reached the session, so the question-ended close returns it unchanged.
		_, err := store.RecordAttemptWithReason(
			ctx, held.ItemID, AttentionWatcherCarrier, DeliveredOutcome, "delivered", sessionID,
		)
		Expect(err).To(BeNil())
		reader.holdCalls = nil
		before := counting.updates

		got, err := store.CloseUndeliveredQuestionEnded(
			ctx, held.ItemID, NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState),
			"a card whose answer was delivered is returned unchanged")
		Expect(reader.holdCalls).To(BeEmpty(),
			"a non-closeable card must not pay the transcript scan")
		Expect(counting.updates).To(Equal(before),
			"a non-closeable card must not open a write transaction (fdatasync)")
	})

	It("renders the same line the carrier types", func() {
		answeredAt := clock.Now()
		item := Item{
			ItemID:     ItemID("abcdef0123456789"),
			AnsweredAt: &answeredAt,
			Answer:     &Answer{Kind: OptionAnswerKind, Value: "Option B"},
		}
		line, ok := renderedBoardAnswerLine(item)
		Expect(ok).To(BeTrue())
		delivery := &PaneDelivery{
			StoreItemID: string(item.ItemID),
			AnswerStamp: answeredAt.Time().UTC().Format("2006-01-02T15:04:05Z07:00"),
		}
		Expect(line).To(Equal((&paneCarrier{}).renderLine(delivery, "Option B", false)))
	})
})
