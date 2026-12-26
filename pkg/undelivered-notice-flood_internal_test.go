// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// The 2026-12-24 defect: the first release with the session-ended wait put about
// fifty "Answer kept" notices on the board at once, one per old held card, most
// of them for permission prompts that no longer existed.
//
// These specs pin the four rules that stop it: a permission prompt never raises
// a notice, the wait starts at the real end of the session, a backlog from
// before the upgrade closes quietly, and everything else shares ONE notice.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// PrepareUndeliveredNotices lets the decision-table fake satisfy the
// reconciler's store; it has no notices to prepare.
func (s *recordingReconcileStore) PrepareUndeliveredNotices(_ context.Context) (bool, error) {
	return false, nil
}

// scriptedSessionEnds answers the last recorded turn end per session.
type scriptedSessionEnds struct {
	ends map[string]libtime.DateTime
	// running holds the sessions whose row carries no end: a turn was running.
	running map[string]bool
	err     error
}

func (s *scriptedSessionEnds) LastTurnEndedAt(
	_ context.Context,
	sessionID string,
) (*libtime.DateTime, bool, error) {
	if s.err != nil {
		return nil, false, s.err
	}
	if s.running[sessionID] {
		return nil, true, nil
	}
	if end, ok := s.ends[sessionID]; ok {
		return &end, true, nil
	}
	return nil, false, nil
}

// scriptedLiveSessions reads the listed sessions live and every other one gone.
type scriptedLiveSessions map[string]bool

func (l scriptedLiveSessions) IsLive(_ context.Context, sessionID string) bool {
	return l[sessionID]
}

func (l scriptedLiveSessions) Liveness(ctx context.Context, sessionID string) SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

// floodWorld is one store plus the scripted facts around it.
type floodWorld struct {
	ctx    context.Context
	db     libkv.DB
	clock  libtime.CurrentDateTime
	store  AttentionStore
	ends   *scriptedSessionEnds
	live   scriptedLiveSessions
	reader *fakeTranscriptReader
	base   time.Time
}

func newFloodWorld() *floodWorld {
	ctx := context.Background()
	db, err := libboltkv.OpenTemp(ctx)
	Expect(err).To(BeNil())
	DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
	w := &floodWorld{
		ctx:   ctx,
		db:    db,
		clock: libtime.NewCurrentDateTime(),
		ends: &scriptedSessionEnds{
			ends: map[string]libtime.DateTime{}, running: map[string]bool{},
		},
		live:   scriptedLiveSessions{},
		reader: &fakeTranscriptReader{holdsAny: map[string]bool{}},
		base:   time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
	}
	w.set(0)
	w.start()
	return w
}

// start builds a fresh store on the same database: a controller (re)start.
func (w *floodWorld) start() {
	w.store = NewAttentionStore(
		w.db, NewItemIDGenerator(), w.live, w.clock, libtime.Duration(15*time.Minute),
		WithLastTurnEndLookup(w.ends), WithTranscriptLineReader(w.reader),
	)
}

func (w *floodWorld) at(offset time.Duration) libtime.DateTime {
	return libtime.DateTime(w.base.Add(offset))
}

func (w *floodWorld) set(offset time.Duration) { w.clock.SetNow(w.at(offset)) }

// pass runs one reconciler cycle at the given offset.
func (w *floodWorld) pass(offset time.Duration) {
	w.set(offset)
	(&questionReconcileJob{
		store: w.store,
		records: NewSessionRecordStore(
			tempRecordDir(), w.clock, libtime.Duration(time.Hour), NewAttentionChangeNotifier(),
		),
		projector:     NewSessionRecordProjector(w.clock, libtime.Duration(time.Minute)),
		questionEnded: NewQuestionTranscriptChecker(nil, w.live),
		clock:         w.clock,
		interval:      QuestionReconcileDefaultInterval,
		grace:         libtime.Duration(time.Minute),
		liveness:      w.live,
	}).cycle(w.ctx)
}

