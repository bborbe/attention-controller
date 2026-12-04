// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// ⚠️ Measured 2026-12-04 on the live board: the operator clicked the corner X on
// card 92d1eda6 (a permission card from a headless worker, no pane, its 15-minute
// park long gone) and NOTHING happened. The frontend X was inert for a permission
// card with no live invocation, and the server refused an arm-caused close of an
// open permission card. A card whose park is gone must be closable — dismissing it
// is the operator's only control.

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("closing a permission card whose park is gone", func() {
	var (
		ctx    context.Context
		db     libkv.DB
		store  pkg.AttentionStore
		claims pkg.ClaimStore
		clock  libtime.CurrentDateTime
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
		)
		claims = pkg.NewClaimStore(db, clock)
	})

	pushPermission := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey("dead-gate"),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	It("closes a permission card with no claim at all", func() {
		item := pushPermission()
		closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
	})

	It("closes a permission card whose claim has EXPIRED", func() {
		item := pushPermission()
		_, err := claims.Claim(ctx, pkg.Claim{
			ItemID:       item.ItemID,
			InvocationID: "inv-expired",
			ProducerID:   "session-a",
			StartedAt:    clock.Now(),
			ExpiresAt:    libtime.DateTime(clock.Now().Time().Add(-time.Minute)),
		})
		Expect(err).To(BeNil())

		closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
	})

	It("still refuses an arm-caused close while the claim is LIVE", func() {
		item := pushPermission()
		_, err := claims.Claim(ctx, pkg.Claim{
			ItemID:       item.ItemID,
			InvocationID: "inv-live",
			ProducerID:   "session-a",
			StartedAt:    clock.Now(),
			ExpiresAt:    libtime.DateTime(clock.Now().Time().Add(time.Minute)),
		})
		Expect(err).To(BeNil())

		_, err = store.Close(ctx, item.ItemID, "attention-board", nil)
		Expect(errors.Is(err, pkg.ErrPermissionCloseWithoutDecision)).To(BeTrue())
	})

	It("refuses a NON-operator arm on a claimless permission card", func() {
		item := pushPermission()
		_, err := store.Close(ctx, item.ItemID, "manager", nil)
		Expect(errors.Is(err, pkg.ErrPermissionCloseWithoutDecision)).To(BeTrue())
		// The refusal wrote nothing: the gate is still open and answerable.
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
	})

	It("records the operator dismissal as a marker with a reason", func() {
		item := pushPermission()
		_, err := store.Close(ctx, item.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Carrier).To(Equal("operator:board:dismissed"))
		Expect(report.Status).To(Equal(pkg.FailedStatus))
		Expect(
			report.Reason,
		).NotTo(BeEmpty(), "the dismissal must say why, not read as an ack clear")
	})
})
