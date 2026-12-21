// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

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

// A `rule=tier-manager` permission card answered through the supervisor server's
// `mcp__supervisor__answer_permission` ends its question in-memory while the
// server's store write waits out the same 120 s grace window and reposts naming
// the live invocation claim. The question reconciler must therefore not close
// the card `question_closed` inside that window, or the retry lands on a closed
// card and the gate ends `closed` with `answered_at: null`.
var _ = Describe("Manager-tier reconcile grace", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var claims pkg.ClaimStore
	var now libtime.DateTime

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })

		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())

		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)

		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
			managerTierPermissionStoreOptions()...,
		)
		claims = pkg.NewClaimStore(db, clock)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	pushHeldPermission := func(dedupKey string) *pkg.Item {
		askedAt := now
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			AskedAt:         &askedAt,
		})
		Expect(err).To(BeNil())
		_, holdErr := store.RecordAttempt(ctx, item.ItemID, "tier-manager", pkg.HeldOutcome, "")
		Expect(holdErr).To(BeNil())
		return item
	}

	It("defers the question-reconcile close inside the grace window, then closes after it", func() {
		item := pushHeldPermission("reconcile-grace-defer")
		now = libtime.DateTime(now.Time().Add(30 * time.Second))

		_, err := store.CloseWithReason(ctx, item.ItemID, pkg.QuestionClosedCloseReason)
		Expect(errors.Is(err, pkg.ErrManagerTierCloseDeferred)).To(BeTrue())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(got.CloseReason).To(BeEmpty())

		// 121 s after asked_at: the grace window has elapsed and the close lands.
		now = libtime.DateTime(now.Time().Add(91 * time.Second))
		closed, closeErr := store.CloseWithReason(ctx, item.ItemID, pkg.QuestionClosedCloseReason)
		Expect(closeErr).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.QuestionClosedCloseReason))
	})

	It("lands the grace-window answer retry with the live claim after the window", func() {
		item := pushHeldPermission("reconcile-grace-answer")
		claim, claimErr := claims.Claim(ctx, pkg.Claim{
			ItemID:       item.ItemID,
			InvocationID: "inv-1",
			ProducerID:   item.ProducerID,
			ExpectDigest: pkg.PayloadDigest(item.Payload),
			StartedAt:    now,
			ExpiresAt:    libtime.DateTime(now.Time().Add(1040 * time.Second)),
		})
		Expect(claimErr).To(BeNil())

		now = libtime.DateTime(now.Time().Add(30 * time.Second))
		// Inside the grace window an automated arm is refused, and the reconcile
		// close is deferred so the card stays open for the retry.
		_, ansErr := store.Answer(
			ctx, item.ItemID, "supervisor", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(errors.Is(ansErr, pkg.ErrManagerTierAnswerGrace)).To(BeTrue())
		_, closeErr := store.CloseWithReason(ctx, item.ItemID, pkg.QuestionClosedCloseReason)
		Expect(errors.Is(closeErr, pkg.ErrManagerTierCloseDeferred)).To(BeTrue())

		// 121 s after asked_at: the retry naming the live claim is admitted.
		now = libtime.DateTime(now.Time().Add(91 * time.Second))
		answered, retryErr := store.Answer(
			ctx, item.ItemID, "supervisor", claim.Resolver(), pkg.AllowDecision, nil, nil, nil,
		)
		Expect(retryErr).To(BeNil())
		Expect(answered.AnsweredAt).NotTo(BeNil())
		Expect(answered.ResolvedBy).To(Equal("invocation:inv-1"))
	})
})
