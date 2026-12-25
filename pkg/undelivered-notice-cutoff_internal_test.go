// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// These specs pin what an upgrade may close without telling the operator — only
// a card whose session was already gone when this version first ran — and what
// the grouped notice does when it is flagged, hidden, or loses a reopened card.

import (
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// expectFullWait asserts a wait that started at start: open, then the kept stage
// at 30 minutes, then one delivery when the session returns.
func (w *floodWorld) expectFullWait(item Item, start time.Duration) {
	got := w.get(item.ItemID)
	ExpectWithOffset(1, got.State).To(Equal(OpenState), "the answer is kept, not lost")
	ExpectWithOffset(1, got.SessionEndedAt).NotTo(BeNil())
	ExpectWithOffset(1, got.SessionEndedAt.Time()).To(BeTemporally("==", w.at(start).Time()))

	w.pass(start + 29*time.Minute)
	ExpectWithOffset(1, w.notices()).To(BeEmpty())
	w.pass(start + 30*time.Minute)
	ExpectWithOffset(1, w.notice().Payload.String()).To(ContainSubstring("Answer kept"))
	w.expectDeliveredOnReturn(item)
}

// expectDeliveredOnReturn asserts that the returning session still takes the
// answer once, which closes the notice.
func (w *floodWorld) expectDeliveredOnReturn(item Item) {
	w.live[string(item.ProducerID)] = true
	w.consume(item)
	got := w.get(item.ItemID)
	ExpectWithOffset(2, got.State).To(Equal(AnsweredState))
	ExpectWithOffset(2, got.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
	ExpectWithOffset(2, w.notices()).To(BeEmpty())
}

var _ = Describe("kept-answer flood R1 backlog snapshot", func() {
	var w *floodWorld

	BeforeEach(func() { w = newFloodWorld() })

	It("gives an old answer a full wait when its session outlived the cutoff", func() {
		w.live[floodSession(1)] = true
		item := w.question(-48*time.Hour, floodSession(1))
		w.pass(0)
		w.pass(72*time.Hour - time.Minute)

		delete(w.live, floodSession(1))
		w.pass(72 * time.Hour)

		w.expectFullWait(item, 72*time.Hour)
	})

	It("starts at the SessionEnd record even when the ledger holds an old turn end", func() {
		w.live[floodSession(1)] = true
		item := w.question(-48*time.Hour, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(-47 * time.Hour)
		w.pass(0)

		delete(w.live, floodSession(1))
		w.set(time.Hour)
		ended := w.at(time.Hour)
		_, err := w.store.MarkSessionEnded(w.ctx, item.ItemID, &ended)
		Expect(err).To(BeNil())
		w.pass(time.Hour + time.Minute)

		w.expectFullWait(item, time.Hour)
	})

	It("does not shorten the wait to the last turn end of a session that idled", func() {
		w.pass(-time.Minute)
		w.live[floodSession(1)] = true
		item := w.question(0, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(10 * time.Minute)
		w.pass(20*time.Hour - time.Minute)

		delete(w.live, floodSession(1))
		w.pass(20 * time.Hour)

		w.expectFullWait(item, 20*time.Hour)
	})

	It("records nothing while the session registry is unreadable", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.set(0)
		unknown := NewAttentionStore(
			w.db, NewItemIDGenerator(),
			NewSessionLivenessCheckerWithClock(
				filepath.Join(GinkgoT().TempDir(), "absent"), w.clock,
			),
			w.clock, libtime.Duration(15*time.Minute),
		)
		_, err := unknown.PrepareUndeliveredNotices(w.ctx)
		Expect(err).To(BeNil())

		w.start()
		w.pass(time.Minute)

		w.expectFullWait(item, time.Minute)
	})

	It("no longer counts a recorded card whose session returned since", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(-time.Hour)
		w.pass(0)
		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		for _, notice := range w.notices() {
			_, err := w.store.Close(w.ctx, notice.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())
		}

		w.live[floodSession(1)] = true
		w.pass(time.Hour)
		delete(w.live, floodSession(1))
		w.pass(2 * time.Hour)

		w.expectFullWait(item, 2*time.Hour)
	})

	It("sees a return that comes right after the snapshot", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.set(0)
		_, err := w.store.PrepareUndeliveredNotices(w.ctx)
		Expect(err).To(BeNil())

		w.live[floodSession(1)] = true
		w.pass(time.Minute)
		delete(w.live, floodSession(1))
		w.pass(time.Hour)

		w.expectFullWait(item, time.Hour)
	})

	It("treats nothing as backlog before the snapshot, and does not block it", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.set(-time.Minute)
		early, err := w.store.ReconcileSessionEndedHeld(
			w.ctx, item.ItemID, QuestionSessionEndedCloseReason, item.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(early.State).To(Equal(OpenState))

		w.pass(0)

		w.expectLost(item.ItemID)
		Expect(w.notices()).To(BeEmpty())
	})

	It("gives a new answer on a recorded card its own wait", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(-time.Hour)
		w.pass(0)
		_, err := w.store.ReopenAfterFailedDelivery(
			w.ctx, item.ItemID, "attempt-1", "session gone", item.AnsweredAt,
		)
		Expect(err).To(BeNil())
		w.set(time.Hour)
		_, err = w.store.Answer(
			w.ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "left"}, nil, nil,
		)
		Expect(err).To(BeNil())

		w.pass(2 * time.Hour)

		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))
	})
})