func floodSession(n int) string {
	return fmt.Sprintf("%08d-2222-4333-8444-555555555555", n)
}

func (w *floodWorld) push(request PushRequest) Item {
	pushed, err := w.store.Push(w.ctx, request)
	Expect(err).To(BeNil())
	return *pushed
}

// question pushes and answers a message question card at the given offset.
func (w *floodWorld) question(offset time.Duration, sessionID string) Item {
	w.set(offset)
	item := w.push(PushRequest{
		ProducerID:      ProducerID(sessionID),
		ProducerKind:    SessionProducerKind,
		ProvenanceClass: ExplicitProvenanceClass,
		LivenessRef:     LivenessRef("session:" + sessionID),
		DedupKey:        DedupKey("question-" + sessionID),
		InterruptClass:  PickInterruptClass,
		Payload:         Payload("which way for " + shortID(sessionID) + "?"),
		AnswerMechanism: MessageAnswerMechanism,
		AskTool:         AskUserQuestionTool,
		QuestionID:      "tu-" + sessionID,
		Options:         AnswerOptions{{Label: "left"}, {Label: "right"}},
	})
	answered, err := w.store.Answer(
		w.ctx, item.ItemID, "attention-board", "", "",
		&Answer{Kind: OptionAnswerKind, Value: "right"}, nil, nil,
	)
	Expect(err).To(BeNil())
	Expect(heldCard(*answered)).To(BeTrue())
	return *answered
}

// permission pushes and answers a permission-mechanism card at the given offset.
func (w *floodWorld) permission(
	offset time.Duration, sessionID string, tool string, detail string,
) Item {
	w.set(offset)
	class := InterruptClass(ApproveInterruptClass)
	if tool == AskUserQuestionTool {
		class = PickInterruptClass
	}
	item := w.push(PushRequest{
		ProducerID:      ProducerID(sessionID),
		ProducerKind:    SessionProducerKind,
		ProvenanceClass: ExplicitProvenanceClass,
		LivenessRef:     LivenessRef("session:" + sessionID),
		DedupKey:        DedupKey("permission-" + sessionID),
		InterruptClass:  class,
		Payload:         Payload(tool + ": " + detail),
		AnswerMechanism: PermissionAnswerMechanism,
		AskTool:         tool,
	})
	answered, err := w.store.Answer(
		w.ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
	)
	Expect(err).To(BeNil())
	Expect(heldCard(*answered)).To(BeTrue())
	return *answered
}

// legacyNotice pushes the per-item notice an earlier version raised.
func (w *floodWorld) legacyNotice(offset time.Duration, item Item) Item {
	w.set(offset)
	return w.push(PushRequest{
		ProducerID:      UndeliveredNoticeProducerID,
		ProducerKind:    CronProducerKind,
		ProvenanceClass: ExplicitProvenanceClass,
		LivenessRef:     LivenessRef("owner:" + UndeliveredNoticeProducerID.String()),
		DedupKey:        DedupKey(UndeliveredNoticeDedupPrefix + item.ItemID.String()),
		InterruptClass:  AckInterruptClass,
		Payload:         "Answer kept — an earlier version's notice",
		AnswerMechanism: AckAnswerMechanism,
		OperatorOnly:    true,
	})
}

func (w *floodWorld) get(itemID ItemID) Item {
	item, err := w.store.Get(w.ctx, itemID)
	Expect(err).To(BeNil())
	return *item
}

// notices returns every open notice the board shows.
func (w *floodWorld) notices() Items {
	board, err := w.store.ReadBoard(w.ctx)
	Expect(err).To(BeNil())
	var result Items
	for _, item := range board {
		if item.State == OpenState && item.ProducerID == UndeliveredNoticeProducerID {
			result = append(result, item)
		}
	}
	return result
}

// notice returns the one open notice.
func (w *floodWorld) notice() Item {
	notices := w.notices()
	Expect(notices).To(HaveLen(1), "exactly one open notice")
	return notices[0]
}

