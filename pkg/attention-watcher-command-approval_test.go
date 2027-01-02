// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// The hold bound and command-approval cards on a REAL store. A command-approval
// card's answer is consumed by the approve-run helper or its executor, never
// delivered by a watcher arm, so no delivery attempt is recorded against it.
// The bound must not read that silence as a failed delivery: a declined card
// would reopen forever, and an approved card would lose the operator's answer.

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

var _ = Describe("command-approval cards and the hold bound", func() {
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

	// sessionID is the asking session the approve-run helper names as the card's
	// producer — a real session UUID, so the answered card is HELD.
	const sessionID = "11111111-2222-3333-4444-555555555555"

	// commandApprovalCard pushes an approve-run card and answers it, leaving it
	// HELD (open + answered_at) — the shape the bound acts on.
	commandApprovalCard := func(answer *pkg.Answer) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:" + sessionID),
			DedupKey:        pkg.DedupKey(pkg.CommandApprovalDedupPrefix + "watcher-test"),
			InterruptClass:  pkg.ApproveInterruptClass,
			Risk:            pkg.ElevatedRisk,
			Payload:         pkg.Payload("```\necho hi\n```\n\ncwd: `/tmp`"),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: pkg.CommandApprovalApproveLabel, Recommended: true},
				{Label: "no"},
			},
		})
		Expect(err).To(BeNil())
		automation := false
		_, err = store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			answer,
			nil,
			&pkg.AnsweredClient{
				UserAgent:  "board",
				RemoteAddr: "127.0.0.1",
				Automation: &automation,
			},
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

	It("settles a declined command-approval card instead of reopening it", func() {
		item := commandApprovalCard(&pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: "no",
		})
		job := jobAt(pastBound(item))

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		after, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(after.State).To(Equal(pkg.AnsweredState),
			"a declined answer is terminal: nothing runs, so the card settles")
		Expect(after.AnsweredAt).NotTo(BeNil(), "the declined answer must not be cleared")
		Expect(after.AnswerDelivery).To(BeEmpty(),
			"a declined command-approval card was not delivered into a session")
		Expect(carrier.calls).To(BeEmpty(),
			"a command-approval card must never be delivered into a pane")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(pkg.DeclinedOutcome),
			"the declined outcome must be recorded, not never_attempted")
		Expect(report.Status).To(Equal(pkg.DeclinedStatus))
		Expect(report.Carrier).To(Equal(pkg.CommandApprovalWatcherCarrier))

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		afterTwo, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(afterTwo.State).To(Equal(pkg.AnsweredState))
	})

	It("settles a skipped command-approval card", func() {
		item := commandApprovalCard(&pkg.Answer{Kind: pkg.SkipAnswerKind})
		job := jobAt(pastBound(item))

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		after, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(after.State).To(Equal(pkg.AnsweredState))
		Expect(after.AnsweredAt).NotTo(BeNil())
	})

	It("keeps an approved command-approval card held and never reopens it", func() {
		item := commandApprovalCard(&pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: pkg.CommandApprovalApproveLabel,
		})
		job := jobAt(pastBound(item))

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		after, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(after.State).To(Equal(pkg.OpenState),
			"an approved answer no consumer has recorded yet stays held for the executor")
		Expect(after.AnsweredAt).NotTo(BeNil())
		Expect(after.Answer).NotTo(BeNil())
		Expect(after.Answer.Value).To(Equal(pkg.CommandApprovalApproveLabel))
		Expect(carrier.calls).To(BeEmpty(),
			"a command-approval card must never be delivered into a pane")

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Carrier).NotTo(Equal(pkg.AttentionWatcherUndeliverableCarrier),
			"the bound must not mark a command-approval card undeliverable")
		Expect(report.Status).NotTo(Equal(pkg.FailedStatus))

		// a second tick past the bound still does not reopen it
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		afterTwo, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(afterTwo.State).To(Equal(pkg.OpenState))
		Expect(afterTwo.AnsweredAt).NotTo(BeNil())
	})

	It(
		"does not settle an approved command-approval card on a failed attempt from another carrier",
		func() {
			item := commandApprovalCard(&pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: pkg.CommandApprovalApproveLabel,
			})
			// A legacy watcher-arm failed record (the old pane delivery) is not a
			// consumer outcome: settling on it would clear the card out of the open
			// set before the executor runs the command.
			_, err := store.RecordAttemptWithReason(
				ctx,
				item.ItemID,
				"attention-watcher",
				pkg.FailedOutcome,
				"pane delivery failed",
				sessionID,
			)
			Expect(err).To(BeNil())
			job := jobAt(pastBound(item))

			Expect(job.DeliverOnce(ctx)).To(Succeed())
			after, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(after.State).To(Equal(pkg.OpenState),
				"an attempt no approve-run consumer wrote must not settle the card")
			Expect(after.AnsweredAt).NotTo(BeNil())
		},
	)

	It(
		"keeps an approved command-approval card held while the executor outcome is in flight",
		func() {
			item := commandApprovalCard(&pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: pkg.CommandApprovalApproveLabel,
			})
			_, err := store.RecordAttemptWithReason(
				ctx,
				item.ItemID,
				pkg.CommandApprovalExecutorCarrier,
				pkg.ApprovedOutcome,
				"operator answered run it; queued for the approve-run executor",
				sessionID,
			)
			Expect(err).To(BeNil())
			job := jobAt(pastBound(item))

			Expect(job.DeliverOnce(ctx)).To(Succeed())
			after, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(after.State).To(Equal(pkg.OpenState),
				"an in-flight executor outcome must not settle the card out of the open set")
			Expect(after.AnsweredAt).NotTo(BeNil())
		},
	)

	It("settles an approved command-approval card once the executor records completion", func() {
		item := commandApprovalCard(&pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: pkg.CommandApprovalApproveLabel,
		})
		_, err := store.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			"approve-run:executor",
			pkg.CompletedOutcome,
			"exit code 0",
			sessionID,
		)
		Expect(err).To(BeNil())
		job := jobAt(pastBound(item))

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		after, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(after.State).To(Equal(pkg.AnsweredState))
	})

	It("settles an approved command-approval card the helper recorded as delivered", func() {
		item := commandApprovalCard(&pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: pkg.CommandApprovalApproveLabel,
		})
		_, err := store.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			"approve-run:client",
			pkg.DeliveredOutcome,
			"approved on the board; the command was handed to the executing session",
			sessionID,
		)
		Expect(err).To(BeNil())
		job := jobAt(pastBound(item))

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		after, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(after.State).To(Equal(pkg.AnsweredState))
	})
})
