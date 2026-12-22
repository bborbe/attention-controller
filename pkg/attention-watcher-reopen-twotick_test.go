// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// Two-tick specs on a REAL store. The static-mock specs in
// attention-watcher-job_test.go feed one report per tick, so they cannot see the
// marker's WRITE reach the next tick's READ — which is exactly the #399 defect:
// `markUndeliverableIfOverdue` rewrote a refuse/held card's carrier to
// `undeliverable`, and the next tick then reopened it. These drive the real
// store so the second tick reads what the first tick wrote.

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("reopen across two ticks on a real store", func() {
	var (
		ctx     context.Context
		store   pkg.AttentionStore
		carrier *recordingCarrier
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		carrier = &recordingCarrier{}
	})

	// heldCard pushes a permission card and answers it on the board, leaving it
	// HELD (open + answered_at) — the shape the bound acts on.
	heldCard := func(dedup string) *pkg.Item {
		const sessionID = "5537e816-a008-4c6a-896e-fb2b3a8d11ea"
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			DedupKey:        pkg.DedupKey(dedup),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).NotTo(BeNil())
		return got
	}

	jobAt := func(clock libtime.CurrentDateTimeGetter) pkg.AttentionWatcherJob {
		return pkg.NewAttentionWatcherJob(
			store, carrier, &fakeHeadlessDeliverer{}, time.Hour, clock,
		)
	}

	pastBound := func(item *pkg.Item) libtime.CurrentDateTimeGetter {
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.DateTime(
			item.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
		))
		return clock
	}

	// ⚠️ THE #399 DEFECT. A refused verdict is a verdict on the answer, not a
	// delivery failure. The bound must not mark it, or the next tick reads
	// failed+undeliverable and reopens a card the wrapper will refuse again.
	It("does not reopen a refused verdict across two ticks", func() {
		item := heldCard("refuse-gate")
		// A refuse writes a `failed` record under the PLAIN carrier. Pre-record it
		// rather than scripting a pane verdict: #391 routes a permission card's
		// delivery through the headless arm, so the report — not the pane carrier's
		// verdict — is what the bound reads.
		_, err := store.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			pkg.AttentionWatcherCarrier,
			pkg.FailedOutcome,
			"delivery refused: pane reported a failure",
			"",
		)
		Expect(err).To(BeNil())
		job := jobAt(pastBound(item))

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		afterOne, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(afterOne.AnswerDelivery).To(BeEmpty(), "a refuse must not reopen on tick 1")
		refuseReport, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(refuseReport.Carrier).To(Equal(pkg.AttentionWatcherCarrier),
			"the bound must not relabel a refuse with the undeliverable carrier")

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		afterTwo, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(afterTwo.AnswerDelivery).To(BeEmpty(),
			"the bound marker must not turn a refuse into a reopen on tick 2")
	})

	// A deliberate hold is not a delivery failure either.
	It("does not reopen a held report across two ticks", func() {
		item := heldCard("held-gate")
		_, err := store.RecordAttempt(
			ctx, item.ItemID, pkg.AttentionWatcherCarrier, pkg.HeldOutcome, "",
		)
		Expect(err).To(BeNil())
		job := jobAt(pastBound(item))
		carrier.verdict = pkg.DeliveryRetry

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		afterOne, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(afterOne.AnswerDelivery).To(BeEmpty(), "a held report must not reopen on tick 1")

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		afterTwo, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(afterTwo.AnswerDelivery).To(BeEmpty(),
			"the bound marker must not turn a held report into a reopen on tick 2")
	})

	// A retrying answer is a recoverable blocker: past the bound it keeps the
	// active answer instead of reopening the card.
	It("keeps the active answer for a retrying answer past the bound", func() {
		item := heldCard("retry-gate")
		job := jobAt(pastBound(item))
		carrier.verdict = pkg.DeliveryRetry

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(got.AnsweredAt).NotTo(BeNil(), "the active answer is kept past the bound")
		Expect(got.Decision).To(Equal(pkg.AllowDecision))
		Expect(got.FailedAnswer).To(BeNil())
	})
})
