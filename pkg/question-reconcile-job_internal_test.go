// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs: the reconciler's decision table is a pure function of the
// board and the record, so it is driven directly through `cycle` rather than
// through the ticker — the same shape the other in-process jobs' specs use.

import (
	"context"
	stderrors "errors"
	"os"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// failOpenLiveness is IsLive=true (fail-open) while PositivelyLive reports the
// scripted answer, modelling an unreadable registry.
type failOpenLiveness struct {
	positively bool
}

func (l failOpenLiveness) IsLive(_ context.Context, _ string) bool { return true }

func (l failOpenLiveness) Liveness(ctx context.Context, sessionID string) SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

func (l failOpenLiveness) PositivelyLive(_ context.Context, _ string) bool {
	return l.positively
}

// recordingReconcileStore records the reconciler's closes instead of performing
// them, so a spec asserts the DECISION without a store round-trip.
type recordingReconcileStore struct {
	board             Items
	readErr           error
	closeErr          error
	closed            map[ItemID]CloseReason
	closedUndelivered map[ItemID]CloseReason
	sessionEndedHeld  map[ItemID]CloseReason
	clearedEnded      []ItemID
	bound             map[ItemID]string
	// pointerClaimed makes the atomic pointer-fallback close refuse (a claim or
	// receipt exists for the item's current answer).
	pointerClaimed bool
}

func (s *recordingReconcileStore) ReconcileSessionEndedHeld(
	_ context.Context,
	itemID ItemID,
	reason CloseReason,
	_ *libtime.DateTime,
) (*Item, error) {
	if s.closeErr != nil {
		return nil, s.closeErr
	}
	if s.sessionEndedHeld == nil {
		s.sessionEndedHeld = map[ItemID]CloseReason{}
	}
	s.sessionEndedHeld[itemID] = reason
	return &Item{ItemID: itemID, State: OpenState}, nil
}

func (s *recordingReconcileStore) ClearSessionEnded(
	_ context.Context,
	itemID ItemID,
) (*Item, error) {
	s.clearedEnded = append(s.clearedEnded, itemID)
	return &Item{ItemID: itemID, State: OpenState}, nil
}

func (s *recordingReconcileStore) ReadBoard(_ context.Context) (Items, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.board, nil
}

func (s *recordingReconcileStore) CloseWithReason(
	_ context.Context,
	itemID ItemID,
	reason CloseReason,
) (*Item, error) {
	if s.closeErr != nil {
		return nil, s.closeErr
	}
	if s.closed == nil {
		s.closed = map[ItemID]CloseReason{}
	}
	s.closed[itemID] = reason
	return &Item{ItemID: itemID, State: ClosedState, CloseReason: reason}, nil
}

func (s *recordingReconcileStore) CloseUndeliveredQuestionEnded(
	_ context.Context,
	itemID ItemID,
	reason CloseReason,
	_ *libtime.DateTime,
) (*Item, error) {
	if s.closeErr != nil {
		return nil, s.closeErr
	}
	if s.closedUndelivered == nil {
		s.closedUndelivered = map[ItemID]CloseReason{}
	}
	s.closedUndelivered[itemID] = reason
	return &Item{ItemID: itemID, State: ClosedState, CloseReason: reason}, nil
}

// CloseUndeliveredPointerFallback records the fallback close unless the fake is
// set to report a pointer claim (the atomic guard refusing the close).
func (s *recordingReconcileStore) CloseUndeliveredPointerFallback(
	_ context.Context,
	itemID ItemID,
	reason CloseReason,
	_ *libtime.DateTime,
) (*Item, error) {
	if s.closeErr != nil {
		return nil, s.closeErr
	}
	if s.pointerClaimed {
		return &Item{ItemID: itemID, State: OpenState}, nil
	}
	if s.closedUndelivered == nil {
		s.closedUndelivered = map[ItemID]CloseReason{}
	}
	s.closedUndelivered[itemID] = reason
	return &Item{ItemID: itemID, State: ClosedState, CloseReason: reason}, nil
}

func (s *recordingReconcileStore) BindQuestionID(
	_ context.Context,
	itemID ItemID,
	questionID string,
) (*Item, error) {
	if s.bound == nil {
		s.bound = map[ItemID]string{}
	}
	s.bound[itemID] = questionID
	return &Item{ItemID: itemID, QuestionID: questionID}, nil
}

var _ = Describe("questionReconcileJob", func() {
	var ctx context.Context
	var store *recordingReconcileStore
	var records SessionRecordStore
	var writeClock libtime.CurrentDateTime
	var window libtime.Duration

	const sessionID = "11111111-1111-4111-8111-111111111111"

	BeforeEach(func() {
		ctx = context.Background()
		store = &recordingReconcileStore{}
		writeClock = libtime.NewCurrentDateTime()
		window = libtime.Duration(60 * time.Second)
		records = NewSessionRecordStore(
			// A temp dir per spec: the store's snapshot is its own state.
			tempRecordDir(),
			writeClock,
			libtime.Duration(time.Hour),
			NewAttentionChangeNotifier(),
		)
	})

	// job builds the reconciler under test with an explicit read clock, so the
	// freshness verdict is deterministic, and the same clock for the grace guard.
	job := func(readClock libtime.CurrentDateTime) *questionReconcileJob {
		return &questionReconcileJob{
			store:     store,
			records:   records,
			projector: NewSessionRecordProjector(readClock, window),
			clock:     readClock,
			interval:  QuestionReconcileDefaultInterval,
			grace:     window,
		}
	}

	openCard := func(questionID string) Item {
		return Item{
			ItemID:     "card-1",
			ProducerID: ProducerID(sessionID),
			State:      OpenState,
			QuestionID: questionID,
		}
	}

	writeRecord := func(record SessionRecord) {
		_, err := records.WriteObserved(ctx, record)
		Expect(err).To(BeNil())
	}

	permissionRecord := func(questionID string) SessionRecord {
		return SessionRecord{
			SessionID: sessionID,
			Activity:  IdleSessionRecordActivity,
			Question: &SessionRecordQuestion{
				ID:      questionID,
				Kind:    PermissionSessionRecordQuestionKind,
				Channel: PermissionToolSessionRecordQuestionChannel,
			},
		}
	}

	It("leaves a freshly created card alone", func() {
		// ⚠️ The card and the record are written by two producers, so a card that
		// is younger than the grace window must not be closed on a record that has
		// simply not caught up yet — the mismatch here is LAG, not evidence.
		writeRecord(permissionRecord("tu-2"))
		card := openCard("tu-1")
		card.CreatedAt = writeClock.Now()
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty(),
			"a card younger than the grace window is not evidence yet")
	})

	It("closes a card once it is older than the grace window", func() {
		writeRecord(permissionRecord("tu-2"))
		card := openCard("tu-1")
		card.CreatedAt = writeClock.Now().Add(-(window + libtime.Duration(time.Second)))
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(HaveKeyWithValue(
			ItemID("card-1"), NotOpenQuestionCloseReason,
		), "past the grace window the record has had a full window to speak")
	})

	// ⚠️ SC4: the wrapper holds ONE Question per session, so a second park
	// replaces the first in the record (`closed.by: replaced`) while the replaced
	// park is still waiting in the wrapper's pending registry and its child-side
	// hook still waits on this card. Closing the card removes its only answer
	// route.
	It("leaves a permission card open when its question was replaced by a newer park", func() {
		record := permissionRecord("tu-2")
		record.Closed = &SessionRecordClosed{QuestionID: "tu-1", By: "replaced"}
		writeRecord(record)
		card := openCard("tu-1")
		card.AnswerMechanism = PermissionAnswerMechanism
		card.CreatedAt = writeClock.Now().Add(-(window + libtime.Duration(time.Second)))
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty(),
			"a replaced question is not an ended park — the card is its only answer route")
	})

	It("still closes a permission card whose question ended by answer", func() {
		record := permissionRecord("tu-2")
		record.Closed = &SessionRecordClosed{QuestionID: "tu-1", By: "answer"}
		writeRecord(record)
		card := openCard("tu-1")
		card.AnswerMechanism = PermissionAnswerMechanism
		card.CreatedAt = writeClock.Now().Add(-(window + libtime.Duration(time.Second)))
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(HaveKeyWithValue(
			ItemID("card-1"), QuestionClosedCloseReason,
		), "an answered question still closes its card")
	})

	It("leaves the board alone when the read fails", func() {
		store.board = Items{openCard("tu-1")}
		store.readErr = stderrors.New("board unavailable")

		Expect(func() { job(writeClock).cycle(ctx) }).NotTo(Panic())
		Expect(store.closed).To(BeEmpty(),
			"a failed board read closes nothing")
	})

	It("leaves a card alone when it names the record's open question", func() {
		writeRecord(permissionRecord("tu-1"))
		store.board = Items{openCard("tu-1")}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty(),
			"a card that IS its record's open question must stay open")
	})

	It("closes a card whose question the record reports closed", func() {
		writeRecord(SessionRecord{
			SessionID: sessionID,
			Activity:  IdleSessionRecordActivity,
			Closed:    &SessionRecordClosed{QuestionID: "tu-1", By: "answer"},
		})
		store.board = Items{openCard("tu-1")}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(HaveKeyWithValue(
			ItemID("card-1"), QuestionClosedCloseReason,
		))
	})

	// One case per close cause: each closes the card in the same pass that sees
	// the close. Policy release and timeout both release the park through the
	// answer path (`claude-supervisor` `pkg/supervisor.go` `applyPolicy` and
	// `scheduleTimeout` call `Answer`), so the record's `closed.by` is `answer`
	// for all three; a pane answer closes with `pane`; the next prompt moves the
	// record's open question on.
	closedRecord := func(by string) SessionRecord {
		return SessionRecord{
			SessionID: sessionID,
			Activity:  IdleSessionRecordActivity,
			Closed:    &SessionRecordClosed{QuestionID: "tu-1", By: by},
		}
	}

	DescribeTable("closes a card in the same pass for every close cause",
		func(record SessionRecord, want CloseReason) {
			writeRecord(record)
			store.board = Items{openCard("tu-1")}

			job(writeClock).cycle(ctx)

			Expect(store.closed).To(HaveKeyWithValue(ItemID("card-1"), want))
		},
		Entry("answer", closedRecord("answer"), QuestionClosedCloseReason),
		Entry("policy release", closedRecord("answer"), QuestionClosedCloseReason),
		Entry("timeout", closedRecord("answer"), QuestionClosedCloseReason),
		Entry("forget", closedRecord("forget"), QuestionClosedCloseReason),
		Entry("pane answer", closedRecord("pane"), QuestionClosedCloseReason),
		Entry("next prompt", permissionRecord("tu-2"), NotOpenQuestionCloseReason),
	)

	It("closes a card whose question is not the record's open one", func() {
		writeRecord(permissionRecord("tu-2"))
		store.board = Items{openCard("tu-1")}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(HaveKeyWithValue(
			ItemID("card-1"), NotOpenQuestionCloseReason,
		))
	})

	It("never re-points a card at the record's new question", func() {
		writeRecord(permissionRecord("tu-2"))
		store.board = Items{openCard("tu-1")}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(HaveKeyWithValue(
			ItemID("card-1"), NotOpenQuestionCloseReason,
		), "the card is retired, not bound to the new ask")
	})

	It("leaves a card with no question id alone", func() {
		writeRecord(permissionRecord("tu-2"))
		store.board = Items{openCard("")}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty(),
			"absence of an id is not a contradiction")
	})

	It("leaves a card alone when its session has no record", func() {
		store.board = Items{openCard("tu-1")}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty(),
			"a record that does not exist cannot say the question closed")
	})

	It("leaves a card alone when the record is stale", func() {
		writeRecord(SessionRecord{
			SessionID: sessionID,
			Activity:  IdleSessionRecordActivity,
			Closed:    &SessionRecordClosed{QuestionID: "tu-1", By: "answer"},
		})
		store.board = Items{openCard("tu-1")}
		staleClock := libtime.NewCurrentDateTime()
		staleClock.SetNow(writeClock.Now().Add(2 * window))

		job(staleClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty(),
			"a stale record is a snapshot, not a statement about now")
	})

	It("closes a held card as undelivered when its question provably ended", func() {
		writeRecord(SessionRecord{
			SessionID: sessionID,
			Activity:  IdleSessionRecordActivity,
			Closed:    &SessionRecordClosed{QuestionID: "tu-1", By: "answer"},
		})
		card := openCard("tu-1")
		answeredAt := writeClock.Now()
		card.AnsweredAt = &answeredAt
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty(),
			"a held card is closed through the undelivered transition, not CloseWithReason")
		Expect(store.closedUndelivered).To(HaveKeyWithValue(
			ItemID("card-1"), QuestionClosedCloseReason,
		), "a question that ended has no menu left to carry the answer into")
	})

	It("leaves a held card alone while its question is still open", func() {
		writeRecord(permissionRecord("tu-1"))
		card := openCard("tu-1")
		answeredAt := writeClock.Now()
		card.AnsweredAt = &answeredAt
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty())
		Expect(store.closedUndelivered).To(BeEmpty(),
			"a live question still owns its held answer")
	})

	// ⚠️ SC3: the operator's own newer prompt ended the question (`moved-on`),
	// so the click had no effect on purpose — the card says so with the reason
	// in the same pass (the reconciler runs every 15 s, well inside one minute).
	It("closes a pointer-ready held card moved-on with the reason", func() {
		writeRecord(SessionRecord{
			SessionID: sessionID,
			Activity:  IdleSessionRecordActivity,
			Closed:    &SessionRecordClosed{QuestionID: "tu-1", By: "moved-on"},
		})
		card := openCard("tu-1")
		answeredAt := writeClock.Now()
		card.AnsweredAt = &answeredAt
		card.AnswerID = AnswerID("answer-1")
		card.Answer = &Answer{Kind: TextAnswerKind, Value: "Option A"}
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closedUndelivered).To(HaveKeyWithValue(
			ItemID("card-1"), MovedOnCloseReason,
		), "the card carries the moved-on reason instead of waiting on a lost answer")
	})

	// ⚠️ Regression: a moved-on pointer-ready held
	// card with the normal transcript tool_result must still close with
	// MovedOnCloseReason — the transcript arm must not shadow the moved-on close
	// and leave it to the 2 h fallback as question_closed.
	It(
		"closes a pointer-ready held card moved-on even when the transcript shows the question ended",
		func() {
			writeRecord(SessionRecord{
				SessionID: sessionID,
				Activity:  IdleSessionRecordActivity,
				Closed:    &SessionRecordClosed{QuestionID: "tu-1", By: "moved-on"},
			})
			card := openCard("tu-1")
			answeredAt := writeClock.Now()
			card.AnsweredAt = &answeredAt
			card.AnswerID = AnswerID("answer-1")
			card.Answer = &Answer{Kind: TextAnswerKind, Value: "Option A"}
			store.board = Items{card}
			movedOnJob := job(writeClock)
			movedOnJob.questionEnded = scriptedQuestionEnded{
				reason: QuestionEndedCloseReason,
				ended:  true,
			}

			movedOnJob.cycle(ctx)

			Expect(store.closedUndelivered).To(HaveKeyWithValue(
				ItemID("card-1"), MovedOnCloseReason,
			), "moved-on wins over the transcript evidence")
		},
	)

	// ⚠️ Regression: a pointer-ready held card PAST the 2 h pointer fallback with
	// a moved-on record must still close with MovedOnCloseReason — the fallback
	// must not close it first as question_closed.
	It(
		"keeps the moved-on reason past the 2 h pointer fallback when the transcript shows the question ended",
		func() {
			writeRecord(SessionRecord{
				SessionID: sessionID,
				Activity:  IdleSessionRecordActivity,
				Closed:    &SessionRecordClosed{QuestionID: "tu-1", By: "moved-on"},
			})
			card := openCard("tu-1")
			answeredAt := writeClock.Now().Add(
				libtime.Duration(-(PointerDeliveryFallback + time.Minute)),
			)
			card.AnsweredAt = &answeredAt
			card.AnswerID = AnswerID("answer-1")
			card.Answer = &Answer{Kind: TextAnswerKind, Value: "Option A"}
			store.board = Items{card}
			movedOnJob := job(writeClock)
			movedOnJob.questionEnded = scriptedQuestionEnded{
				reason: QuestionEndedCloseReason,
				ended:  true,
			}

			movedOnJob.cycle(ctx)

			Expect(store.closedUndelivered).To(HaveKeyWithValue(
				ItemID("card-1"), MovedOnCloseReason,
			), "moved-on wins over the 2 h fallback")
		},
	)

	// The transcript arm's pointer-ready branch: when only the transcript shows
	// the question ended (the record still shows it open), the pointer-ready held
	// card stays open for the Stop-hook pointer.
	It(
		"keeps a pointer-ready held card open when only the transcript shows the question ended",
		func() {
			writeRecord(permissionRecord("tu-1"))
			card := openCard("tu-1")
			answeredAt := writeClock.Now()
			card.AnsweredAt = &answeredAt
			card.AnswerID = AnswerID("answer-1")
			card.Answer = &Answer{Kind: TextAnswerKind, Value: "Option A"}
			store.board = Items{card}
			transcriptJob := job(writeClock)
			transcriptJob.questionEnded = scriptedQuestionEnded{
				reason: QuestionEndedCloseReason,
				ended:  true,
			}

			transcriptJob.cycle(ctx)

			Expect(store.closedUndelivered).To(BeEmpty(),
				"the Stop-hook pointer delivers the held answer at the turn boundary")
		},
	)

	// A held pointer-ready answer whose question the turn ended is NOT closed as
	// undeliverable: the Stop hook runs at that turn boundary and points at it.
	It("keeps a pointer-ready held card open when the turn ended its question", func() {
		writeRecord(SessionRecord{
			SessionID: sessionID,
			Activity:  IdleSessionRecordActivity,
			Closed:    &SessionRecordClosed{QuestionID: "tu-1", By: "replaced"},
		})
		card := openCard("tu-1")
		answeredAt := writeClock.Now()
		card.AnsweredAt = &answeredAt
		card.AnswerID = AnswerID("answer-1")
		card.Answer = &Answer{Kind: TextAnswerKind, Value: "Option A"}
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closedUndelivered).To(BeEmpty(),
			"the Stop-hook pointer route delivers it at the turn boundary")
	})

	// The 2 h fallback bounds a held answer no Stop hook ever claimed.
	It("closes a pointer-ready held card after the 2 h pointer fallback", func() {
		writeRecord(closedRecord("replaced"))
		card := openCard("tu-1")
		answeredAt := writeClock.Now().Add(
			libtime.Duration(-(PointerDeliveryFallback + time.Minute)),
		)
		card.AnsweredAt = &answeredAt
		card.AnswerID = AnswerID("answer-1")
		card.Answer = &Answer{Kind: TextAnswerKind, Value: "Option A"}
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closedUndelivered).To(HaveKeyWithValue(
			ItemID("card-1"), QuestionClosedCloseReason,
		), "an unclaimed pointer answer ends failed_closed at the fallback bound")
	})

	// ⚠️ IsLive is fail-open: a liveness answer that is not PROVEN live must
	// leave the card to the session-ended wait, not close it at the 2 h fallback.
	It("does not close a pointer-ready held card when liveness is not positively proven", func() {
		writeRecord(closedRecord("replaced"))
		card := openCard("tu-1")
		answeredAt := writeClock.Now().Add(
			libtime.Duration(-(PointerDeliveryFallback + time.Minute)),
		)
		card.AnsweredAt = &answeredAt
		card.AnswerID = AnswerID("answer-1")
		card.Answer = &Answer{Kind: TextAnswerKind, Value: "Option A"}
		store.board = Items{card}
		unprovenJob := job(writeClock)
		unprovenJob.liveness = failOpenLiveness{positively: false}

		unprovenJob.cycle(ctx)

		Expect(store.closedUndelivered).To(BeEmpty(),
			"fail-open liveness is not proof the session is live")
	})

	// ⚠️ The fallback close refuses atomically when the pointer route holds a
	// live claim or a receipt: the store method returns the card open and the
	// reconciler records no close.
	It(
		"leaves a pointer-ready held card open at the fallback bound when the pointer route claimed it",
		func() {
			writeRecord(closedRecord("replaced"))
			card := openCard("tu-1")
			answeredAt := writeClock.Now().Add(
				libtime.Duration(-(PointerDeliveryFallback + time.Minute)),
			)
			card.AnsweredAt = &answeredAt
			card.AnswerID = AnswerID("answer-1")
			card.Answer = &Answer{Kind: TextAnswerKind, Value: "Option A"}
			store.board = Items{card}
			store.pointerClaimed = true

			job(writeClock).cycle(ctx)

			Expect(store.closedUndelivered).To(BeEmpty(),
				"a claimed answer is left to the pointer route")
		},
	)

	It("leaves a closed card alone", func() {
		writeRecord(permissionRecord("tu-2"))
		card := openCard("tu-1")
		card.State = ClosedState
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.closed).To(BeEmpty())
	})

	It("keeps going when one close fails", func() {
		writeRecord(permissionRecord("tu-2"))
		store.board = Items{openCard("tu-1")}
		store.closeErr = stderrors.New("store unavailable")

		Expect(func() { job(writeClock).cycle(ctx) }).NotTo(Panic())
		Expect(store.closed).To(BeEmpty())
	})

	It("treats a deferred manager-tier close as not closed, without failing", func() {
		writeRecord(permissionRecord("tu-2"))
		store.board = Items{openCard("tu-1")}
		store.closeErr = ErrManagerTierCloseDeferred

		Expect(func() { job(writeClock).cycle(ctx) }).NotTo(Panic())
		Expect(store.closed).To(BeEmpty(),
			"a deferred close is retried on the next pass, not recorded as closed")
	})

	var (
		now          libtime.DateTime
		openedAt     libtime.DateTime
		choiceRecord func(questionID, text string) SessionRecord
		parkCard     func(createdAt libtime.DateTime, questionText string) Item
	)
	BeforeEach(func() {
		now = writeClock.Now()
		openedAt = now.Add(-libtime.Duration(time.Second))
		choiceRecord = func(questionID, text string) SessionRecord {
			return SessionRecord{
				SessionID: sessionID,
				Activity:  IdleSessionRecordActivity,
				Question: &SessionRecordQuestion{
					ID:       questionID,
					Kind:     ChoiceSessionRecordQuestionKind,
					Text:     text,
					OpenedAt: &openedAt,
					Channel:  PermissionToolSessionRecordQuestionChannel,
				},
			}
		}
		parkCard = func(createdAt libtime.DateTime, questionText string) Item {
			card := openCard("")
			card.CreatedAt = createdAt
			card.DedupKey = "park:11111111"
			card.Payload = Payload(
				"this session is parked on a question.\n\nQuestion: " + questionText,
			)
			return card
		}
	})

	// A park card can be created while the session record lags; once the record
	// names the question, the reconciler binds its question id by the exact
	// question text the card carries, so the twin cards can join at answer time.
	It("binds the question id on a park card when the record names its question", func() {
		writeRecord(choiceRecord("question-1", "Apply three label fixes?"))
		store.board = Items{parkCard(now, "Apply three label fixes?")}

		job(writeClock).cycle(ctx)

		Expect(store.bound).To(HaveKeyWithValue(ItemID("card-1"), "question-1"))
		Expect(store.closed).To(BeEmpty())
	})

	It("does not bind a park card whose question text differs from the record's", func() {
		writeRecord(choiceRecord("question-1", "A different question"))
		store.board = Items{parkCard(now, "Apply three label fixes?")}

		job(writeClock).cycle(ctx)

		Expect(store.bound).To(BeEmpty(),
			"an unmatched card never joins another card's question")
	})

	It("binds the question id on a hook card whose dedup key is the record's question id", func() {
		writeRecord(choiceRecord("question-1", "Apply three label fixes?"))
		card := openCard("")
		card.CreatedAt = now
		card.DedupKey = "question-1"
		card.Payload = "Apply three label fixes?"
		store.board = Items{card}

		job(writeClock).cycle(ctx)

		Expect(store.bound).To(HaveKeyWithValue(ItemID("card-1"), "question-1"))
	})

	It("does not bind a card older than the record's open question", func() {
		// The same question text asked again later: the card predates the open
		// question, so it belongs to the earlier ask and must not join this one.
		// The text matches exactly, so only the age rule rejects it.
		record := choiceRecord("question-2", "Apply three label fixes?")
		record.Closed = &SessionRecordClosed{QuestionID: "question-1", By: "answer"}
		writeRecord(record)
		store.board = Items{parkCard(openedAt.Add(-libtime.Duration(time.Second)),
			"Apply three label fixes?")}

		job(writeClock).cycle(ctx)

		Expect(store.bound).To(BeEmpty(),
			"a card older than the open question never binds to it")
	})

	It("does not bind a cut prompt when two questions start with the same words", func() {
		// Two questions in one session that start with the same words: the cut
		// prompt's prefix is a prefix of the open question's text, so only the
		// earlier-question rule rejects it.
		record := choiceRecord("question-2",
			"Apply three label fixes to the task list on the goal page — second pass")
		record.Closed = &SessionRecordClosed{QuestionID: "question-1", By: "moved-on"}
		writeRecord(record)
		store.board = Items{parkCard(now,
			"Apply three label fixes to the task list on the goal page — …")}

		job(writeClock).cycle(ctx)

		Expect(store.bound).To(BeEmpty(),
			"a cut prompt could match more than one question and must not bind")
	})

	It("binds a cut prompt on its prefix while the session has had no earlier question", func() {
		writeRecord(choiceRecord("question-1",
			"Apply three label fixes to the task list on the goal page — long question text"))
		store.board = Items{parkCard(now,
			"Apply three label fixes to the task list on the goal page — long question…")}

		job(writeClock).cycle(ctx)

		Expect(store.bound).To(HaveKeyWithValue(ItemID("card-1"), "question-1"))
	})

	It("does not bind when the record cannot date the open question", func() {
		record := choiceRecord("question-1", "Apply three label fixes?")
		record.Question.OpenedAt = nil
		writeRecord(record)
		store.board = Items{parkCard(now, "Apply three label fixes?")}

		job(writeClock).cycle(ctx)

		Expect(store.bound).To(BeEmpty())
	})

	It("does not bind a held card the session-ended wait took in the same pass", func() {
		record := choiceRecord("question-1", "Apply three label fixes?")
		writeRecord(record)
		answeredAt := now
		endedAt := now
		card := parkCard(now, "Apply three label fixes?")
		card.AnsweredAt = &answeredAt
		card.SessionEndedAt = &endedAt
		card.QuestionID = ""
		store.board = Items{card}

		endedJob := &questionReconcileJob{
			store:     store,
			records:   records,
			projector: NewSessionRecordProjector(writeClock, window),
			clock:     writeClock,
			interval:  QuestionReconcileDefaultInterval,
			grace:     window,
			liveness:  &sessionEndedLiveness{}, // session gone
		}
		endedJob.cycle(ctx)

		Expect(store.sessionEndedHeld).To(HaveKey(ItemID("card-1")),
			"the ended wait took the card")
		Expect(store.bound).To(BeEmpty(),
			"a card the ended wait took must not be bound afterwards in the same pass")
	})
})

// tempRecordDir makes a throwaway directory for one record store. Ginkgo specs
// have no *testing.T, so t.TempDir is not available here.
func tempRecordDir() string {
	dir, err := os.MkdirTemp("", "session-record-*")
	Expect(err).To(BeNil())
	DeferCleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
