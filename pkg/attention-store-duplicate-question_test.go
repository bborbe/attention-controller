// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// External specs: one AskUserQuestion can produce two answerable cards — a park
// card and a hook card — carrying the same question id, and answering either one
// must close the other as a duplicate of the delivered answer with no delivery
// attempt recorded for it.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("AttentionStore duplicate question cards", func() {
	const (
		sessionID  = "101f99ec-32e6-4343-89ad-c8b6514d81ad"
		questionID = "a26dfbecb7d5efb0e9c561c234e677fbe9681e6c18651ca49aceaa183bd0bd7b"
	)

	var ctx context.Context
	var store pkg.AttentionStore
	var db libkv.DB

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	pushCard := func(
		dedupKey string,
		producerKind pkg.ProducerKind,
		questionID string,
	) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    producerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  pkg.PickInterruptClass,
			Risk:            pkg.DecisionRisk,
			Payload:         "Apply three label fixes?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "Apply all"},
				{Label: "Leave unchanged"},
			},
			AskTool:    pkg.AskUserQuestionTool,
			QuestionID: questionID,
		})
		Expect(err).To(BeNil())
		return item
	}

	answer := func(itemID pkg.ItemID) *pkg.Item {
		answered, err := store.Answer(
			ctx,
			itemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Apply all"},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		return answered
	}

	// SC1: answering the first card closes the second as a duplicate of the
	// delivered answer, with zero delivery attempts recorded for the second.
	It("closes the hook card as a duplicate when the park card is answered first", func() {
		park := pushCard("park:101f99ec", pkg.CronProducerKind, questionID)
		hook := pushCard("a26dfbecb7d5efb0", pkg.SessionProducerKind, questionID)

		answered := answer(park.ItemID)
		Expect(answered.State).To(Equal(pkg.OpenState),
			"the answered card stays held for delivery")

		closed, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		Expect(closed.ClosedAt).NotTo(BeNil())

		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		_, hasAttempt := attempts[hook.ItemID]
		Expect(hasAttempt).To(BeFalse(),
			"no delivery attempt may be recorded for the duplicate card")
	})

	// SC2: the same holds when the second card is answered first.
	It("closes the park card as a duplicate when the hook card is answered first", func() {
		park := pushCard("park:101f99ec", pkg.CronProducerKind, questionID)
		hook := pushCard("a26dfbecb7d5efb0", pkg.SessionProducerKind, questionID)

		answered := answer(hook.ItemID)
		Expect(answered.State).To(Equal(pkg.OpenState))

		closed, err := store.Get(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		Expect(closed.ClosedAt).NotTo(BeNil())

		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		_, hasAttempt := attempts[park.ItemID]
		Expect(hasAttempt).To(BeFalse(),
			"no delivery attempt may be recorded for the duplicate card")
	})

	It("leaves a card with a different question id open", func() {
		first := pushCard("park:101f99ec", pkg.CronProducerKind, questionID)
		other := pushCard("another-question", pkg.SessionProducerKind, "another-question-id")

		answer(first.ItemID)

		stored, err := store.Get(ctx, other.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
		Expect(stored.CloseReason).To(BeEmpty())
	})

	It("leaves a card with no question id open", func() {
		first := pushCard("park:101f99ec", pkg.CronProducerKind, questionID)
		other := pushCard("no-question-id", pkg.SessionProducerKind, "")

		answer(first.ItemID)

		stored, err := store.Get(ctx, other.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
	})

	It("closes every other open card carrying the same question id", func() {
		first := pushCard("park:101f99ec", pkg.CronProducerKind, questionID)
		second := pushCard("twin-a", pkg.SessionProducerKind, questionID)
		third := pushCard("twin-b", pkg.SessionProducerKind, questionID)

		answer(first.ItemID)

		for _, id := range []pkg.ItemID{second.ItemID, third.ItemID} {
			stored, err := store.Get(ctx, id)
			Expect(err).To(BeNil())
			Expect(stored.State).To(Equal(pkg.ClosedState))
			Expect(stored.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		}
	})

	It("refuses a second answer on the closed duplicate", func() {
		park := pushCard("park:101f99ec", pkg.CronProducerKind, questionID)
		hook := pushCard("a26dfbecb7d5efb0", pkg.SessionProducerKind, questionID)

		answer(park.ItemID)

		_, err := store.Answer(
			ctx,
			hook.ItemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Leave unchanged"},
			nil,
			nil,
		)
		Expect(err).NotTo(BeNil(),
			"the duplicate card is closed, so a second answer never lands or delivers")
	})
})
