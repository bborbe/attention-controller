// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// The session-ended wait reconciler used to open a bbolt write transaction for
// every held card in the wait on every 15 s pass, even when the pass had
// nothing to write: measured on the v0.180.16 profile (2026-12-25), 53 held
// cards each paid an empty commit (meta page + fdatasync) per tick — 12.35 s of
// 13.37 % of one core. These specs pin that an idle wait opens no write
// transaction, and that every state which writes still opens it.

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// sessionEndedIdleLiveness reports the asking session as gone.
type sessionEndedIdleLiveness struct{}

func (sessionEndedIdleLiveness) IsLive(context.Context, string) bool { return false }

func (sessionEndedIdleLiveness) Liveness(_ context.Context, _ string) SessionLiveness {
	return ExitedSessionLiveness
}

var _ = Describe("session-ended wait idle pass", func() {
	const (
		idleSessionID = "11111111-2222-4333-8444-555555555555"
		idleQ         = "pick — 1. Option A · 2. Option B"
	)

	var (
		ctx    context.Context
		clock  libtime.CurrentDateTime
		baseAt time.Time
		store  AttentionStore
		db     *countingUpdateDB
		reader *fakeTranscriptReader
	)

	BeforeEach(func() {
		ctx = context.Background()
		baseAt = time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(libtime.DateTime(baseAt))
		boltdb, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(boltdb.Close()).To(BeNil()) })
		db = &countingUpdateDB{DB: boltdb}
		reader = &fakeTranscriptReader{}
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			sessionEndedIdleLiveness{},
			clock,
			libtime.Duration(15*60*1e9),
			WithTranscriptLineReader(reader),
		)
	})

	pushHeldCard := func(mechanism AnswerMechanism, askTool string, dedup string) Item {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(idleSessionID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + idleSessionID),
			DedupKey:        DedupKey(dedup),
			InterruptClass:  "pick",
			Payload:         idleQ,
			AnswerMechanism: mechanism,
			AskTool:         askTool,
			Options: AnswerOptions{
				{Label: "Option A", Recommended: true},
				{Label: "Option B"},
			},
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "", &Answer{
				Kind:  OptionAnswerKind,
				Value: "Option B",
			}, nil, nil,
		)
		Expect(err).To(BeNil())
		return *answered
	}

	// waitStarted pushes a held card and starts its session-ended wait at baseAt.
	waitStarted := func(dedup string) Item {
		item := pushHeldCard(MessageAnswerMechanism, AskUserQuestionTool, dedup)
		ended := libtime.DateTime(baseAt)
		marked, err := store.MarkSessionEnded(ctx, item.ItemID, &ended)
		Expect(err).To(BeNil())
		Expect(marked.SessionEndedAt).ToNot(BeNil())
		return *marked
	}

	reconcile := func(item Item) {
		_, err := store.ReconcileSessionEndedHeld(
			ctx, item.ItemID, QuestionSessionEndedCloseReason, item.AnsweredAt,
		)
		Expect(err).To(BeNil())
	}

	// historyGen reads the cached history page's generation, which every
	// invalidate advances.
	historyGen := func() uint64 {
		concrete, ok := store.(*attentionStore)
		Expect(ok).To(BeTrue())
		concrete.historyPage.mu.Lock()
		defer concrete.historyPage.mu.Unlock()
		return concrete.historyPage.gen
	}

	It("drops no cached history page while the wait is idle", func() {
		item := waitStarted("idle-history-cache")
		clock.SetNow(libtime.DateTime(baseAt.Add(5 * time.Minute)))
		before := historyGen()
		reconcile(item)
		Expect(historyGen()).To(Equal(before),
			"an idle wait pass invalidated the cached history page")
	})

	It("drops the cached history page when the pass writes", func() {
		item := pushHeldCard(MessageAnswerMechanism, AskUserQuestionTool, "write-history-cache")
		before := historyGen()
		reconcile(item)
		Expect(historyGen()).To(BeNumerically(">", before),
			"a pass that opened the write transaction must drop the cached history page")
	})

	It("opens no write transaction while the wait is idle before the notice delay", func() {
		item := waitStarted("idle-before-notice")
		clock.SetNow(libtime.DateTime(baseAt.Add(5 * time.Minute)))
		before := db.updates
		reconcile(item)
		Expect(db.updates).To(Equal(before),
			"an idle wait opened a write transaction")
	})

	It("opens no write transaction once the kept notice is already raised", func() {
		item := waitStarted("idle-notice-raised")
		// Past the notice delay the first pass raises the notice: a write.
		clock.SetNow(libtime.DateTime(baseAt.Add(HeldAnswerNoticeDelay + time.Minute)))
		before := db.updates
		reconcile(item)
		Expect(db.updates).To(Equal(before+1),
			"raising the kept notice must open the write transaction")
		// The next pass has nothing left to write: no transaction.
		before = db.updates
		reconcile(item)
		Expect(db.updates).To(Equal(before),
			"an idle wait with the notice already raised opened a write transaction")
	})

	It("opens the write transaction when the final bound is reached", func() {
		item := waitStarted("idle-bound")
		clock.SetNow(sessionEndedFinalBound(item))
		before := db.updates
		reconcile(item)
		Expect(db.updates).To(Equal(before+1),
			"the bound close must open the write transaction")
	})

	It("opens the write transaction on the first sighting to start the wait", func() {
		item := pushHeldCard(MessageAnswerMechanism, AskUserQuestionTool, "idle-first-sighting")
		before := db.updates
		reconcile(item)
		Expect(db.updates).To(Equal(before+1),
			"starting the wait must open the write transaction")
	})

	It("opens the write transaction when the answer already reached the transcript", func() {
		item := waitStarted("idle-reached")
		reader.holdsAny = map[string]bool{idleSessionID: true}
		clock.SetNow(libtime.DateTime(baseAt.Add(5 * time.Minute)))
		before := db.updates
		reconcile(item)
		Expect(db.updates).To(Equal(before+1),
			"settling a reached answer must open the write transaction")
	})

	It("never skips a permission-prompt card", func() {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(idleSessionID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + idleSessionID),
			DedupKey:        "idle-permission-prompt",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		ended := libtime.DateTime(baseAt)
		marked, err := store.MarkSessionEnded(ctx, answered.ItemID, &ended)
		Expect(err).To(BeNil())
		Expect(marked.SessionEndedAt).ToNot(BeNil())
		clock.SetNow(libtime.DateTime(baseAt.Add(5 * time.Minute)))
		before := db.updates
		reconcile(*marked)
		Expect(db.updates).To(Equal(before+1),
			"a permission prompt has no wait to skip")
	})
})
