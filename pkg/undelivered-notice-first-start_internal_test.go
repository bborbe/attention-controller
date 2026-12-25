// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// These specs pin that the first start decides the upgrade backlog ONCE, from
// proof that the wait was over, and that nothing read later changes it.

import (
	"context"
	"errors"
	"time"

	libkv "github.com/bborbe/kv"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("kept-answer flood T1 one stored backlog decision", func() {
	var w *floodWorld

	BeforeEach(func() { w = newFloodWorld() })

	It("keeps a kept answer when the ledger fails or loses its turn end later", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.ends.ends[floodSession(1)] = w.at(-time.Hour)
		w.pass(0)
		w.pass(time.Minute)
		noticeID := w.notice().ItemID

		w.ends.err = errors.New("ledger unreadable")
		w.pass(2 * time.Minute)
		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		w.ends.err = nil
		w.ends.running[floodSession(1)] = true
		w.pass(3 * time.Minute)

		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		Expect(w.notice().ItemID).To(Equal(noticeID))
		Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))
		w.expectDeliveredOnReturn(item)
	})

	DescribeTable("gives a card its normal wait when the first start cannot date it",
		func(prepare func()) {
			item := w.question(-72*time.Hour, floodSession(1))
			prepare()
			w.pass(0)
			Expect(w.get(item.ItemID).State).To(Equal(OpenState))

			// The ledger speaks again, also to a later start: the decision stands.
			w.ends.err = nil
			delete(w.ends.running, floodSession(1))
			w.ends.ends[floodSession(1)] = w.at(-71 * time.Hour)
			w.start()
			w.pass(time.Minute)

			w.expectFullWait(item, 0)
		},
		Entry("lookup error", func() { w.ends.err = errors.New("ledger unreadable") }),
		Entry("a turn was running", func() { w.ends.running[floodSession(1)] = true }),
		Entry("turn end in the future", func() {
			w.ends.ends[floodSession(1)] = w.at(time.Hour)
		}),
	)

	DescribeTable("neither shortens nor restarts a running wait it cannot date",
		func(prepare func()) {
			item := w.question(-72*time.Hour, floodSession(1))
			ended := w.at(-23 * time.Hour)
			_, err := w.store.MarkSessionEnded(w.ctx, item.ItemID, &ended)
			Expect(err).To(BeNil())
			prepare()

			w.pass(0)
			w.pass(59 * time.Minute)
			got := w.get(item.ItemID)
			Expect(got.State).To(Equal(OpenState))
			Expect(got.SessionEndedAt.Time()).To(BeTemporally("==", ended.Time()))
			Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))

			w.pass(time.Hour)
			w.expectLost(item.ItemID)
			Expect(w.notice().UndeliveredMembers.Count(LostUndeliveredStage)).To(Equal(1))
		},
		Entry("lookup error", func() { w.ends.err = errors.New("ledger unreadable") }),
		Entry("a turn was running", func() { w.ends.running[floodSession(1)] = true }),
		Entry("turn end in the future", func() {
			w.ends.ends[floodSession(1)] = w.at(time.Hour)
		}),
	)

	DescribeTable("counts a card without a usable turn end from its last return",
		func(prepare func()) {
			item := w.question(-72*time.Hour, floodSession(1))
			prepare()
			for _, ended := range []time.Duration{-71 * time.Hour, -time.Hour} {
				w.set(ended)
				at := w.at(ended)
				_, err := w.store.MarkSessionEnded(w.ctx, item.ItemID, &at)
				Expect(err).To(BeNil())
				if ended == -71*time.Hour {
					w.set(-2 * time.Hour)
					_, err = w.store.ClearSessionEnded(w.ctx, item.ItemID)
					Expect(err).To(BeNil())
				}
			}

			w.pass(0)

			got := w.get(item.ItemID)
			Expect(got.State).To(Equal(OpenState))
			Expect(got.SessionEndedAt.Time()).To(BeTemporally("==", w.at(-time.Hour).Time()))
			Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))
			w.expectDeliveredOnReturn(item)
		},
		Entry("no ledger row", func() {}),
		Entry("turn end before the return", func() {
			w.ends.ends[floodSession(1)] = w.at(-71 * time.Hour)
		}),
	)

	DescribeTable("gives a young card a full wait after a return across a restart",
		func(prepare func()) {
			item := w.question(-3*time.Hour, floodSession(1))
			prepare()
			w.set(0)
			_, err := w.store.PrepareUndeliveredNotices(w.ctx)
			Expect(err).To(BeNil())
			w.start()

			w.live[floodSession(1)] = true
			w.pass(time.Hour)
			w.pass(40*time.Hour - time.Minute)
			delete(w.live, floodSession(1))
			w.pass(40 * time.Hour)

			w.expectFullWait(item, 40*time.Hour)
		},
		Entry("old turn end", func() { w.ends.ends[floodSession(1)] = w.at(-2 * time.Hour) }),
		Entry("no ledger row", func() {}),
	)

	It("does not close a new answer on a card it listed as backlog", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.set(0)
		_, err := w.store.PrepareUndeliveredNotices(w.ctx)
		Expect(err).To(BeNil())
		_, err = w.store.ReopenAfterFailedDelivery(
			w.ctx, item.ItemID, "attempt-1", "session gone", item.AnsweredAt,
		)
		Expect(err).To(BeNil())
		w.set(time.Minute)
		_, err = w.store.Answer(
			w.ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "left"}, nil, nil,
		)
		Expect(err).To(BeNil())

		w.pass(time.Hour)

		Expect(w.get(item.ItemID).State).To(Equal(OpenState))
		Expect(w.notice().Payload.String()).To(ContainSubstring("Answer kept"))
	})

	It("still closes a backlog card quietly after a restart before the first pass", func() {
		item := w.question(-72*time.Hour, floodSession(1))
		w.set(0)
		_, err := w.store.PrepareUndeliveredNotices(w.ctx)
		Expect(err).To(BeNil())

		w.start()
		w.pass(time.Minute)

		w.expectLost(item.ItemID)
		Expect(w.notices()).To(BeEmpty())
	})
})