func (w *floodWorld) consume(item Item) {
	grant, err := w.store.ClaimAnswer(
		w.ctx, item.ItemID, item.AnswerID, string(item.ProducerID),
	)
	Expect(err).To(BeNil())
	_, err = w.store.ConsumeAnswer(w.ctx, item.ItemID, item.AnswerID, grant.Claim.ClaimToken)
	Expect(err).To(BeNil())
}

func (w *floodWorld) expectLost(itemID ItemID) {
	got := w.get(itemID)
	ExpectWithOffset(1, got.State).To(Equal(ClosedState))
	ExpectWithOffset(1, got.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
	ExpectWithOffset(1, got.CloseReason).To(Equal(QuestionSessionEndedCloseReason))
	ExpectWithOffset(1, got.AnsweredAt).NotTo(BeNil(), "the answer stays on the closed card")
}

var _ = Describe("kept-answer flood SC1 permission prompts", func() {
	var w *floodWorld

	BeforeEach(func() { w = newFloodWorld() })

	DescribeTable("closes a held permission prompt of a gone session without a notice",
		func(tool string, detail string) {
			item := w.permission(0, floodSession(1), tool, detail)

			w.pass(time.Minute)
			w.expectLost(item.ItemID)
			Expect(w.notices()).To(BeEmpty(), "no notice at first sighting")

			for _, offset := range []time.Duration{40 * time.Minute, 25 * time.Hour} {
				w.pass(offset)
				Expect(w.notices()).To(BeEmpty(), "no notice of either kind later")
			}
		},
		Entry("Bash", "Bash", "make test"),
		Entry("Edit", "Edit", "pkg/a.go"),
	)

	It("raises no did-not-arrive notice when a live session's prompt is already over", func() {
		item := w.permission(0, floodSession(1), "Bash", "make test")

		closed, err := w.store.CloseUndeliveredQuestionEnded(
			w.ctx, item.ItemID, QuestionClosedCloseReason, item.AnsweredAt,
		)

		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(ClosedState))
		Expect(w.notices()).To(BeEmpty())
	})

	It("closes a permission prompt whose SessionEnd record already started the wait", func() {
		item := w.permission(0, floodSession(1), "Bash", "make test")
		ended := w.at(time.Minute)
		_, err := w.store.MarkSessionEnded(w.ctx, item.ItemID, &ended)
		Expect(err).To(BeNil())

		w.pass(2 * time.Minute)

		w.expectLost(item.ItemID)
		Expect(w.notices()).To(BeEmpty())
	})

	It("settles a permission prompt delivered when the transcript holds its answer", func() {
		item := w.permission(0, floodSession(1), "Bash", "make test")
		w.reader.holdsAny[floodSession(1)] = true

		w.pass(time.Minute)

		got := w.get(item.ItemID)
		Expect(got.State).To(Equal(AnsweredState))
		Expect(got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
	})

	It("leaves a permission prompt of a session that is not gone open", func() {
		w.live[floodSession(1)] = true
		item := w.permission(0, floodSession(1), "Bash", "make test")

		w.pass(time.Minute)

		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
	})

	DescribeTable("still treats an AskUserQuestion stored as permission as a question",
		func(askTool string) {
			w.set(0)
			item := w.push(PushRequest{
				ProducerID:      ProducerID(floodSession(1)),
				ProducerKind:    SessionProducerKind,
				ProvenanceClass: ExplicitProvenanceClass,
				LivenessRef:     LivenessRef("session:" + floodSession(1)),
				DedupKey:        "permission-question",
				InterruptClass:  PickInterruptClass,
				Payload:         Payload(questionCardPayloadPrefix + "which way?"),
				AnswerMechanism: PermissionAnswerMechanism,
				AskTool:         askTool,
			})
			_, err := w.store.Answer(
				w.ctx, item.ItemID, "attention-board", "", DenyDecision,
				&Answer{Kind: TextAnswerKind, Value: "right"}, nil, nil,
			)
			Expect(err).To(BeNil())

			w.pass(time.Minute)
			Expect(w.get(item.ItemID).State).To(Equal(OpenState), "the answer is kept")
			w.pass(31 * time.Minute)
			Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))
			w.pass(25 * time.Hour)
			w.expectLost(item.ItemID)
			Expect(w.notice().Payload.String()).To(ContainSubstring("Answer not delivered"))
		},
		Entry("named by its ask tool", AskUserQuestionTool),
		Entry("named by its publish prefix only", ""),
	)
})

