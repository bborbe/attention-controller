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
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func (l *sessionEndedLiveness) Liveness(ctx context.Context, sessionID string) SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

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

	pushCardOn := func(st AttentionStore, dedup string, expiresAt *libtime.DateTime) Item {
		pushed, err := st.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionEndedID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + sessionEndedID),
			DedupKey:        DedupKey(dedup),
			InterruptClass:  "pick",
			Payload:         sessionEndedQ,
			AnswerMechanism: MessageAnswerMechanism,
			AskTool:         AskUserQuestionTool,
			QuestionID:      "tu-" + dedup,
			ExpiresAt:       expiresAt,
			Options: AnswerOptions{
				{Label: "Option A", Recommended: true},
				{Label: "Option B"},
			},
		})
		Expect(err).To(BeNil())
		return *pushed
	}

	pushCard := func(dedup string) Item {
		return pushCardOn(store, dedup, nil)
	}

	answerCardOn := func(st AttentionStore, item Item) Item {
		answered, err := st.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "Option B"}, nil, nil,
		)
		Expect(err).To(BeNil())
		return *answered
	}

	answerCard := func(item Item) Item {
		return answerCardOn(store, item)
	}

	// pushCloserCard pushes a closer card: a `👤 You: pick — …` message card with
	// NO ask tool, the shape that never reaches the transcript checker.
	pushCloserCard := func(dedup string) Item {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionEndedID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + sessionEndedID),
			DedupKey:        DedupKey(dedup),
			InterruptClass:  "pick",
			Payload:         sessionEndedQ,
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "Option A", Recommended: true},
				{Label: "Option B"},
			},
		})
		Expect(err).To(BeNil())
		return *pushed
	}

	// pushApprovalCard pushes a command-approval card: the class whose settle
	// never records a delivered fate.
	pushApprovalCard := func(dedup string) Item {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionEndedID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + sessionEndedID),
			DedupKey:        DedupKey(CommandApprovalDedupPrefix + dedup),
			InterruptClass:  ApproveInterruptClass,
			Payload:         "command: echo hi",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "run it", Recommended: true},
				{Label: "no"},
			},
		})
		Expect(err).To(BeNil())
		return *pushed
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

	jobOn := func(st QuestionReconcileStore) *questionReconcileJob {
		return &questionReconcileJob{
			store: st,
			records: NewSessionRecordStore(
				tempRecordDir(),
				clock,
				libtime.Duration(time.Hour),
				NewAttentionChangeNotifier(),
			),
			projector:     NewSessionRecordProjector(clock, libtime.Duration(60*time.Second)),
			questionEnded: NewQuestionTranscriptChecker(nil, live),
			clock:         clock,
			interval:      QuestionReconcileDefaultInterval,
			grace:         libtime.Duration(60 * time.Second),
			liveness:      live,
		}
	}

	job := func() *questionReconcileJob {
		return jobOn(store)
	}

	storeWithReader := func(reader TranscriptReader) AttentionStore {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		return NewAttentionStore(
			db,
			NewItemIDGenerator(),
			live,
			clock,
			libtime.Duration(15*60*1e9),
			WithTranscriptLineReader(reader),
		)
	}

	It("keeps a held card open when the SessionEnd close record arrives", func() {
		item := answerCard(pushCard("session-ended-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
			// The session ends at baseAt: the sink's clock is at the end time so
			// the close record's ts is in range.
			clock.SetNow(libtime.DateTime(baseAt))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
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

	It("raises the kept notice once per wait, even after the operator acknowledges it", func() {
		item := answerCard(pushCard("ack-kept-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		found := notices()
		Expect(found).To(HaveLen(1))
		keptID := found[0].ItemID

		// The operator acknowledges the kept-answer notice (it is an ack card).
		_, err := store.Close(ctx, keptID, "attention-board", nil)
		Expect(err).To(BeNil())

		// Several further passes inside the wait raise nothing new.
		for _, offset := range []time.Duration{31 * time.Minute, 45 * time.Minute, 2 * time.Hour, 12 * time.Hour} {
			clock.SetNow(at(2*time.Minute + offset))
			job().cycle(ctx)
			Expect(notices()).To(BeEmpty(),
				"an acknowledged kept notice is not raised again for the same wait")
		}
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState), "the card is still open and deliverable")
		Expect(got.KeptAnswerNoticeAt).NotTo(BeNil())

		// The final bound still announces the loss — new information — with
		// exactly ONE new notice.
		clock.SetNow(at(2*time.Minute + 24*time.Hour))
		job().cycle(ctx)
		got, err = store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(ClosedState))
		Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
		final := notices()
		Expect(final).To(HaveLen(1), "exactly one final notice after the acknowledged kept one")
		Expect(final[0].ItemID).NotTo(Equal(keptID))
		Expect(string(final[0].Payload)).To(ContainSubstring("Answer not delivered"))
		Expect(string(final[0].Payload)).To(ContainSubstring("give the answer again"))
	})

	It("raises a new kept notice for a second end after a return", func() {
		item := answerCard(pushCard("second-end-notice-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		first := notices()
		Expect(first).To(HaveLen(1))
		_, err := store.Close(ctx, first[0].ItemID, "attention-board", nil)
		Expect(err).To(BeNil())

		// The session comes back alive: the wait start and the kept-notice time clear.
		clock.SetNow(at(40 * time.Minute))
		live.live = true
		job().cycle(ctx)
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).To(BeNil())
		Expect(got.KeptAnswerNoticeAt).To(BeNil())

		// It ends again before taking the answer: a new wait, and a new kept notice
		// at 30 minutes after the second end.
		clock.SetNow(at(45 * time.Minute))
		live.live = false
		job().cycle(ctx)
		clock.SetNow(at(45*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		second := notices()
		Expect(second).To(HaveLen(1), "a new kept notice for the new wait")
		Expect(second[0].ItemID).NotTo(Equal(first[0].ItemID))
	})

	It(
		"leaves a held answer to the drain when the resumed session carries a synthetic interrupted tool_result",
		func() {
			item := answerCard(pushCard("live-transcript-1"))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			ts := float64(baseAt.Add(2 * time.Minute).Unix())
			Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

			// The session is resumed and its transcript now carries the synthetic
			// interrupted tool_result for the menu that was open when it was killed.
			live.live = true
			cancelled := &questionReconcileJob{
				store: store,
				questionEnded: scriptedQuestionEnded{
					reason: QuestionCancelledCloseReason,
					ended:  true,
				},
				clock:    clock,
				interval: QuestionReconcileDefaultInterval,
				liveness: live,
			}
			clock.SetNow(at(3 * time.Minute))
			cancelled.cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(OpenState),
				"a live session's held answer is left to the drain, not closed on a synthetic tool_result")
			Expect(
				got.SessionReturnedAt,
			).NotTo(BeNil(), "the session came back, which is what protects the answer")

			// The SessionStart drain takes the answer once.
			grant, err := store.ClaimAnswer(ctx, item.ItemID, item.AnswerID, sessionEndedID)
			Expect(err).To(BeNil())
			_, err = store.ConsumeAnswer(ctx, item.ItemID, item.AnswerID, grant.Claim.ClaimToken)
			Expect(err).To(BeNil())
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(AnsweredState))
			Expect(got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
			Expect(notices()).To(BeEmpty(), "the answer arrived once, so no notice")

			// A later pass sees the same transcript evidence and leaves the settled card alone.
			clock.SetNow(at(4 * time.Minute))
			cancelled.cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(AnsweredState))
			Expect(got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
		},
	)

	It(
		"leaves a held answer to the drain when the session record reads its question closed after the restart",
		func() {
			item := answerCard(pushCard("live-record-1"))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			ts := float64(baseAt.Add(2 * time.Minute).Unix())
			Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

			window := libtime.Duration(60 * time.Second)
			records := NewSessionRecordStore(
				tempRecordDir(),
				clock,
				libtime.Duration(time.Hour),
				NewAttentionChangeNotifier(),
			)
			// Write the record just before the cycle so it is fresh at minute 5.
			clock.SetNow(at(5*time.Minute - 3*time.Second))
			_, err := records.WriteObserved(ctx, SessionRecord{
				SessionID: sessionEndedID,
				Activity:  IdleSessionRecordActivity,
				Closed:    &SessionRecordClosed{QuestionID: item.QuestionID, By: "answer"},
			})
			Expect(err).To(BeNil())

			live.live = true
			recJob := &questionReconcileJob{
				store:         store,
				records:       records,
				projector:     NewSessionRecordProjector(clock, window),
				questionEnded: NewQuestionTranscriptChecker(nil, live),
				clock:         clock,
				interval:      QuestionReconcileDefaultInterval,
				grace:         window,
				liveness:      live,
			}
			clock.SetNow(at(5 * time.Minute))
			recJob.cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(OpenState),
				"a live session's held answer is not closed on a record that reads closed after the restart")
			Expect(got.SessionReturnedAt).NotTo(BeNil())

			grant, err := store.ClaimAnswer(ctx, item.ItemID, item.AnswerID, sessionEndedID)
			Expect(err).To(BeNil())
			_, err = store.ConsumeAnswer(ctx, item.ItemID, item.AnswerID, grant.Claim.ClaimToken)
			Expect(err).To(BeNil())
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(AnsweredState))
			Expect(got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
			Expect(notices()).To(BeEmpty(), "the answer arrived once, so no notice")

			clock.SetNow(at(6 * time.Minute))
			recJob.cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(AnsweredState))
		},
	)

	It(
		"keeps a held card of a live session that never ended open for the Stop-hook pointer and closes it at the 2 h fallback",
		func() {
			// The session stayed alive, its question ended in the session, the
			// operator's board answer is still held. The Stop-hook pointer delivers it
			// at the turn boundary, so the card stays open; with no hook ever claiming
			// it, the 2 h pointer fallback closes it failed_closed with one notice.
			item := answerCard(pushCard("never-ended-1"))
			live.live = true
			clock.SetNow(at(3 * time.Minute))
			neverEndedJob := &questionReconcileJob{
				store: store,
				questionEnded: scriptedQuestionEnded{
					reason: QuestionCancelledCloseReason,
					ended:  true,
				},
				clock:    clock,
				interval: QuestionReconcileDefaultInterval,
				liveness: live,
			}
			neverEndedJob.cycle(ctx)

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(OpenState),
				"the pointer route delivers the held answer at the turn boundary")
			Expect(notices()).To(BeEmpty())

			clock.SetNow(at(2*time.Hour + 6*time.Minute))
			neverEndedJob.cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(ClosedState))
			Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
			Expect(notices()).To(HaveLen(1))
		},
	)

	It(
		"keeps a held card of a live session that never ended open for the Stop-hook pointer and closes it at the 2 h fallback",
		func() {
			item := answerCard(pushCard("never-ended-record-1"))
			live.live = true
			window := libtime.Duration(60 * time.Second)
			records := NewSessionRecordStore(
				tempRecordDir(),
				clock,
				libtime.Duration(time.Hour),
				NewAttentionChangeNotifier(),
			)
			// Write the record just before the cycle so it is fresh at minute 5.
			clock.SetNow(at(5*time.Minute - 3*time.Second))
			_, err := records.WriteObserved(ctx, SessionRecord{
				SessionID: sessionEndedID,
				Activity:  IdleSessionRecordActivity,
				Closed:    &SessionRecordClosed{QuestionID: item.QuestionID, By: "answer"},
			})
			Expect(err).To(BeNil())
			recJob := &questionReconcileJob{
				store:         store,
				records:       records,
				projector:     NewSessionRecordProjector(clock, window),
				questionEnded: NewQuestionTranscriptChecker(nil, live),
				clock:         clock,
				interval:      QuestionReconcileDefaultInterval,
				grace:         window,
				liveness:      live,
			}
			clock.SetNow(at(5 * time.Minute))
			recJob.cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(OpenState),
				"the turn that ended the question is exactly when the Stop-hook pointer runs")
			Expect(
				notices(),
			).To(BeEmpty(), "nothing is lost while the pointer route can deliver it")

			// Past the 2 h pointer fallback no hook claimed it: close failed_closed.
			// The record is refreshed so it is fresh at the second cycle.
			clock.SetNow(at(2*time.Hour + 6*time.Minute - 3*time.Second))
			_, err = records.WriteObserved(ctx, SessionRecord{
				SessionID: sessionEndedID,
				Activity:  IdleSessionRecordActivity,
				Closed:    &SessionRecordClosed{QuestionID: item.QuestionID, By: "answer"},
			})
			Expect(err).To(BeNil())
			clock.SetNow(at(2*time.Hour + 6*time.Minute))
			recJob.cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(ClosedState))
			Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
			Expect(notices()).To(HaveLen(1))
		},
	)

	It(
		"closes failed_closed with one notice when the returned session does not take the answer within the grace",
		func() {
			item := answerCard(pushCard("return-no-drain-1"))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			ts := float64(baseAt.Add(2 * time.Minute).Unix())
			Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

			// The session comes back alive: the wait clears and the protection starts.
			clock.SetNow(at(3 * time.Minute))
			live.live = true
			job().cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.SessionEndedAt).To(BeNil())
			Expect(got.SessionReturnedAt).NotTo(BeNil())

			// Nothing takes the answer inside the grace window: the card is protected.
			cancelled := &questionReconcileJob{
				store: store,
				questionEnded: scriptedQuestionEnded{
					reason: QuestionCancelledCloseReason,
					ended:  true,
				},
				clock:    clock,
				interval: QuestionReconcileDefaultInterval,
				liveness: live,
			}
			clock.SetNow(at(3*time.Minute + HeldAnswerReturnGrace - time.Second))
			cancelled.cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(
				got.State,
			).To(Equal(OpenState), "inside the grace the drain still has its chance")

			// Past the grace: the pointer-ready held card stays open for the
			// Stop-hook pointer until the 2 h pointer fallback closes it.
			clock.SetNow(at(3*time.Minute + HeldAnswerReturnGrace))
			cancelled.cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(OpenState),
				"the Stop-hook pointer route delivers the held answer at the turn boundary")

			clock.SetNow(at(2*time.Hour + 6*time.Minute))
			cancelled.cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(ClosedState))
			Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
			Expect(notices()).To(HaveLen(1))
		},
	)

	It(
		"reads a resumed headless worker under the same session id as live and clears the wait",
		func() {
			item := answerCard(pushCard("resumed-live-1"))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			ts := float64(baseAt.Add(2 * time.Minute).Unix())
			Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

			// The resumed worker registers its new pid under the SAME session id —
			// the shape the host session registry carries for a resumed session.
			dir := GinkgoT().TempDir()
			Expect(os.WriteFile(
				filepath.Join(dir, "4242.json"),
				[]byte(`{"sessionId":"`+sessionEndedID+`"}`),
				0o600,
			)).To(Succeed())
			checker := NewSessionLivenessCheckerWithClock(dir, clock)
			Expect(checker.IsLive(ctx, sessionEndedID)).To(BeTrue(),
				"a resumed headless worker under the same session id reads live")

			resumed := &questionReconcileJob{
				store:         store,
				questionEnded: NewQuestionTranscriptChecker(nil, checker),
				clock:         clock,
				interval:      QuestionReconcileDefaultInterval,
				liveness:      checker,
			}
			clock.SetNow(at(5 * time.Minute))
			resumed.cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.SessionEndedAt).To(BeNil(), "the wait clears on the real registry")
			Expect(got.State).To(Equal(OpenState))
		},
	)

	It(
		"runs the session-ended wait for a closer card whose ask tool is not AskUserQuestion",
		func() {
			item := answerCard(pushCloserCard("closer-wait-1"))
			Expect(item.AskTool).To(BeEmpty(), "a closer card carries no ask tool")
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			ts := float64(baseAt.Add(2 * time.Minute).Unix())
			Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

			// 30 minutes after the end: the ONE kept-answer notice, card still open.
			clock.SetNow(at(2*time.Minute + 30*time.Minute))
			job().cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(OpenState), "the closer card is kept deliverable")
			Expect(notices()).To(HaveLen(1))

			// At the final bound: closed failed_closed, the one notice updated.
			clock.SetNow(at(2*time.Minute + 24*time.Hour))
			job().cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(ClosedState))
			Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
			found := notices()
			Expect(found).To(HaveLen(1), "one notice in total for the closer card")
			Expect(string(found[0].Payload)).To(ContainSubstring("Answer not delivered"))
		},
	)

	It("delivers a closer card's kept answer once after the session returns", func() {
		item := answerCard(pushCloserCard("closer-return-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		Expect(notices()).To(HaveLen(1))

		// The session returns and the drain claims and consumes the answer once.
		clock.SetNow(at(40 * time.Minute))
		live.live = true
		grant, err := store.ClaimAnswer(ctx, item.ItemID, item.AnswerID, sessionEndedID)
		Expect(err).To(BeNil())
		_, err = store.ConsumeAnswer(ctx, item.ItemID, item.AnswerID, grant.Claim.ClaimToken)
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AnsweredState))
		Expect(got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
		Expect(notices()).To(BeEmpty(), "the kept notice closed when the answer arrived")
	})

	It("leaves the wait untouched when the liveness registry is unreadable", func() {
		item := answerCard(pushCard("unreadable-registry-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		// A registry directory that does not exist: liveness is fail-open (IsLive
		// true = unknown), so clearing the wait is NOT allowed.
		checker := NewSessionLivenessCheckerWithClock(
			filepath.Join(GinkgoT().TempDir(), "absent"), clock,
		)
		Expect(checker.IsLive(ctx, sessionEndedID)).To(BeTrue(),
			"an unreadable registry reads live (unknown)")
		prover, ok := checker.(sessionLivenessProver)
		Expect(ok).To(BeTrue(), "the real checker proves liveness positively")
		Expect(prover.PositivelyLive(ctx, sessionEndedID)).To(BeFalse(),
			"but it does not PROVE the session live")

		unknown := &questionReconcileJob{
			store: store,
			records: NewSessionRecordStore(
				tempRecordDir(),
				clock,
				libtime.Duration(time.Hour),
				NewAttentionChangeNotifier(),
			),
			projector:     NewSessionRecordProjector(clock, libtime.Duration(60*time.Second)),
			questionEnded: NewQuestionTranscriptChecker(nil, checker),
			clock:         clock,
			interval:      QuestionReconcileDefaultInterval,
			grace:         libtime.Duration(60 * time.Second),
			liveness:      checker,
		}
		clock.SetNow(at(2*time.Minute + 31*time.Minute))
		unknown.cycle(ctx)
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).NotTo(BeNil(),
			"an unknown liveness answer must not clear the wait")
		Expect(got.SessionReturnedAt).To(BeNil())
		Expect(got.State).To(Equal(OpenState))
		Expect(notices()).To(BeEmpty(), "the wait does not advance on an unknown liveness answer")
	})

	It("ignores a zero, negative or far-future close-record ts and uses the clock", func() {
		farFuture := float64(baseAt.Add(72 * time.Hour).Unix())
		for i, badTS := range []float64{0, -100, 0.5, farFuture, 1e19} {
			item := answerCard(pushCard(fmt.Sprintf("bad-ts-%d", i)))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			Expect(sink.Close(ctx, sessionEndedRecord(item, badTS))).To(Succeed())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.SessionEndedAt).NotTo(BeNil())
			Expect(got.SessionEndedAt.Time().Unix()).To(Equal(baseAt.Unix()),
				"a bogus ts falls back to the sink's clock")
			Expect(got.State).To(Equal(OpenState))
		}
	})

	It("ignores a replayed SessionEnd record whose time is not later than the last return", func() {
		item := answerCard(pushCard("replay-old-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		ts := float64(baseAt.Add(2 * time.Minute).Unix())
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())

		// The session comes back alive: the wait clears and the return is stored.
		clock.SetNow(at(5 * time.Minute))
		live.live = true
		job().cycle(ctx)
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).To(BeNil())
		Expect(got.SessionReturnedAt).NotTo(BeNil())
		returnedAt := got.SessionReturnedAt.Time()

		// A replayed or late SessionEnd record with the OLD time arrives.
		Expect(sink.Close(ctx, sessionEndedRecord(item, ts))).To(Succeed())
		got, err = store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).To(BeNil(),
			"an end not later than the last return must not re-arm the wait")
		Expect(got.SessionReturnedAt.Time()).To(Equal(returnedAt))

		// A fresh controller process (new job) sees the same persisted state.
		// The session is gone again, and a pass at the OLD end + 30m starts a new
		// wait from now instead of raising a notice at the old bound — the
		// replayed record did not re-arm the wait.
		restarted := job()
		live.live = false
		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		restarted.cycle(ctx)
		Expect(notices()).To(BeEmpty(),
			"the replay did not re-arm the wait from the old end")
		got, err = store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).NotTo(BeNil(),
			"the reconciler started a NEW wait from the pass's own clock")
		Expect(
			got.SessionEndedAt.Time().Unix(),
		).To(Equal(at(2*time.Minute + 30*time.Minute).Time().Unix()))
	})

	It("starts a new wait on a real second end later than the return", func() {
		item := answerCard(pushCard("second-end-real-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		Expect(
			sink.Close(ctx, sessionEndedRecord(item, float64(baseAt.Add(2*time.Minute).Unix()))),
		).To(Succeed())

		clock.SetNow(at(5 * time.Minute))
		live.live = true
		job().cycle(ctx)
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).To(BeNil())

		// It ends again, later than the return: a new wait starts from that end.
		clock.SetNow(at(10 * time.Minute))
		live.live = false
		secondEnd := at(10 * time.Minute)
		Expect(
			sink.Close(ctx, sessionEndedRecord(item, float64(secondEnd.Time().Unix()))),
		).To(Succeed())
		got, err = store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).NotTo(BeNil())
		Expect(got.SessionEndedAt.Time().Unix()).To(Equal(secondEnd.Time().Unix()))

		clock.SetNow(at(10*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		Expect(notices()).To(HaveLen(1), "the new wait raises its own kept notice")
	})

	It(
		"keeps the first SessionEnd time when the same end is recorded twice before a return",
		func() {
			item := answerCard(pushCard("first-write-wins-1"))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			first := float64(baseAt.Add(2 * time.Minute).Unix())
			second := float64(baseAt.Add(4 * time.Minute).Unix())
			Expect(sink.Close(ctx, sessionEndedRecord(item, first))).To(Succeed())
			Expect(sink.Close(ctx, sessionEndedRecord(item, second))).To(Succeed())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.SessionEndedAt.Time().Unix()).To(Equal(int64(first)),
				"first write wins for one end")
		},
	)

	It(
		"starts the wait from the reconciler when a session is hard-killed without a SessionEnd record",
		func() {
			// A closer card: no ask tool, so no transcript evidence ever speaks for it.
			item := answerCard(pushCloserCard("hardkill-closer-1"))
			live.live = false
			clock.SetNow(at(3 * time.Minute))
			job().cycle(ctx)

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.SessionEndedAt).NotTo(BeNil(),
				"the reconciler starts the wait when the session is positively gone")

			clock.SetNow(at(3*time.Minute + 30*time.Minute))
			job().cycle(ctx)
			Expect(notices()).To(HaveLen(1))

			clock.SetNow(at(3*time.Minute + 24*time.Hour))
			job().cycle(ctx)
			got, err = store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(ClosedState))
			Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
			Expect(notices()).To(HaveLen(1))
		},
	)

	It("does not close the card in the pass where clearing the wait failed", func() {
		item := answerCard(pushCard("clear-fail-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		Expect(
			sink.Close(ctx, sessionEndedRecord(item, float64(baseAt.Add(2*time.Minute).Unix()))),
		).To(Succeed())

		live.live = true
		clock.SetNow(at(5 * time.Minute))
		failing := jobOn(clearFailStore{QuestionReconcileStore: store})
		failing.questionEnded = scriptedQuestionEnded{
			reason: QuestionCancelledCloseReason,
			ended:  true,
		}
		failing.cycle(ctx)

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState),
			"a failed clear must not let the pass close the card")
		Expect(got.SessionEndedAt).NotTo(BeNil())
	})

	It(
		"settles delivered on the first sighting when the transcript already holds the answer line",
		func() {
			reader := &fakeTranscriptReader{holdsAny: map[string]bool{sessionEndedID: true}}
			s2 := storeWithReader(reader)
			item := answerCardOn(s2, pushCardOn(s2, "first-sighting-transcript-1", nil))
			live.live = false
			clock.SetNow(at(3 * time.Minute))
			j := jobOn(s2)
			j.cycle(ctx)

			got, err := s2.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(AnsweredState),
				"the transcript check runs before the wait starts")
			Expect(got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
			Expect(got.SessionEndedAt).To(BeNil())
		},
	)

	It(
		"names the real close bound in the kept notice when the card expiry is later than 24 hours",
		func() {
			expiry := at(72 * time.Hour)
			item := answerCard(pushCardOn(store, "notice-real-bound-1", &expiry))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			Expect(
				sink.Close(
					ctx,
					sessionEndedRecord(item, float64(baseAt.Add(2*time.Minute).Unix())),
				),
			).To(Succeed())

			clock.SetNow(at(2*time.Minute + 30*time.Minute))
			job().cycle(ctx)
			found := notices()
			Expect(found).To(HaveLen(1))
			Expect(string(found[0].Context)).To(ContainSubstring(
				expiry.Time().UTC().Format(time.RFC3339),
			), "the notice names the card's real bound, not a flat 24 hours")
		},
	)

	It("closes the kept notice when a consumed command-approval card settles", func() {
		item := answerCard(pushApprovalCard("approval-consume-1"))
		Expect(IsCommandApprovalCard(item)).To(BeTrue())
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		Expect(
			sink.Close(ctx, sessionEndedRecord(item, float64(baseAt.Add(2*time.Minute).Unix()))),
		).To(Succeed())

		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		found := notices()
		Expect(found).To(HaveLen(1))
		noticeID := found[0].ItemID

		// The session returns and the drain claims and consumes the answer once.
		clock.SetNow(at(40 * time.Minute))
		live.live = true
		grant, err := store.ClaimAnswer(ctx, item.ItemID, item.AnswerID, sessionEndedID)
		Expect(err).To(BeNil())
		_, err = store.ConsumeAnswer(ctx, item.ItemID, item.AnswerID, grant.Claim.ClaimToken)
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AnsweredState), "the approval card settles as before")
		Expect(got.AnswerDelivery).NotTo(Equal(DeliveredAnswerDelivery),
			"an approval card never gets a delivered fate")
		notice, err := store.Get(ctx, noticeID)
		Expect(err).To(BeNil())
		Expect(notice.State).To(Equal(ClosedState),
			"the consumed answer closes the kept notice even with no delivered fate")
		Expect(notices()).To(BeEmpty())
	})

	It(
		"updates the kept notice to the final wording when a hidden card closes at the bound",
		func() {
			item := answerCard(pushCard("hidden-bound-1"))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			Expect(
				sink.Close(
					ctx,
					sessionEndedRecord(item, float64(baseAt.Add(2*time.Minute).Unix())),
				),
			).To(Succeed())

			clock.SetNow(at(2*time.Minute + 30*time.Minute))
			job().cycle(ctx)
			found := notices()
			Expect(found).To(HaveLen(1))
			Expect(string(found[0].Payload)).To(ContainSubstring("Answer kept"))

			// The operator dismisses the card (hides it) before the bound.
			_, err := store.Hide(ctx, item.ItemID)
			Expect(err).To(BeNil())

			clock.SetNow(at(2*time.Minute + 24*time.Hour))
			job().cycle(ctx)
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(ClosedState))
			Expect(got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
			final := notices()
			Expect(final).To(HaveLen(1), "still the one notice, not a second")
			Expect(string(final[0].Payload)).To(ContainSubstring("Answer not delivered"),
				"a closed card never leaves 'your answer is kept' standing")
		},
	)

	It(
		"resolves the transcript path from the cached snapshot instead of globbing per card",
		func() {
			fake := &fakeTranscriptReader{
				pathBySess: map[string]string{sessionEndedID: "/fake/transcript.jsonl"},
				holdsAny:   map[string]bool{sessionEndedID: true},
			}
			reader := &countingLineReader{TranscriptReader: fake, holds: true}
			s2 := storeWithReader(reader)
			item := answerCardOn(s2, pushCardOn(s2, "counting-reader-1", nil))
			live.live = false
			clock.SetNow(at(3 * time.Minute))
			jobOn(s2).cycle(ctx)

			got, err := s2.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(AnsweredState))
			Expect(reader.atCalls).To(Equal(1), "the resolved path is scanned directly")
			Expect(fake.holdCalls).To(BeEmpty(), "no per-card HoldsLine call")
			Expect(fake.pathCalls).To(Equal(0), "no per-card Path glob")
			Expect(fake.pathsCalls).To(BeNumerically(">=", 1),
				"the path comes from the cached Paths snapshot")
		},
	)

	It(
		"keeps the transcript walk count flat across several held cards and reconcile cycles",
		func() {
			realReader, ok := NewTranscriptReader(GinkgoT().TempDir()).(*transcriptReader)
			Expect(ok).To(BeTrue())
			globCalls := 0
			realReader.globPaths = func(pattern string) ([]string, error) {
				globCalls++
				return filepath.Glob(pattern)
			}
			reader := &countingProofReader{transcriptReader: realReader}
			s2 := storeWithReader(reader)
			items := []Item{
				answerCardOn(s2, pushCardOn(s2, "walk-1", nil)),
				answerCardOn(s2, pushCardOn(s2, "walk-2", nil)),
				answerCardOn(s2, pushCardOn(s2, "walk-3", nil)),
			}
			live.live = false
			clock.SetNow(at(3 * time.Minute))
			for cycle := 1; cycle <= 3; cycle++ {
				jobOn(s2).cycle(ctx)
				for _, item := range items {
					got, err := s2.Get(ctx, item.ItemID)
					Expect(err).To(BeNil())
					Expect(got.State).To(Equal(OpenState),
						"cycle %d: the held card stays open (session gone, before the final bound)", cycle)
					Expect(
						got.Answer,
					).NotTo(BeNil(), "cycle %d: the held card keeps its answer", cycle)
				}
			}

			Expect(reader.proofCalls).To(BeNumerically(">=", 9),
				"three held cards are looked up in each of the three cycles")
			Expect(globCalls).To(Equal(1),
				"three held cards over three reconcile cycles walk the unchanged tree once")
		},
	)

	It("leaves no open kept notice after ANY exported close or settle path", func() {
		// The kept notice closes in putItem (closeKeptNoticeOnTerminalState), the
		// one place every transition to a closed or settled state passes through.
		// Every exported store method that can close or settle a held card is
		// listed here; a new close path that forgets the notice fails this table.
		openKept := func() Items {
			board, err := store.ReadBoard(ctx)
			Expect(err).To(BeNil())
			var out Items
			for _, it := range board {
				if strings.HasPrefix(string(it.DedupKey), UndeliveredNoticeDedupPrefix) &&
					it.State == OpenState &&
					strings.Contains(string(it.Payload), "Answer kept") {
					out = append(out, it)
				}
			}
			return out
		}
		type closeOp struct {
			name string
			op   func(item Item) error
		}
		// CloseIfOpen and CloseWithReason are ARM-LESS closes: heldCloseAllowed
		// refuses them for a held card, so they can never retire one.
		ops := []closeOp{
			{
				"Close (corner X)",
				func(item Item) error {
					_, err := store.Close(ctx, item.ItemID, "attention-board", nil)
					return err
				},
			},
			{
				"CloseUndeliveredQuestionEnded",
				func(item Item) error {
					_, err := store.CloseUndeliveredQuestionEnded(
						ctx, item.ItemID, QuestionClosedCloseReason, item.AnsweredAt,
					)
					return err
				},
			},
			{
				"ReconcileSessionEndedHeld at the final bound",
				func(item Item) error {
					clock.SetNow(sessionEndedFinalBound(item))
					_, err := store.ReconcileSessionEndedHeld(
						ctx, item.ItemID, QuestionSessionEndedCloseReason, item.AnsweredAt,
					)
					return err
				},
			},
			{
				"SettleAnswer",
				func(item Item) error {
					_, err := store.SettleAnswer(ctx, item.ItemID)
					return err
				},
			},
			{
				"ConsumeAnswer",
				func(item Item) error {
					grant, err := store.ClaimAnswer(ctx, item.ItemID, item.AnswerID, sessionEndedID)
					if err != nil {
						return err
					}
					_, err = store.ConsumeAnswer(
						ctx, item.ItemID, item.AnswerID, grant.Claim.ClaimToken,
					)
					return err
				},
			},
		}
		var failures []string
		for i, op := range ops {
			clock.SetNow(at(2*time.Minute + 30*time.Minute))
			item := answerCard(pushCard(fmt.Sprintf("close-class-%d", i)))
			// A delivery arm has looked at the answer, so a corner-X close of the
			// held card is allowed (heldCloseAllowed).
			_, err := store.RecordAttemptWithReason(
				ctx, item.ItemID, AttentionWatcherCarrier, RetriedOutcome,
				"session busy", sessionEndedID,
			)
			Expect(err).To(BeNil())
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			Expect(
				sink.Close(
					ctx,
					sessionEndedRecord(item, float64(baseAt.Add(2*time.Minute).Unix())),
				),
			).To(Succeed())
			job().cycle(ctx)
			Expect(openKept()).To(HaveLen(1), op.name+": seeded with an open kept notice")

			// Collect every failing path in one run, so the table reports them
			// together instead of stopping at the first.
			if err := op.op(item); err != nil {
				failures = append(failures, op.name+": op error: "+err.Error())
				continue
			}
			got, err := store.Get(ctx, item.ItemID)
			if err != nil {
				failures = append(failures, op.name+": get error: "+err.Error())
				continue
			}
			if got.State == OpenState {
				failures = append(failures, op.name+": card still open")
			}
			if n := len(openKept()); n != 0 {
				failures = append(
					failures,
					fmt.Sprintf("%s: %d kept notice(s) left open", op.name, n),
				)
			}
		}
		Expect(failures).To(BeEmpty(),
			"every close/settle path leaves no kept notice standing")
		// The duplicate close only closes the twin that does NOT hold the answer,
		// which by construction has no kept notice; a held card keeps its answer
		// and its notice. Asserted so the class is complete.
		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		heldTwin := answerCard(pushCard("close-class-twin-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		Expect(
			sink.Close(
				ctx,
				sessionEndedRecord(heldTwin, float64(baseAt.Add(2*time.Minute).Unix())),
			),
		).To(Succeed())
		job().cycle(ctx)
		Expect(openKept()).To(HaveLen(1))
		other, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionEndedID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + sessionEndedID),
			DedupKey:        "close-class-twin-other",
			InterruptClass:  "pick",
			Payload:         sessionEndedQ,
			AnswerMechanism: MessageAnswerMechanism,
			AskTool:         AskUserQuestionTool,
			QuestionID:      heldTwin.QuestionID,
			Options:         AnswerOptions{{Label: "Option A"}, {Label: "Option B"}},
		})
		Expect(err).To(BeNil())
		// Answering the twin while the held twin already holds the answer closes
		// the NEW card as a duplicate and refuses with QUESTION_ANSWERED_ELSEWHERE.
		_, err = store.Answer(
			ctx, other.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "Option A"}, nil, nil,
		)
		Expect(err).NotTo(BeNil())
		stillHeld, err := store.Get(ctx, heldTwin.ItemID)
		Expect(err).To(BeNil())
		Expect(stillHeld.State).To(Equal(OpenState), "the answer-holding twin stays open")
		Expect(openKept()).To(HaveLen(1), "its kept notice stays while the card is open")
	})

	It(
		"keeps the held card and its kept notice past expiry, since expiry never prunes a held card",
		func() {
			item := answerCard(pushCard("expiry-keeps-notice-1"))
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			Expect(
				sink.Close(
					ctx,
					sessionEndedRecord(item, float64(baseAt.Add(2*time.Minute).Unix())),
				),
			).To(Succeed())
			clock.SetNow(at(2*time.Minute + 30*time.Minute))
			job().cycle(ctx)
			Expect(notices()).To(HaveLen(1))

			// Past the card's own 24 h expiry but before the final bound (end + 24 h):
			// the card and its kept notice are kept (classifyForRead keeps a held
			// card; only the final bound closes it).
			clock.SetNow(at(24*time.Hour + time.Minute))
			board, err := store.ReadBoard(ctx)
			Expect(err).To(BeNil())
			kept := 0
			for _, it := range board {
				if it.ItemID == item.ItemID && it.State == OpenState {
					kept++
				}
			}
			Expect(kept).To(Equal(1), "a held card is never pruned at expiry")
			Expect(notices()).To(HaveLen(1))
		},
	)

	It("re-points a reused open kept notice at the new wait's close bound", func() {
		item := answerCard(pushCard("reused-notice-bound-1"))
		sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
		Expect(
			sink.Close(ctx, sessionEndedRecord(item, float64(baseAt.Add(2*time.Minute).Unix()))),
		).To(Succeed())
		clock.SetNow(at(2*time.Minute + 30*time.Minute))
		job().cycle(ctx)
		first := notices()
		Expect(first).To(HaveLen(1))
		firstBound := at(2*time.Minute + 24*time.Hour)
		Expect(string(first[0].Context)).To(ContainSubstring(
			firstBound.Time().UTC().Format(time.RFC3339),
		))

		// The session returns (the notice stays open, not acknowledged) and ends
		// again later: the same notice card is reused and re-pointed at the new
		// wait's bound.
		clock.SetNow(at(40 * time.Minute))
		live.live = true
		job().cycle(ctx)
		clock.SetNow(at(45 * time.Minute))
		live.live = false
		secondEnd := at(45 * time.Minute)
		Expect(
			sink.Close(ctx, sessionEndedRecord(item, float64(secondEnd.Time().Unix()))),
		).To(Succeed())
		clock.SetNow(secondEnd.Add(libtime.Duration(30 * time.Minute)))
		job().cycle(ctx)

		reused := notices()
		Expect(reused).To(HaveLen(1), "the open kept notice is reused, not duplicated")
		Expect(reused[0].ItemID).To(Equal(first[0].ItemID))
		Expect(string(reused[0].Context)).To(ContainSubstring(
			secondEnd.Add(libtime.Duration(HeldAnswerSessionReturnBound)).Time().UTC().
				Format(time.RFC3339),
		), "the reused notice names the NEW wait's bound")
		Expect(string(reused[0].Context)).NotTo(ContainSubstring(
			firstBound.Time().UTC().Format(time.RFC3339),
		), "the prior wait's bound is gone from the text")
	})

	It(
		"keeps the held card open on a SessionEnd close record that names the event only in event",
		func() {
			item := answerCard(pushCard("legacy-event-fallback-1"))
			line := fmt.Sprintf(
				`{"item_id":%q,"session_id":%q,"ts":%v,"event":"SessionEnd","tool_name":""}`,
				item.DedupKey.String(), sessionEndedID, float64(baseAt.Add(2*time.Minute).Unix()),
			)
			rec, ok := decodeEventRecord([]byte(line))
			Expect(ok).To(BeTrue())
			Expect(rec.ClosedBy).To(BeEmpty(), "the legacy record carries no closed_by")
			sink := NewStoreEventSink(store, nil, WithEventIngestClock(clock))
			Expect(sink.Close(ctx, rec)).To(Succeed())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(OpenState), "the event fallback keeps the held card open")
			Expect(got.SessionEndedAt).NotTo(BeNil())
		},
	)

	It("reads PositivelyLive true only for a session the readable registry holds", func() {
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(dir, "4243.json"),
			[]byte(`{"sessionId":"`+sessionEndedID+`"}`),
			0o600,
		)).To(Succeed())
		checker := NewSessionLivenessCheckerWithClock(dir, clock)
		prover, ok := checker.(sessionLivenessProver)
		Expect(ok).To(BeTrue())
		Expect(prover.PositivelyLive(ctx, sessionEndedID)).To(BeTrue())
		Expect(prover.PositivelyLive(ctx, "99999999-9999-4999-8999-999999999999")).
			To(BeFalse())
		Expect(prover.PositivelyLive(ctx, "")).To(BeFalse())
	})
})