var _ = Describe("kept-answer flood R3 a group the operator set aside", func() {
	var (
		w     *floodWorld
		items Items
		group Item
	)

	BeforeEach(func() {
		w = newFloodWorld()
		w.pass(-time.Minute)
		items = Items{w.question(0, floodSession(1)), w.question(0, floodSession(2))}
		w.pass(time.Minute)
		w.pass(31 * time.Minute)
		group = w.notice()
	})

	flag := func() {
		_, err := w.store.Flag(w.ctx, group.ItemID, "not for me")
		Expect(err).To(BeNil())
	}
	hide := func() {
		_, err := w.store.Hide(w.ctx, group.ItemID)
		Expect(err).To(BeNil())
	}
	lose := func(item Item) {
		_, err := w.store.CloseUndeliveredQuestionEnded(
			w.ctx, item.ItemID, QuestionClosedCloseReason, item.AnsweredAt,
		)
		Expect(err).To(BeNil())
	}
	// expectReplaced asserts the set-aside group is closed with its record and a
	// new, untouched group holds only the given card.
	expectReplaced := func(itemID ItemID) {
		old := w.get(group.ItemID)
		ExpectWithOffset(1, old.State).To(Equal(ClosedState))
		ExpectWithOffset(1, old.FlaggedAt != nil || old.HiddenAt != nil).To(BeTrue())
		fresh := w.notice()
		ExpectWithOffset(1, fresh.ItemID).NotTo(Equal(group.ItemID))
		ExpectWithOffset(1, fresh.FlaggedAt).To(BeNil())
		ExpectWithOffset(1, fresh.HiddenAt).To(BeNil())
		ExpectWithOffset(1, fresh.UndeliveredMembers).To(HaveLen(1))
		ExpectWithOffset(1, fresh.UndeliveredMembers.Index(itemID)).To(Equal(0))
	}

	DescribeTable("opens a new group for a new loss",
		func(setAside *func()) {
			(*setAside)()
			w.live[floodSession(3)] = true
			item := w.question(40*time.Minute, floodSession(3))
			lose(item)
			expectReplaced(item.ItemID)
		},
		Entry("flagged", &flag),
		Entry("hidden", &hide),
	)

	DescribeTable("opens a new group when a kept member is lost",
		func(setAside *func()) {
			(*setAside)()
			w.set(40 * time.Minute)
			lose(items[0])
			expectReplaced(items[0].ItemID)
		},
		Entry("flagged", &flag),
		Entry("hidden", &hide),
	)

	DescribeTable("stays on the group for a delivery",
		func(setAside *func()) {
			(*setAside)()
			w.consume(items[0])

			Expect(w.notice().ItemID).To(Equal(group.ItemID))
			Expect(w.notice().UndeliveredMembers).To(HaveLen(1))
			Expect(w.notice().UndeliveredMembers.Index(items[1].ItemID)).To(Equal(0))
		},
		Entry("flagged", &flag),
		Entry("hidden", &hide),
	)

	It("does not raise a dismissed card's loss on a new group", func() {
		_, err := w.store.Hide(w.ctx, items[0].ItemID)
		Expect(err).To(BeNil())
		flag()

		lose(items[0])

		notice := w.notice()
		Expect(notice.ItemID).To(Equal(group.ItemID))
		Expect(notice.Payload.String()).To(ContainSubstring("1 kept, 1 lost"))
	})
})

var _ = Describe("kept-answer flood R4 a reopened card", func() {
	It("leaves the group, and rejoins it when it is answered and kept again", func() {
		w := newFloodWorld()
		w.pass(-time.Minute)
		items := Items{w.question(0, floodSession(1)), w.question(0, floodSession(2))}
		w.pass(time.Minute)
		w.pass(31 * time.Minute)
		Expect(w.notice().UndeliveredMembers).To(HaveLen(2))

		_, err := w.store.ReopenAfterFailedDelivery(
			w.ctx, items[0].ItemID, "attempt-1", "session gone", items[0].AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(w.get(items[0].ItemID).AnswerDelivery).To(Equal(FailedReturnedAnswerDelivery))
		Expect(w.notice().UndeliveredMembers).To(HaveLen(1))
		Expect(w.notice().UndeliveredMembers.Index(items[0].ItemID)).To(Equal(-1))

		w.set(40 * time.Minute)
		_, err = w.store.Answer(
			w.ctx, items[0].ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "left"}, nil, nil,
		)
		Expect(err).To(BeNil())
		w.pass(41 * time.Minute)
		Expect(w.notice().UndeliveredMembers.Index(items[0].ItemID)).To(BeNumerically(">=", 0))
	})
})