var _ = Describe("kept-answer flood SC2 wait start and backlog", func() {
	var w *floodWorld

	BeforeEach(func() { w = newFloodWorld() })

	It("starts the wait at the first sighting, not at the last recorded turn end", func() {
		w.pass(-time.Minute) // the version runs before the card is answered
		item := w.question(0, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(10 * time.Minute)

		w.pass(39 * time.Minute)
		Expect(w.get(item.ItemID).SessionEndedAt).NotTo(BeNil())
		Expect(w.get(item.ItemID).SessionEndedAt.Time()).To(
			BeTemporally("==", w.at(39*time.Minute).Time()))
		w.pass(68 * time.Minute)
		Expect(w.notices()).To(BeEmpty())

		w.pass(69 * time.Minute)
		Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))

		w.pass(38*time.Minute + 24*time.Hour)
		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		w.pass(39*time.Minute + 24*time.Hour)
		w.expectLost(item.ItemID)
	})

	DescribeTable("falls back to the first sighting without a SessionEnd record",
		func(prepare func()) {
			w.pass(-time.Minute)
			item := w.question(0, floodSession(1))
			prepare()

			w.pass(20 * time.Minute)

			got := w.get(item.ItemID)
			Expect(got.State).To(Equal(OpenState))
			Expect(got.SessionEndedAt).NotTo(BeNil())
			Expect(got.SessionEndedAt.Time()).To(
				BeTemporally("==", w.at(20*time.Minute).Time()))
			w.pass(49 * time.Minute)
			Expect(w.notices()).To(BeEmpty())
			w.pass(50 * time.Minute)
			Expect(w.notices()).To(HaveLen(1))
		},
		Entry("end before the answer", func() {
			w.ends.ends[floodSession(1)] = w.at(-time.Hour)
		}),
		Entry("end in the future", func() {
			w.ends.ends[floodSession(1)] = w.at(72 * time.Hour)
		}),
		Entry("no ledger row", func() {}),
		Entry("lookup error", func() { w.ends.err = errors.New("ledger unreadable") }),
	)

	It("starts a new wait at the first sighting after a return", func() {
		w.pass(-time.Minute)
		item := w.question(0, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(time.Minute)
		w.pass(2 * time.Minute)
		w.live[floodSession(1)] = true
		w.pass(5 * time.Minute)
		Expect(w.get(item.ItemID).SessionReturnedAt).NotTo(BeNil())
		delete(w.live, floodSession(1))

		w.pass(20 * time.Minute)

		Expect(w.get(item.ItemID).SessionEndedAt.Time()).To(
			BeTemporally("==", w.at(20*time.Minute).Time()))
	})

	It("closes a pre-upgrade backlog with zero notices", func() {
		stamp := w.at(-6 * time.Hour)
		var backlog Items
		for i := 1; i <= 5; i++ {
			item := w.question(-72*time.Hour, floodSession(i))
			w.set(-6 * time.Hour)
			_, err := w.store.MarkSessionEnded(w.ctx, item.ItemID, &stamp)
			Expect(err).To(BeNil())
			w.legacyNotice(-5*time.Hour, item)
			backlog = append(backlog, item)
		}
		// One more whose last turn end is known, and one never seen gone before.
		known := w.question(-72*time.Hour, floodSession(6))
		w.ends.ends[floodSession(6)] = w.at(-71 * time.Hour)
		unseen := w.question(-72*time.Hour, floodSession(7))
		backlog = append(backlog, known, unseen)

		w.pass(0)

		for _, item := range backlog {
			w.expectLost(item.ItemID)
		}
		Expect(w.notices()).To(BeEmpty())
		for _, offset := range []time.Duration{31 * time.Minute, 25 * time.Hour} {
			w.pass(offset)
			Expect(w.notices()).To(BeEmpty())
		}
	})

	It("corrects a recorded card's old first-sighting stamp to its last turn end", func() {
		item := w.question(-3*time.Hour, floodSession(1))
		stamp := w.at(-time.Minute)
		w.set(-time.Minute)
		_, err := w.store.MarkSessionEnded(w.ctx, item.ItemID, &stamp)
		Expect(err).To(BeNil())
		w.ends.ends[floodSession(1)] = w.at(-2 * time.Hour)

		w.pass(0)

		got := w.get(item.ItemID)
		Expect(got.State).To(Equal(OpenState), "its wait was not over at the upgrade")
		Expect(got.SessionEndedAt.Time()).To(BeTemporally("==", w.at(-2*time.Hour).Time()))
	})

	It("keeps a recorded card whose last turn end is recent on the normal path", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(-time.Hour)

		w.pass(0)
		w.pass(time.Minute)

		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))
	})

	It("never takes the backlog path for a card answered after the marker", func() {
		w.pass(-100 * time.Hour)
		item := w.question(-99*time.Hour, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(-98 * time.Hour)

		w.pass(0)
		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		w.pass(24 * time.Hour)

		w.expectLost(item.ItemID)
		Expect(w.notice().Payload.String()).To(ContainSubstring("Answer not delivered"),
			"a loss after the upgrade is always reported")
	})

	It("does not move the marker on a second start", func() {
		w.pass(-100 * time.Hour)
		item := w.question(-99*time.Hour, floodSession(1))
		w.live[floodSession(1)] = true

		w.pass(-98 * time.Hour)

		// The controller restarts long after the answer, with the session gone;
		// were the marker written again here, this card would count as upgrade
		// backlog and close at once.
		delete(w.live, floodSession(1))
		w.start()
		w.pass(0)

		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		w.pass(30 * time.Minute)
		Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))
	})
})