var _ = Describe("kept-answer flood T4 a per-item notice the operator set aside", func() {
	var w *floodWorld

	BeforeEach(func() { w = newFloodWorld() })

	setAside := map[string]func(ItemID) error{
		"flagged": func(id ItemID) error {
			_, err := w.store.Flag(w.ctx, id, "not for me")
			return err
		},
		"hidden": func(id ItemID) error {
			_, err := w.store.Hide(w.ctx, id)
			return err
		},
	}

	DescribeTable("retires it without bringing its card back, until that card is lost",
		func(how string) {
			ended := w.at(-2 * time.Hour)
			aside := w.question(-3*time.Hour, floodSession(1))
			other := w.question(-3*time.Hour, floodSession(2))
			cards := Items{aside, other}
			notices := make(Items, 0, len(cards))
			for _, item := range cards {
				w.set(-2 * time.Hour)
				_, err := w.store.MarkSessionEnded(w.ctx, item.ItemID, &ended)
				Expect(err).To(BeNil())
				w.stampKeptNotice(-time.Hour, item.ItemID)
				notices = append(notices, w.legacyNotice(-time.Hour, item))
			}
			Expect(setAside[how](notices[0].ItemID)).To(Succeed())

			w.pass(0)
			w.pass(time.Minute)

			old := w.get(notices[0].ItemID)
			Expect(old.State).To(Equal(ClosedState))
			Expect(old.CloseReason).To(Equal(NoticeGroupedCloseReason))
			Expect(old.FlaggedAt != nil || old.HiddenAt != nil).To(BeTrue(), "its record stays")
			Expect(w.notice().UndeliveredMembers).To(HaveLen(1))
			Expect(w.notice().UndeliveredMembers.Index(other.ItemID)).To(Equal(0))
			Expect(w.get(aside.ItemID).State).To(Equal(OpenState), "the answer stays deliverable")

			w.pass(22 * time.Hour)
			Expect(w.get(aside.ItemID).State).To(Equal(ClosedState))
			Expect(w.notice().Payload.String()).To(ContainSubstring("0 kept, 2 lost"))
		},
		Entry("flagged", "flagged"),
		Entry("hidden", "hidden"),
	)

	DescribeTable("does not bring back a loss that was already set aside",
		func(how string) {
			w.live[floodSession(1)] = true
			lost := w.question(-3*time.Hour, floodSession(1))
			_, err := w.store.CloseUndeliveredQuestionEnded(
				w.ctx, lost.ItemID, QuestionClosedCloseReason, lost.AnsweredAt,
			)
			Expect(err).To(BeNil())
			// The earlier version reported it on a notice of its own instead.
			_, err = w.store.Close(w.ctx, w.notice().ItemID, "attention-board", nil)
			Expect(err).To(BeNil())
			Expect(setAside[how](w.legacyNotice(-time.Hour, lost).ItemID)).To(Succeed())

			w.pass(0)

			Expect(w.notices()).To(BeEmpty())
		},
		Entry("flagged", "flagged"),
		Entry("hidden", "hidden"),
	)
})

// stampKeptNotice records on the card that its kept stage was raised, as the
// version that raised the per-item notice did.
func (w *floodWorld) stampKeptNotice(offset time.Duration, itemID ItemID) {
	store, ok := w.store.(*attentionStore)
	Expect(ok).To(BeTrue())
	Expect(store.db.Update(w.ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := store.store.Get(ctx, tx, itemID.String())
		if err != nil {
			return err
		}
		raised := w.at(offset)
		item.KeptAnswerNoticeAt = &raised
		return store.putItem(ctx, tx, *item)
	})).To(Succeed())
}
