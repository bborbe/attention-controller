// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// SC10: a stale attempt cannot touch a fresh answer. The shipped mechanism keys
// every answer-bound write to the answer's `answered_at` (RecordAttemptForAnswer
// + attemptGuard) rather than to a separate attempt id — this spec pins the
// safety that buys: a late confirmation from the FIRST answer is refused after
// the card is reopened and re-answered, and the second answer survives untouched.
//
// The existing "refuses a receipt bound to an answer the card no longer carries"
// (answer-reopen_test.go) covers the late receipt arriving BEFORE a second
// answer; this file covers the order AFTER one, and asserts the fresh answer.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("a stale attempt cannot touch a fresh answer (SC10)", func() {
	var ctx context.Context
	var store pkg.AttentionStore

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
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

	pushPermission := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        dedupKey,
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	It(
		"refuses a late receipt for the FIRST answer after a second answer arrives, and the second survives",
		func() {
			item := pushPermission("gate-sc10-reanswer")
			_, err := store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			first, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(first.AnsweredAt).NotTo(BeNil())
			firstAnsweredAt := first.AnsweredAt

			// The first attempt is still in flight; the bound expires and the card
			// returns to the answerable set.
			_, err = store.ReopenAfterFailedDelivery(
				ctx, item.ItemID, "attempt-1", "delivery bound exceeded", firstAnsweredAt,
			)
			Expect(err).To(BeNil())

			// A fresh answer arrives.
			_, err = store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.DenyDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			fresh, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(fresh.Decision).To(Equal(pkg.DenyDecision))
			Expect(fresh.AnsweredAt).NotTo(BeNil())
			secondAnsweredAt := fresh.AnsweredAt
			Expect(
				secondAnsweredAt.Time().Equal(firstAnsweredAt.Time()),
			).To(BeFalse(), "a re-answer must carry a new answered_at")

			// The FIRST attempt's late confirmation lands, bound to the first answer.
			_, err = store.RecordAttemptForAnswer(
				ctx, item.ItemID, "approve-run:client", pkg.DeliveredOutcome, "", "",
				firstAnsweredAt,
			)
			Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))

			// The second answer survives untouched: same answer, same time, no
			// delivery marker inherited from the stale attempt.
			after, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(after.AnsweredAt).To(Equal(secondAnsweredAt))
			Expect(after.Decision).To(Equal(pkg.DenyDecision))
			Expect(after.AnswerDelivery).To(BeEmpty())
		},
	)

	It(
		"refuses a late receipt for the FIRST answer after the reopen, before any second answer",
		func() {
			item := pushPermission("gate-sc10-preanswer")
			_, err := store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			first, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			firstAnsweredAt := first.AnsweredAt

			_, err = store.ReopenAfterFailedDelivery(
				ctx, item.ItemID, "attempt-1", "delivery bound exceeded", firstAnsweredAt,
			)
			Expect(err).To(BeNil())

			// Late confirmation bound to the cleared answer.
			_, err = store.RecordAttemptForAnswer(
				ctx, item.ItemID, "approve-run:client", pkg.DeliveredOutcome, "", "",
				firstAnsweredAt,
			)
			Expect(err).To(MatchError(pkg.ErrAnswerSuperseded))

			// The card is still open and answerable, not settled by the stale receipt.
			after, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(after.State).To(Equal(pkg.OpenState))
			Expect(after.AnsweredAt).To(BeNil())
		},
	)
})
