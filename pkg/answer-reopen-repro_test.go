// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// This file records the 049c338e705754f4fd0f80d533475cf1 path as the SC6
// reproduction, and pins the half of it that the reopen fix KEEPS.
//
// The live card was a held `permission` card, one `retry` attempt, then an
// ARM-NAMED close 2 m 12 s after the answer. That close is the operator's own
// corner X on a dimmed card, and the 2026-11-21 ruling keeps it: it still closes
// the card and writes the undeliverable marker. The reopen fix does NOT change
// this path — it changes the DELIVERY BOUND, which is a different closer (see
// answer-reopen_test.go and the bound specs in attention-watcher-job_test.go).
//
// ⚠️ So this spec is deliberately still green after the fix, and that is the
// point: it proves the arm-close path was not disturbed while the bound path
// changed. Deleting it would lose the evidence that the two closers are distinct.
//
// The suite setup is repeated rather than shared, for the reason
// attention-store-close_test.go gives: each file's Describe owns its own store.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("A board answer that cannot be delivered (049c338e reproduction)", func() {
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

	It("closes the card and loses the answer, which is the defect", func() {
		// The 049c338e shape: a `permission` gate in a tab session, answered on
		// the board at 18:27:56Z.
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:   pkg.ProducerID("65ead3cf-a6aa-4366-a8fb-f5313dae89ea"),
			ProducerKind: pkg.SessionProducerKind,
			LivenessRef:  pkg.LivenessRef("session:65ead3cf-a6aa-4366-a8fb-f5313dae89ea"),
			DedupKey: pkg.DedupKey(
				"a02a3e7cb6f8fd0066592f7fc2b84695c44cdfb87886b636f003cff4a96d488b",
			),
			InterruptClass:  "approve",
			Payload:         "Bash: git push origin BRO-23088-jira-asset-exporter-alert-window",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())

		// Answered on the board: the store HOLDS the answer (open + answered_at),
		// because the delivery arm has not carried it yet.
		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.State).To(Equal(pkg.OpenState))
		Expect(held.AnsweredAt).NotTo(BeNil())
		Expect(held.Decision).To(Equal(pkg.AllowDecision))

		// One delivery attempt at 18:27:58Z: "pane 693 composer is unknown".
		_, err = store.RecordAttempt(
			ctx, item.ItemID, "watcher:attention-watcher:retrying", pkg.RetriedOutcome, "",
		)
		Expect(err).To(BeNil())

		// An arm-named close 2 m 12 s later (18:30:08Z) — the board's corner X or
		// a supervisor dismiss. `heldCloseAllowed` admits it because it names an arm.
		closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())

		// DEFECT 1: the card is settled as closed, so the answer is abandoned.
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.ClosedAt).NotTo(BeNil())

		// The retry attempt is overwritten with a terminal marker, and its
		// attempted_at becomes the close time rather than the delivery attempt's
		// (measured: 18:30:08.212Z, not 18:27:58Z). An ARM-caused close now carries
		// its own truthful carrier — the operator dismissing the card — not the
		// watcher's "gave up" carrier.
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.FailedStatus))
		Expect(report.Carrier).To(Equal("operator:board:dismissed"))

		// DEFECT 3: the card is absent from the open view, so nothing re-asks and
		// the operator's answer reads as handled.
		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(board).NotTo(ContainElement(HaveField("ItemID", item.ItemID)))
	})
})
