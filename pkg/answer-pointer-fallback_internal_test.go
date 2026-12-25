// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// ⚠️ The pointer fallback close is atomic with the claim and consumption-receipt
// guard: a Stop-hook claim landing between a reconciler read and the close must
// never be closed failed_closed.
var _ = Describe("CloseUndeliveredPointerFallback", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	var (
		ctx    context.Context
		clock  libtime.CurrentDateTime
		store  *attentionStore
		item   *Item
		answer *Item
	)

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = db.Close() })
		raw := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			&sessionEndedLiveness{live: true},
			clock,
			libtime.Duration(15*60*1e9),
		)
		concrete, ok := raw.(*attentionStore)
		Expect(ok).To(BeTrue())
		store = concrete
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        DedupKey("pointer-fallback-1"),
			InterruptClass:  "pick",
			Payload:         "pick — 1. Option A · 2. Option B",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "Option A", Recommended: true},
				{Label: "Option B"},
			},
		})
		Expect(err).To(BeNil())
		item = pushed
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "Option B"}, nil, nil,
		)
		Expect(err).To(BeNil())
		answer = answered
	})

	It("closes the card when no claim and no receipt exist", func() {
		closed, err := store.CloseUndeliveredPointerFallback(
			ctx, item.ItemID, QuestionClosedCloseReason, answer.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(ClosedState))
		Expect(closed.AnswerDelivery).To(Equal(FailedClosedAnswerDelivery))
	})

	It("refuses the close when a live answer claim exists", func() {
		_, err := store.ClaimAnswer(ctx, item.ItemID, answer.AnswerID, sessionID)
		Expect(err).To(BeNil())

		got, err := store.CloseUndeliveredPointerFallback(
			ctx, item.ItemID, QuestionClosedCloseReason, answer.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState),
			"a claimed answer is left to the pointer route")
	})

	It("refuses the close when a consumption receipt exists for the current answer", func() {
		// Write the receipt directly on the still-open held card: a real
		// ConsumeAnswer settles the card, which would make the close a no-op for
		// a different reason (vacuous spec).
		err := store.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			return store.writeConsumption(ctx, tx, AnswerConsumption{
				ItemID:     item.ItemID,
				AnswerID:   answer.AnswerID,
				Carrier:    AnswerConsumedByClaim,
				ConsumedAt: clock.Now(),
			})
		})
		Expect(err).To(BeNil())

		got, err := store.CloseUndeliveredPointerFallback(
			ctx, item.ItemID, QuestionClosedCloseReason, answer.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState),
			"a consumed answer is never closed failed_closed")
	})
})
