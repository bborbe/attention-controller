// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The retract leg closes from the pass's snapshot, so by the time it runs the
// card it selected can already be closed by another closer. This is the induced
// control for that shape: the card is closed BEHIND the snapshot on purpose, and
// the retract is then driven over the stale item id — exactly what happened on
// `park:d8c941d1` on 2026-12-07, where the board arm closed the card at
// 19:22:08 and the retract, 38 s into the pass, logged `transition closed ->
// closed` for a withdrawal that had already succeeded.
var _ = Describe("retractPark over a stale snapshot", func() {
	const (
		managerID = "d8c941d1-1111-4000-8000-000000000001"
		parkKey   = "park:d8c941d1"
	)

	var ctx context.Context
	var store AttentionStore
	var pass *wakePass
	var itemID ItemID

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		pass = &wakePass{
			job: &managerWakeJob{store: store},
			ctx: ctx,
		}
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(managerID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + managerID),
			DedupKey:        DedupKey(parkKey),
			InterruptClass:  "approve",
			Payload:         "worker parked",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		itemID = item.ItemID
	})

	// theBoardArmCloses is the other closer: the operator dismissing the card on
	// the board, which is what won the race on `park:d8c941d1`.
	theBoardArmCloses := func() {
		_, err := store.Close(ctx, itemID, "attention-board", nil)
		Expect(err).To(BeNil())
	}

	It("closes the card and reports it when the card is still open", func() {
		Expect(pass.retractPark(managerID, ManagerRetractRequest{
			ItemID:   itemID,
			DedupKey: DedupKey(parkKey),
		})).To(BeTrue())

		// It really closed it: a second close is now the illegal transition.
		_, err := store.Close(ctx, itemID, "", nil)
		Expect(errors.Is(err, ErrIllegalTransition)).To(BeTrue())
	})

	It("is a clean no-op when another closer got there first", func() {
		theBoardArmCloses()

		Expect(pass.retractPark(managerID, ManagerRetractRequest{
			ItemID:   itemID,
			DedupKey: DedupKey(parkKey),
		})).To(BeFalse())

		// The card is still closed and nothing about it moved.
		_, err := store.Close(ctx, itemID, "", nil)
		Expect(errors.Is(err, ErrIllegalTransition)).To(BeTrue())
	})

	It("reports false with no error from CloseIfOpen on an already-closed card", func() {
		theBoardArmCloses()

		closed, err := store.CloseIfOpen(ctx, itemID)
		Expect(err).To(BeNil())
		Expect(closed).To(BeFalse())
	})

	It("retires a held park card with the wake job's arm once a delivery arm attempted it", func() {
		held, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(managerID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + managerID),
			DedupKey:        DedupKey("park:held0001"),
			InterruptClass:  "approve",
			Payload:         "worker parked",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, held.ItemID, "attention-board", "", "",
			&Answer{Kind: TextAnswerKind, Value: "y"}, nil, nil,
		)
		Expect(err).To(BeNil())

		By("refusing the arm-less close the held card needs an arm for")
		_, err = store.CloseIfOpen(ctx, held.ItemID)
		Expect(errors.Is(err, ErrHeldCardCloseNeedsArm)).To(BeTrue())

		By("refusing the arm-named close until a delivery arm has attempted the answer")
		closed, err := pass.closeParkCard(held.ItemID)
		Expect(err).NotTo(BeNil())
		Expect(errors.Is(err, ErrHeldCardNeverAttempted)).To(BeTrue())
		Expect(closed).To(BeFalse())

		By("retiring it once a delivery arm recorded its attempt")
		_, err = store.RecordAttempt(ctx, held.ItemID, "pane-carrier", ExpiredOutcome, managerID)
		Expect(err).To(BeNil())
		closed, err = pass.closeParkCard(held.ItemID)
		Expect(err).To(BeNil())
		Expect(closed).To(BeTrue())
		got, err := store.Get(ctx, held.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(ClosedState))
	})
})
