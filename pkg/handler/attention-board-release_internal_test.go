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

// ⚠️ Must-Fix 5. The board must offer Allow/Deny only where the answer can
// actually reach the prompt: an open `permission` card whose hook invocation is
// live. Without this the page shows a control the server refuses, which is the
// defect SC2 names.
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

	pushGate := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "gate-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	viewOf := func(item *pkg.Item) pkg.BoardView {
		board := boardItemsOf(
			ctx,
			store,
			claims,
			staticProvenance{},
			pkg.Items{*item},
			false,
			"",
		)
		Expect(board).To(HaveLen(1))
		return board[0].Board
	}

	It("offers the decision only while a live invocation holds the card", func() {
		item := pushGate()
		Expect(viewOf(item).CanRelease).To(BeFalse())
		Expect(viewOf(item).InvocationID).To(BeEmpty())

		_, err := claims.Claim(ctx, pkg.Claim{
			ItemID:       item.ItemID,
			InvocationID: "abc123",
			ProducerID:   "session-a",
			StartedAt:    libtime.NewCurrentDateTime().Now(),
			ExpiresAt:    libtime.NewCurrentDateTime().Now().Add(libtime.Duration(1e9 * 60)),
		})
		Expect(err).To(BeNil())

		view := viewOf(item)
		Expect(view.CanRelease).To(BeTrue())
		Expect(view.InvocationID).To(Equal("abc123"))
	})

	It("offers no decision for a held card that already carries a verdict", func() {
		item := pushGate()
		_, err := claims.Claim(ctx, pkg.Claim{
			ItemID:       item.ItemID,
			InvocationID: "abc123",
			ProducerID:   "session-a",
			StartedAt:    libtime.NewCurrentDateTime().Now(),
			ExpiresAt:    libtime.NewCurrentDateTime().Now().Add(libtime.Duration(1e9 * 60)),
		})
		Expect(err).To(BeNil())

		_, err = store.Answer(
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
