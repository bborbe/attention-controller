// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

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

// ⚠️ The board must offer Allow/Deny only where the answer can
// actually reach the prompt: an open `permission` card whose hook invocation is
// live. Without this the page shows a control the server refuses.
var _ = Describe("board can_release", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var claims pkg.ClaimStore

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())

		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		claims = pkg.NewClaimStore(db, libtime.NewCurrentDateTime())
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	pushGate := func(mode pkg.WorkerMode) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "gate-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			RequestID:       "req-1",
			WorkerMode:      mode,
		})
		Expect(err).To(BeNil())
		return item
	}

	// pushHeldGate is a headless permission card whose park has not registered
	// yet: no request id, so the board must offer no decision and say why.
	pushHeldGate := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "gate-held-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			GateHeld:        true,
			QuestionID:      "tu-1",
			WorkerMode:      pkg.HeadlessWorkerMode,
		})
		Expect(err).To(BeNil())
		return item
	}

	claimGate := func(item *pkg.Item) {
		_, err := claims.Claim(ctx, pkg.Claim{
			ItemID:       item.ItemID,
			InvocationID: "abc123",
			ProducerID:   "session-a",
			StartedAt:    libtime.NewCurrentDateTime().Now(),
			ExpiresAt:    libtime.NewCurrentDateTime().Now().Add(libtime.Duration(1e9 * 60)),
		})
		Expect(err).To(BeNil())
	}

	viewWith := func(item *pkg.Item, resolver pkg.ProvenanceResolver) pkg.BoardView {
		board := boardItemsOf(
			ctx,
			store,
			claims,
			resolver,
			pkg.Items{*item},
			false,
			"",
			nil,
			nil,
		)
		Expect(board).To(HaveLen(1))
		return board[0].Board
	}
	viewOf := func(item *pkg.Item) pkg.BoardView {
		return viewWith(item, staticProvenance{})
	}

	It("offers no decision for a held headless card and names why", func() {
		item := pushHeldGate()
		view := viewOf(item)
		Expect(view.CanRelease).To(BeFalse())
		Expect(view.GateHoldReason).To(ContainSubstring("waiting behind another permission prompt"))
	})

	It("offers the decision only while a live invocation holds the card", func() {
		item := pushGate(pkg.InteractiveWorkerMode)
		Expect(viewOf(item).CanRelease).To(BeFalse())
		Expect(viewOf(item).InvocationID).To(BeEmpty())

		claimGate(item)

		view := viewOf(item)
		Expect(view.CanRelease).To(BeTrue())
		Expect(view.InvocationID).To(Equal("abc123"))
	})

	// ⚠️ A headless worker has no pane and no keystroke channel: its wrapper owns
	// its stdin, so a claimless answer is its only route. Rendering "answer in the
	// pane" for it is a dead end — measured 2026-12-04 on card 92d1eda6, a headless
	// permission card with no pane that the board told the operator to answer in a
	// pane that did not exist.
	It("offers the decision for a headless card with no live invocation", func() {
		item := pushGate(pkg.HeadlessWorkerMode)
		view := viewOf(item)
		Expect(view.CanRelease).To(BeTrue())
		Expect(view.InvocationID).To(BeEmpty())
	})

	// ⚠️ A LEGACY card (created before worker_mode existed) with NO resolved pane is
	// a headless prompt: its claimless answer is its only channel, so the board must
	// offer it rather than dead-end the operator (card 92d1eda6's shape).
	It("offers the decision for a legacy card with no resolved pane", func() {
		item := pushGate("")
		view := viewOf(item)
		Expect(view.CanRelease).To(BeTrue())
		Expect(view.InvocationID).To(BeEmpty())
	})

	// ⚠️ The other legacy half: a RECORDED pane means the prompt was raised in a tab
	// session, and with no live invocation only the pane can release it (card
	// 049c338e's shape). Rendering a control here would be the original defect.
	It("offers no decision for a legacy card with a resolved pane", func() {
		item := pushGate("")
		view := viewWith(item, paneProvenance{pane: "693", paneRecorded: true})
		Expect(view.CanRelease).To(BeFalse())
	})

	// ⚠️ A RECORDED but UNROUTABLE pane is still a tab card: the listing proved the
	// pane is not this session's, but a pane was recorded, so only the pane can
	// release the prompt. Keying the narrowing on a RESOLVED pane let this shape
	// regain Allow/Deny while the store admitted the claimless answer — the
	// undelivered-answer defect this change exists to close.
	It("offers no decision for a legacy card with a recorded but unroutable pane", func() {
		item := pushGate("")
		view := viewWith(item, paneProvenance{paneRecorded: true})
		Expect(view.CanRelease).To(BeFalse())
	})

	// ⚠️ A live invocation releases a legacy card's answer whatever pane was
	// recorded: the narrowing is claimless-only, or the board would refuse a
	// decision the hook would actually deliver.
	It("offers the decision for a legacy card with a recorded pane and a live claim", func() {
		item := pushGate("")
		claimGate(item)
		view := viewWith(item, paneProvenance{pane: "693", paneRecorded: true})
		Expect(view.CanRelease).To(BeTrue())
		Expect(view.InvocationID).To(Equal("abc123"))
	})

	It("offers no decision for a held card that already carries a verdict", func() {
		item := pushGate(pkg.InteractiveWorkerMode)
		claimGate(item)

		_, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			pkg.AllowDecision,
			nil,
			nil,
			nil,
			pkg.AnswerRoute{},
		)
		Expect(err).To(BeNil())

		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.AnsweredAt).NotTo(BeNil())
		Expect(viewOf(held).CanRelease).To(BeFalse())
		Expect(viewOf(held).InvocationID).To(BeEmpty())
	})
})

// staticProvenance resolves nothing: these specs assert the claim-derived
// members alone, so provenance is deliberately empty rather than incidental.
type staticProvenance struct{}

func (staticProvenance) Resolve(context.Context, pkg.Items) pkg.Provenances {
	return pkg.Provenances{}
}

// paneProvenance resolves one pane for every item, which is what the legacy-card
// render rule reads. paneRecorded is separate from pane on purpose: a recorded
// pane that did not resolve is still a tab card.
type paneProvenance struct {
	pane         string
	paneRecorded bool
}

func (p paneProvenance) Resolve(_ context.Context, items pkg.Items) pkg.Provenances {
	out := pkg.Provenances{}
	for _, item := range items {
		out[item.ItemID] = pkg.Provenance{
			Pane:         p.pane,
			PaneRecorded: p.paneRecorded,
			Routable:     p.pane != "",
		}
	}
	return out
}
