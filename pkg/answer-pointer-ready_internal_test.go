// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The capability gate the Stop-hook pointer route reads: a held answer carries
// `pointer_ready: true` only when the pointer may deliver it. An old controller
// leaves the field absent, so the hook stays inert until this half is live.
var _ = Describe("PointerReady", func() {
	answeredAt := libtime.NewCurrentDateTime().Now()

	held := func() Item {
		return Item{
			ItemID:     ItemID("abcdef0123456789abcdef0123456789"),
			ProducerID: ProducerID("11111111-2222-3333-4444-555555555555"),
			State:      OpenState,
			AnsweredAt: &answeredAt,
			AnswerID:   AnswerID("answer-1"),
			Answer:     &Answer{Kind: TextAnswerKind, Value: "Option A"},
			WorkerMode: InteractiveWorkerMode,
		}
	}

	It("is true for a held answer of a tab session", func() {
		Expect(PointerReady(held())).To(BeTrue())
	})

	It("is false when the card is not held (closed or unanswered)", func() {
		closed := held()
		closed.State = ClosedState
		Expect(PointerReady(closed)).To(BeFalse())

		unanswered := held()
		unanswered.AnsweredAt = nil
		Expect(PointerReady(unanswered)).To(BeFalse())

		noGeneration := held()
		noGeneration.AnswerID = ""
		Expect(PointerReady(noGeneration)).To(BeFalse())
	})

	It("is false for a permission card", func() {
		card := held()
		card.AnswerMechanism = PermissionAnswerMechanism
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("is false for a sent_unrecorded answer", func() {
		card := held()
		card.AnswerDelivery = SentUnrecordedAnswerDelivery
		Expect(PointerReady(card)).To(BeFalse(),
			"an ambiguous answer may already be inside the session")
	})

	It("is false for a command-approval card", func() {
		card := held()
		card.DedupKey = DedupKey(CommandApprovalDedupPrefix + "abc")
		card.InterruptClass = ApproveInterruptClass
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("is false for an approved compact card the compact trio owns", func() {
		card := held()
		card.DedupKey = DedupKey(compactApprovalDedupPrefix + "abc")
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("is false for a headless worker", func() {
		card := held()
		card.WorkerMode = HeadlessWorkerMode
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("is false for a hidden answer", func() {
		card := held()
		card.Answer = &Answer{Kind: HiddenAnswerKind}
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("marks every pointer-ready item of a read response", func() {
		other := held()
		other.ItemID = ItemID("11111111111111111111111111111111")
		other.AnswerMechanism = PermissionAnswerMechanism
		items := MarkPointerReady(Items{held(), other})
		Expect(items[0].PointerReady).To(BeTrue())
		Expect(items[1].PointerReady).To(BeFalse())
	})
})

// ⚠️ The production store is the emitting decorator wrapping the notifying
// decorator wrapping the raw store. Both decorators must forward the optional
// AnswerClaimFor read, or the type assertion on the outer store fails and the
// pointer route's at-most-once guard never runs.
var _ = Describe("pointer route through the store decorator chain", func() {
	It("forwards AnswerClaimFor through the notifying and emitting decorators", func() {
		ctx := context.Background()
		clock := libtime.NewCurrentDateTime()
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
		const sessionID = "11111111-2222-3333-4444-555555555555"
		pushed, err := raw.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        DedupKey("decorator-chain-1"),
			InterruptClass:  "pick",
			Payload:         "pick — 1. Option A · 2. Option B",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "Option A", Recommended: true},
				{Label: "Option B"},
			},
		})
		Expect(err).To(BeNil())
		answered, err := raw.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "Option B"}, nil, nil,
		)
		Expect(err).To(BeNil())

		decorated := NewEmittingAttentionStore(
			NewNotifyingAttentionStore(raw, NewAttentionChangeNotifier()), nil, clock,
		)
		job := &attentionWatcherJob{
			store:                 decorated,
			currentDateTimeGetter: clock,
		}
		Expect(job.pointerRouteOwns(ctx, *answered)).To(BeFalse(),
			"an unclaimed, unconsumed answer is the pane arm's to deliver")

		grant, err := raw.ClaimAnswer(ctx, answered.ItemID, answered.AnswerID, sessionID)
		Expect(err).To(BeNil())
		reader, ok := decorated.(answerClaimReader)
		Expect(ok).To(BeTrue(),
			"the production decorator chain must expose AnswerClaimFor")
		claim, err := reader.AnswerClaimFor(ctx, answered.ItemID)
		Expect(err).To(BeNil())
		Expect(claim).NotTo(BeNil())
		Expect(claim.AnswerID).To(Equal(answered.AnswerID))
		Expect(job.pointerRouteOwns(ctx, *answered)).To(BeTrue(),
			"a live claim through the decorator chain owns the answer")

		stale := *answered
		stale.AnswerID = AnswerID("answer-2")
		Expect(job.pointerRouteOwns(ctx, stale)).To(BeFalse(),
			"a claim on an older answer generation does not own a newer one")

		now := clock.Now()
		clock.SetNow(now.Add(libtime.Duration(AnswerClaimLeaseTTL + time.Minute)))
		Expect(job.pointerRouteOwns(ctx, *answered)).To(BeFalse(),
			"an expired claim lease does not own the answer")
		clock.SetNow(now)

		_, err = raw.ConsumeAnswer(ctx, answered.ItemID, answered.AnswerID, grant.Claim.ClaimToken)
		Expect(err).To(BeNil())
		Expect(job.pointerRouteOwns(ctx, *answered)).To(BeTrue(),
			"a consumption receipt for the current answer owns it too")
	})

	It("treats a claim read error as owned (fail closed)", func() {
		ctx := context.Background()
		clock := libtime.NewCurrentDateTime()
		answeredAt := clock.Now()
		item := Item{
			ItemID:     ItemID("abcdef0123456789abcdef0123456789"),
			ProducerID: ProducerID("11111111-2222-3333-4444-555555555555"),
			State:      OpenState,
			AnsweredAt: &answeredAt,
			AnswerID:   AnswerID("answer-1"),
			Answer:     &Answer{Kind: TextAnswerKind, Value: "Option A"},
		}
		job := &attentionWatcherJob{
			store:                 failingClaimStore{AttentionStore: nil},
			currentDateTimeGetter: clock,
		}
		Expect(job.pointerRouteOwns(ctx, item)).To(BeTrue(),
			"an unreadable claim must skip the pane arm, never type the answer")
	})

	It("treats a claim or receipt read error as owned (fail closed)", func() {
		ctx := context.Background()
		clock := libtime.NewCurrentDateTime()
		answeredAt := clock.Now()
		item := Item{
			ItemID:     ItemID("abcdef0123456789abcdef0123456789"),
			ProducerID: ProducerID("11111111-2222-3333-4444-555555555555"),
			State:      OpenState,
			AnsweredAt: &answeredAt,
			AnswerID:   AnswerID("answer-1"),
			Answer:     &Answer{Kind: TextAnswerKind, Value: "Option A"},
		}
		job := &attentionWatcherJob{
			store:                 failingConsumptionStore{AttentionStore: nil},
			currentDateTimeGetter: clock,
		}
		Expect(job.pointerRouteOwns(ctx, item)).To(BeTrue(),
			"an unreadable receipt must skip the pane arm, never type the answer")
	})
})

// failingConsumptionStore fails the consumption read so the fail-closed branch
// of pointerRouteOwns is exercised.
type failingConsumptionStore struct {
	AttentionStore
}

func (f failingConsumptionStore) AnswerConsumptionFor(
	context.Context,
	ItemID,
) (*AnswerConsumption, error) {
	return nil, stderrors.New("consumption read failed")
}

// failingClaimStore returns no receipt and fails the claim read, exercising the
// claim-read-error branch of pointerRouteOwns.
type failingClaimStore struct {
	AttentionStore
}

func (f failingClaimStore) AnswerConsumptionFor(
	context.Context,
	ItemID,
) (*AnswerConsumption, error) {
	return nil, nil
}

func (f failingClaimStore) AnswerClaimFor(
	context.Context,
	ItemID,
) (*AnswerClaim, error) {
	return nil, stderrors.New("claim read failed")
}