var _ = Describe("kept-answer flood SC3 one grouped notice", func() {
	var w *floodWorld

	BeforeEach(func() {
		w = newFloodWorld()
		w.pass(-time.Minute)
	})

	// raised answers n questions, ends their sessions and runs the pass that
	// tells the operator.
	raised := func(n int) Items {
		var items Items
		for i := 1; i <= n; i++ {
			items = append(items, w.question(0, floodSession(i)))
		}
		w.pass(time.Minute)
		w.pass(31 * time.Minute)
		return items
	}

	It("reports several kept answers on one notice", func() {
		items := raised(3)

		notice := w.notice()
		Expect(notice.DedupKey).To(Equal(UndeliveredNoticeGroupDedupKey))
		Expect(notice.Target).To(Equal(OperatorTarget))
		Expect(notice.AnswerMechanism).To(Equal(AckAnswerMechanism))
		Expect(notice.UndeliveredMembers).To(HaveLen(3))
		Expect(notice.Payload.String()).To(ContainSubstring("3 questions"))
		Expect(notice.Payload.String()).To(ContainSubstring("3 kept, 0 lost"))
		for _, item := range items {
			Expect(notice.Context.String()).To(ContainSubstring(shortID(string(item.ProducerID))))
		}
		Expect(notice.Context.String()).To(ContainSubstring(
			w.at(time.Minute + 24*time.Hour).Time().Format(time.RFC3339)))
		Expect(notice.Payload.String()+notice.Context.String()).NotTo(ContainSubstring("right"),
			"never the answer text")
	})

	It("states the kept and lost split", func() {
		items := raised(3)
		_, err := w.store.CloseUndeliveredQuestionEnded(
			w.ctx, items[0].ItemID, QuestionClosedCloseReason, items[0].AnsweredAt,
		)
		Expect(err).To(BeNil())

		notice := w.notice()
		Expect(notice.Payload.String()).To(ContainSubstring("3 questions"))
		Expect(notice.Payload.String()).To(ContainSubstring("2 kept, 1 lost"))
	})

	It("puts a question-ended loss of a live session on the same notice", func() {
		w.live[floodSession(1)] = true
		w.live[floodSession(2)] = true
		for i := 1; i <= 2; i++ {
			item := w.question(0, floodSession(i))
			_, err := w.store.CloseUndeliveredQuestionEnded(
				w.ctx, item.ItemID, QuestionClosedCloseReason, item.AnsweredAt,
			)
			Expect(err).To(BeNil())
		}

		notice := w.notice()
		Expect(notice.Payload.String()).To(ContainSubstring("Answer not delivered"))
		Expect(notice.Payload.String()).To(ContainSubstring("0 kept, 2 lost"))
	})

	It("lowers the count on a delivery and closes when the last member leaves", func() {
		items := raised(3)
		noticeID := w.notice().ItemID

		w.consume(items[0])
		Expect(w.notice().ItemID).To(Equal(noticeID))
		Expect(w.notice().Payload.String()).To(ContainSubstring("2 kept, 0 lost"))
		Expect(w.notice().UndeliveredMembers.Index(items[0].ItemID)).To(Equal(-1))

		w.consume(items[1])
		single := w.notice()
		Expect(single.Payload.String()).To(Equal(keptAnswerNoticePayload(
			string(items[2].ProducerID), items[2].Payload.String(),
		)), "one member keeps the per-item wording")
		Expect(single.Context.String()).To(Equal(keptAnswerNoticeContext(
			string(items[2].ProducerID), items[2].ItemID, QuestionSessionEndedCloseReason, "",
			w.at(time.Minute+24*time.Hour),
		)))

		w.consume(items[2])
		Expect(w.notices()).To(BeEmpty())
		closed := w.get(noticeID)
		Expect(closed.State).To(Equal(ClosedState))
		Expect(closed.CloseReason).To(Equal(AnswerDeliveredCloseReason))
	})

	It("moves every member to lost on the same notice at the final bound", func() {
		items := raised(2)
		noticeID := w.notice().ItemID

		w.pass(time.Minute + 24*time.Hour)

		for _, item := range items {
			w.expectLost(item.ItemID)
		}
		Expect(w.notice().ItemID).To(Equal(noticeID))
		Expect(w.notice().Payload.String()).To(ContainSubstring("0 kept, 2 lost"))
	})

	DescribeTable("does not raise an acknowledged kept stage again, and reports the loss once",
		func(acknowledge func(ItemID) error) {
			items := raised(2)
			first := w.notice()
			Expect(acknowledge(first.ItemID)).To(Succeed())

			w.pass(2 * time.Hour)
			Expect(w.notices()).To(BeEmpty())

			w.pass(time.Minute + 24*time.Hour)
			lost := w.notice()
			Expect(lost.ItemID).NotTo(Equal(first.ItemID))
			Expect(lost.UndeliveredMembers).To(HaveLen(2))
			Expect(lost.Payload.String()).To(ContainSubstring("0 kept, 2 lost"))
			Expect(w.get(items[0].ItemID).State).To(Equal(ClosedState))

			// The next two losses read the same, and must still reach the board.
			Expect(acknowledge(lost.ItemID)).To(Succeed())
			w.live[floodSession(8)] = true
			w.live[floodSession(9)] = true
			for i := 8; i <= 9; i++ {
				item := w.question(26*time.Hour, floodSession(i))
				_, err := w.store.CloseUndeliveredQuestionEnded(
					w.ctx, item.ItemID, QuestionClosedCloseReason, item.AnsweredAt,
				)
				Expect(err).To(BeNil())
			}
			Expect(w.notice().Payload).To(Equal(lost.Payload))
		},
		Entry("closed on the board", func(id ItemID) error {
			_, err := w.store.Close(w.ctx, id, "attention-board", nil)
			return err
		}),
		Entry("answered on the board", func(id ItemID) error {
			_, err := w.store.Answer(
				w.ctx, id, "attention-board", "", "",
				&Answer{Kind: HiddenAnswerKind}, nil, nil,
			)
			return err
		}),
	)

	It("caps the member list", func() {
		raised(14)

		notice := w.notice()
		Expect(notice.UndeliveredMembers).To(HaveLen(14))
		Expect(strings.Count(notice.Context.String(), "\n- ")).To(Equal(11))
		Expect(notice.Context.String()).To(ContainSubstring("and 4 more"))
	})
})

