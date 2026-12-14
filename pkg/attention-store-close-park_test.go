// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// A manager park card reports a prompt parked in another session's pane. An
// arm-named close (the board's Acknowledge, the corner X, a manager) answers
// nothing and used to retire the card while the pane stayed parked; only the
// wake job's own retract (the empty arm) may close it.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("AttentionStore Close on a manager park card", func() {
	var ctx context.Context
	var store pkg.AttentionStore
	var db libkv.DB

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	push := func(
		dedupKey pkg.DedupKey,
		kind pkg.ProducerKind,
		mechanism pkg.AnswerMechanism,
	) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "4046cac2-0000-0000-0000-000000000000",
			ProducerKind:    kind,
			LivenessRef:     "session:4046cac2-0000-0000-0000-000000000000",
			DedupKey:        dedupKey,
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "parked on a prompt in its own pane",
			AnswerMechanism: mechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	It("refuses the operator's board arm acknowledging an open ack park card", func() {
		item := push("park:4046cac2", pkg.CronProducerKind, pkg.AckAnswerMechanism)

		_, err := store.Close(ctx, item.ItemID, "attention-board", nil)

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, pkg.ErrParkCardCloseWhileParked)).To(BeTrue())
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
		Expect(stored.AnsweredBy).To(BeEmpty())
	})

	It("refuses a manager arm closing an open ack park card", func() {
		item := push("park:4046cac2", pkg.CronProducerKind, pkg.AckAnswerMechanism)

		_, err := store.Close(ctx, item.ItemID, "Fleet Manager", nil)

		Expect(errors.Is(err, pkg.ErrParkCardCloseWhileParked)).To(BeTrue())
	})

	It("lets the wake job's retract (no arm) close the park card", func() {
		item := push("park:4046cac2", pkg.CronProducerKind, pkg.AckAnswerMechanism)

		closed, err := store.Close(ctx, item.ItemID, "", nil)

		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
	})

	It("leaves a message park card closable by the board arm", func() {
		item := push("park:4046cac2", pkg.CronProducerKind, pkg.MessageAnswerMechanism)

		closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)

		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
	})

	// A question park is a message card that carries the pending question, so it
	// is answerable from the board — and therefore still unclosable by an arm: a
	// close writes a `park:` row that `managerAnswerSuppresses` reads as "this
	// park is answered", silencing a live gate.
	It("refuses a board close on a question park card", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "4046cac2-0000-0000-0000-000000000000",
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     "session:4046cac2-0000-0000-0000-000000000000",
			DedupKey:        "park:4046cac2",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "goal manager: this session is parked on a question.",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
			Options:         pkg.AnswerOptions{{Label: "Hook"}, {Label: "Card text"}},
		})
		Expect(err).To(BeNil())

		_, err = store.Close(ctx, item.ItemID, "attention-board", nil)

		Expect(errors.Is(err, pkg.ErrParkCardCloseWhileParked)).To(BeTrue())
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
	})

	It("leaves a session's own ack card with a park: key closable", func() {
		item := push("park:4046cac2", pkg.SessionProducerKind, pkg.AckAnswerMechanism)

		closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)

		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
	})
})
