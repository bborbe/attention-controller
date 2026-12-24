// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// The 2026-12-23 defect, measured on a real card: a session restart stopped a
// headless worker while its board card held an operator's answer. The
// SessionEnd close record closed the card failed_closed, the resumed session
// started again and its SessionStart drain found no open card — the answer the
// operator had already given never arrived.
//
// These specs pin the contract: a SessionEnd close keeps the held card open and
// deliverable, the resumed session drains it exactly once, every other close
// source still closes it, an unanswered card is unchanged, and the card is
// closed failed_closed at the final bound with exactly one notice — first a
// kept-answer notice at 30 minutes, then the same notice updated at the bound.

import (
	"context"
	"fmt"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// sessionEndedLiveness is a scripted liveness checker.
type sessionEndedLiveness struct {
	live bool
}

func (l *sessionEndedLiveness) IsLive(_ context.Context, _ string) bool { return l.live }

var _ = Describe("a held answer when its session ends", func() {
	const (
		sessionEndedID = "11111111-2222-4333-8444-555555555555"
		sessionEndedQ  = "pick — 1. Option A · 2. Option B"
	)

	var (
		ctx    context.Context
		now    libtime.DateTime
		clock  libtime.CurrentDateTime
		store  AttentionStore
		live   *sessionEndedLiveness
		baseAt time.Time
	)

	BeforeEach(func() {
		ctx = context.Background()
		baseAt = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		now = libtime.DateTime(baseAt)
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(now)
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		live = &sessionEndedLiveness{}
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			live,
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	at := func(offset time.Duration) libtime.DateTime {
		return libtime.DateTime(baseAt.Add(offset))
	}

	pushCard := func(dedup string) Item {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionEndedID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + sessionEndedID),
			DedupKey:        DedupKey(dedup),
			InterruptClass:  "pick",
			Payload:         sessionEndedQ,
			AnswerMechanism: MessageAnswerMechanism,
			AskTool:         AskUserQuestionTool,
			Options: AnswerOptions{
				{Label: "Option A", Recommended: true},
				{Label: "Option B"},
			},
		})
		Expect(err).To(BeNil())
		return *pushed
	}

	answerCard := func(item Item) Item {
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "Option B"}, nil, nil,
		)
		Expect(err).To(BeNil())
		return *answered
	}

	// closeRecord builds the close line attnlog writes and decodes it the way
	// the ingest job does, so the `closed_by` decode path is exercised for real.
	closeRecord := func(item Item, closedBy string, ts float64) EventIngestRecord {
		line := fmt.Sprintf(
			`{"item_id":%q,"session_id":%q,"ts":%v,"closed_by":%q,"tool_name":""}`,
			item.DedupKey.String(), sessionEndedID, ts, closedBy,
		)
		rec, ok := decodeEventRecord([]byte(line))
		Expect(ok).To(BeTrue(), "the close line decodes")
		return rec
	}

	sessionEndedRecord := func(item Item, ts float64) EventIngestRecord {
		return closeRecord(item, "SessionEnd", ts)
	}

	notices := func() Items {
		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		var out Items
		for _, item := range board {
			if strings.HasPrefix(string(item.DedupKey), UndeliveredNoticeDedupPrefix) {
				out = append(out, item)
			}
		}
		return out
	}

	job := func() *questionReconcileJob {
		return &questionReconcileJob{
			store:         store,
			questionEnded: NewQuestionTranscriptChecker(nil, live),
			clock:         clock,
			interval:      QuestionReconcileDefaultInterval,
			liveness:      live,
		}
	}

	It("keeps a held card open when the SessionEnd close record arrives", func() {
		item := answerCard(pushCard("session-ended-1"))
		sink := NewStoreEventSink(store, nil)
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState), "the session ending is not the question ending")
		Expect(got.AnsweredAt).NotTo(BeNil(), "the answer is still present")
		Expect(got.AnswerDelivery).NotTo(Equal(FailedClosedAnswerDelivery))
		Expect(got.SessionEndedAt).NotTo(BeNil(), "the wait for the session's return starts here")
		Expect(got.SessionEndedAt.Time().Unix()).To(Equal(int64(ts)),
			"the wait starts at the close record's own time")
		Expect(notices()).To(BeEmpty(), "nothing is lost yet, so no notice")
	})

	DescribeTable("still closes a held card on a close event from the question itself",
		func(closedBy string) {
			item := answerCard(pushCard("question-closed-" + closedBy))
			rec := closeRecord(item, closedBy, float64(baseAt.Add(2*time.Minute).Unix()))
			sink := NewStoreEventSink(store, nil)
			Expect(sink.Close(ctx, rec)).To(Succeed())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(ClosedState))
			Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
			Expect(got.CloseReason).To(Equal(QuestionClosedCloseReason))
			Expect(notices()).To(HaveLen(1))
		},
		Entry("menu gone (PostToolUse)", "PostToolUse"),
		Entry("answered in the session (PostToolUseFailure)", "PostToolUseFailure"),
		Entry("turn moved on (UserPromptSubmit)", "UserPromptSubmit"),
		Entry("closer turn (Stop)", "Stop"),
	)

	It("closes an unanswered card of an ended session as today", func() {
		item := pushCard("unanswered-ended-1")
		sink := NewStoreEventSink(store, nil)
		ts := float64(baseAt.Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(ClosedState))
		Expect(
			got.CloseReason,
		).To(BeEmpty(), "unchanged: no question-ended reason on a plain close")
		Expect(got.SessionEndedAt).To(BeNil())
	})

	It("lets the resumed session drain the kept answer exactly once", func() {
		item := answerCard(pushCard("resume-drain-1"))
		sink := NewStoreEventSink(store, nil)
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		// The session starts again: its SessionStart drain lists the open
		// answers by session id, claims and consumes the one answer.
		pending, err := store.ListPendingBySession(ctx, sessionEndedID)
		Expect(err).To(BeNil())
		Expect(pending).To(HaveLen(1))

		grant, err := store.ClaimAnswer(ctx, item.ItemID, item.AnswerID, sessionEndedID)
		Expect(err).To(BeNil())
		_, err = store.ConsumeAnswer(ctx, item.ItemID, item.AnswerID, grant.Claim.ClaimToken)
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AnsweredState))
		Expect(got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))

		// A second drain pass finds nothing: the card is no longer open.
		pending, err = store.ListPendingBySession(ctx, sessionEndedID)
		Expect(err).To(BeNil())
		Expect(pending).To(BeEmpty(), "the answer is delivered exactly once")
	})

	It("raises one kept-answer notice at 30 minutes and keeps the card open", func() {
		item := answerCard(pushCard("notice-30m-1"))
		sink := NewStoreEventSink(store, nil)
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		// The first reconciler pass after the session is seen gone keeps the wait
		// start the record already wrote.
		clock.SetNow(at(3 * time.Minute))
		job().cycle(ctx)
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt.Time().Unix()).To(Equal(int64(ts)))
		Expect(notices()).To(BeEmpty())

		// 29 minutes after the end: still nothing raised.
		clock.SetNow(at(2*time.Minute + 29*time.Minute))
		job().cycle(ctx)
		Expect(notices()).To(BeEmpty())

		// 30 minutes after the end: the ONE kept-answer notice, card still open.
		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		got, err = store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState), "the answer is still deliverable")
		Expect(got.AnsweredAt).NotTo(BeNil())
		found := notices()
		Expect(found).To(HaveLen(1))
		Expect(string(found[0].Payload)).To(ContainSubstring("Answer kept"))
		Expect(
			string(found[0].Payload),
		).To(ContainSubstring("delivered when the session starts again"))
		Expect(found[0].State).To(Equal(OpenState))

		// A further pass raises no second notice.
		clock.SetNow(at(2*time.Minute + 31*time.Minute))
		job().cycle(ctx)
		Expect(notices()).To(HaveLen(1))
	})

	It("closes failed_closed at the final bound and updates the one notice", func() {
		item := answerCard(pushCard("final-bound-1"))
		sink := NewStoreEventSink(store, nil)
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		Expect(notices()).To(HaveLen(1))

		// 24 hours after the session ended: the card closes failed_closed.
		clock.SetNow(at(2*time.Minute + 24*time.Hour))
		job().cycle(ctx)
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(ClosedState))
		Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
		Expect(got.CloseReason).To(Equal(QuestionSessionEndedCloseReason))

		found := notices()
		Expect(found).To(HaveLen(1), "one notice in total, never a second")
		Expect(string(found[0].Payload)).To(ContainSubstring("Answer not delivered"))
		Expect(
			string(found[0].Payload),
		).To(ContainSubstring("give the answer again if the session still needs it"))
		Expect(
			found[0].State,
		).To(Equal(OpenState), "the notice stays for the operator to acknowledge")
	})

	It(
		"gives an old card the full 24 hours after the session ended, not the 10 minutes left on its expiry",
		func() {
			// The card was created 23 h 50 min before the session ended, so its own
			// 24 h expiry falls 10 min after the end.
			created := baseAt.Add(-23*time.Hour - 50*time.Minute)
			clock.SetNow(libtime.DateTime(created))
			item := answerCard(pushCard("old-card-1"))
			sink := NewStoreEventSink(store, nil)
			endedAt := baseAt
			ts := float64(endedAt.Unix())
			Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

			// 10 minutes after the end: the card's own expiry has passed, but the
			// wait for the session to come back has not — the card stays open.
			clock.SetNow(at(10 * time.Minute))
			job().cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(
				got.State,
			).To(Equal(OpenState), "the final bound is the later of expiry and end + 24 h")

			// The kept notice comes at 30 minutes after the end, as usual.
			clock.SetNow(at(30 * time.Minute))
			job().cycle(ctx)
			Expect(notices()).To(HaveLen(1))
			Expect(string(notices()[0].Payload)).To(ContainSubstring("Answer kept"))

			// One hour before end + 24 h: still open.
			clock.SetNow(at(23 * time.Hour))
			job().cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(OpenState))

			// At end + 24 h: closed failed_closed, the one notice updated.
			clock.SetNow(at(24 * time.Hour))
			job().cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(ClosedState))
			Expect(notices()).To(HaveLen(1))
			Expect(string(notices()[0].Payload)).To(ContainSubstring("Answer not delivered"))
		},
	)

	It("keeps the wait start across a controller restart", func() {
		item := answerCard(pushCard("restart-1"))
		sink := NewStoreEventSink(store, nil)
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		// The first pass runs in one controller process; the 30-minute notice
		// fires from the time stored on the item in a fresh process.
		clock.SetNow(at(3 * time.Minute))
		job().cycle(ctx)

		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		restarted := job()
		restarted.cycle(ctx)
		found := notices()
		Expect(found).To(HaveLen(1))
		Expect(string(found[0].Payload)).To(ContainSubstring("Answer kept"),
			"the wait start is on the item, not in process memory")
	})

	It(
		"clears the wait when the session is seen alive again and starts a new one on the next end",
		func() {
			item := answerCard(pushCard("return-then-end-1"))
			sink := NewStoreEventSink(store, nil)
			ts := float64(baseAt.Add(2 * time.Minute).Unix())
			Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

			// The session comes back alive: the wait start is cleared.
			clock.SetNow(at(5 * time.Minute))
			live.live = true
			job().cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.SessionEndedAt).To(BeNil())
			Expect(got.State).To(Equal(OpenState))

			// It ends again before taking the answer: a new wait starts from now.
			clock.SetNow(at(10 * time.Minute))
			live.live = false
			job().cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.SessionEndedAt).NotTo(BeNil())
			Expect(got.SessionEndedAt.Time().Unix()).To(Equal(at(10 * time.Minute).Time().Unix()))

			// 30 minutes after the FIRST end (but only 22 after the second): no notice.
			clock.SetNow(at(32 * time.Minute))
			job().cycle(ctx)
			Expect(notices()).To(BeEmpty(), "the new wait starts from the last end")
		},
	)

	It("closes the kept notice when the session comes back and takes the answer", func() {
		item := answerCard(pushCard("return-drain-1"))
		sink := NewStoreEventSink(store, nil)
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		found := notices()
		Expect(found).To(HaveLen(1))
		noticeID := found[0].ItemID

		// The session returns and the drain claims and consumes the answer.
		live.live = true
		grant, err := store.ClaimAnswer(ctx, item.ItemID, item.AnswerID, sessionEndedID)
		Expect(err).To(BeNil())
		_, err = store.ConsumeAnswer(ctx, item.ItemID, item.AnswerID, grant.Claim.ClaimToken)
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AnsweredState))
		Expect(got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
		Expect(notices()).To(BeEmpty(), "the notice closed when the answer arrived")
		notice, err := store.Get(ctx, noticeID)
		Expect(err).To(BeNil())
		Expect(notice.State).To(Equal(ClosedState))
		Expect(notice.CloseReason).To(Equal(AnswerDeliveredCloseReason))
	})
})