// clearFailStore fails the ClearSessionEnded call so a spec can prove the pass
// does not close a card whose return grace could not be stored.
type clearFailStore struct {
	QuestionReconcileStore
}

func (s clearFailStore) ClearSessionEnded(_ context.Context, _ ItemID) (*Item, error) {
	return nil, errors.New("clear failed")
}

// countingLineReader wraps the fake transcript reader and counts which
// resolution surface the store used: Paths (cached snapshot), HoldsLineAt (a
// resolved path) or HoldsLine/Path (the per-card glob).
//
// ⚠️ It embeds the TranscriptReader INTERFACE, not the fake: the fake also
// implements the continuation proof, and the store would take that route instead
// of the snapshot scan this reader counts.
type countingLineReader struct {
	TranscriptReader
	atCalls int
	holds   bool
}

func (c *countingLineReader) HoldsLineAt(path string, line string, since *int64) bool {
	c.atCalls++
	return c.holds
}

// countingProofReader counts the held-answer reconcile's transcript lookups on
// the REAL reader, whose continuation proof is the path the store takes.
type countingProofReader struct {
	*transcriptReader
	proofCalls int
}

func (c *countingProofReader) HoldsLineAcrossContinuation(
	sessionID string,
	line string,
	since *int64,
	sinceSessionID string,
	notBefore time.Time,
) bool {
	c.proofCalls++
	return c.transcriptReader.HoldsLineAcrossContinuation(
		sessionID, line, since, sinceSessionID, notBefore,
	)
}