var _ = Describe("kept-answer flood SC3 per-item notices of an earlier version", func() {
	var w *floodWorld

	BeforeEach(func() { w = newFloodWorld() })

	It("retires them into the grouped notice on the first pass", func() {
		ended := w.at(-2 * time.Hour)
		var kept, legacy Items
		for i := 1; i <= 2; i++ {
			item := w.question(-3*time.Hour, floodSession(i))
			w.set(-2 * time.Hour)
			_, err := w.store.MarkSessionEnded(w.ctx, item.ItemID, &ended)
			Expect(err).To(BeNil())
			kept = append(kept, item)
			legacy = append(legacy, w.legacyNotice(-time.Hour, item))
		}
		// A lost answer of a live session, one that settled since, and a prompt.
		w.live[floodSession(3)] = true
		lost := w.question(-3*time.Hour, floodSession(3))
		_, err := w.store.CloseUndeliveredQuestionEnded(
			w.ctx, lost.ItemID, QuestionClosedCloseReason, lost.AnsweredAt,
		)
		Expect(err).To(BeNil())
		settled := w.question(-3*time.Hour, floodSession(4))
		_, err = w.store.SettleAnswer(w.ctx, settled.ItemID)
		Expect(err).To(BeNil())
		prompt := w.permission(-3*time.Hour, floodSession(5), "Bash", "make test")
		for _, item := range (Items{lost, settled, prompt}) {
			legacy = append(legacy, w.legacyNotice(-time.Hour, item))
		}

		w.pass(0)

		notice := w.notice()
		Expect(notice.DedupKey).To(Equal(UndeliveredNoticeGroupDedupKey))
		Expect(notice.Payload.String()).To(ContainSubstring("2 kept, 1 lost"))
		for _, item := range append(kept, lost) {
			Expect(notice.UndeliveredMembers.Index(item.ItemID)).To(BeNumerically(">=", 0))
		}
		for _, item := range legacy {
			got := w.get(item.ItemID)
			Expect(got.State).To(Equal(ClosedState))
			Expect(got.CloseReason).To(Equal(NoticeGroupedCloseReason))
		}
	})

	It("keeps the last refusal of a retired loss and runs once per start", func() {
		w.live[floodSession(1)] = true
		w.set(-3 * time.Hour)
		lost := w.question(-3*time.Hour, floodSession(1))
		_, err := w.store.RecordAttemptCount(w.ctx, lost.ItemID, DeliveryRetry, "session busy")
		Expect(err).To(BeNil())
		_, err = w.store.CloseUndeliveredQuestionEnded(
			w.ctx, lost.ItemID, QuestionClosedCloseReason, lost.AnsweredAt,
		)
		Expect(err).To(BeNil())
		direct := w.notice()
		_, err = w.store.Close(w.ctx, direct.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())
		w.legacyNotice(-time.Hour, lost)
		w.set(0)

		changed, err := w.store.PrepareUndeliveredNotices(w.ctx)
		Expect(err).To(BeNil())
		Expect(changed).To(BeTrue())
		Expect(w.notice().Payload).To(Equal(direct.Payload), "one loss reads as it always did")
		Expect(w.notice().Payload.String()).To(ContainSubstring("(session busy)"))

		changed, err = w.store.PrepareUndeliveredNotices(w.ctx)
		Expect(err).To(BeNil())
		Expect(changed).To(BeFalse())
	})
})
