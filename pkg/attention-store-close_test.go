// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// The Close transition's specs live here rather than in attention-store_test.go
// because that file sits at the repository's 2000-line ceiling. The suite setup
// is repeated rather than shared: each file's Describe owns its own store, and a
// shared fixture would couple their lifecycles.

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

var _ = Describe("AttentionStore Close", func() {
	var ctx context.Context
	var store pkg.AttentionStore
	var db libkv.DB
	var clock libtime.CurrentDateTime

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// boltkv, not memorykv: see attention-store_test.go for why the
		// compare-and-set this suite proves needs the real backend.
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			clock,
			libtime.Duration(15*60*1e9),
			managerTierPermissionStoreOptions()...,
		)
	})

	// liveClaim registers a LIVE claim for the card. A decision-less arm close is
	// refused only while a claim is live; with none (or an expired one) the park
	// is gone and the close is the operator's dismissal.
	liveClaim := func(itemID pkg.ItemID) {
		claims := pkg.NewClaimStore(db, clock)
		_, err := claims.Claim(ctx, pkg.Claim{
			ItemID:       itemID,
			InvocationID: "inv-live",
			ProducerID:   "session-a",
			StartedAt:    clock.Now(),
			ExpiresAt:    libtime.DateTime(clock.Now().Time().Add(time.Minute)),
		})
		Expect(err).To(BeNil())
	}

	// pushRequest is the same builder attention-store_test.go carries; it is
	// repeated here for the reason the setup is.
	pushRequest := func(producerID pkg.ProducerID, dedupKey pkg.DedupKey) pkg.PushRequest {
		return pkg.PushRequest{
			ProducerID:      producerID,
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + producerID.String()),
			DedupKey:        dedupKey,
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		}
	}

	Describe("Close", func() {
		It("applies open -> closed", func() {
			item, err := store.Push(ctx, pushRequest("session-a", "gate-1"))
			Expect(err).To(BeNil())
			closed, err := store.Close(ctx, item.ItemID, "", nil)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
			Expect(closed.ClosedAt).NotTo(BeNil())
		})

		It("applies answered -> closed", func() {
			item, err := store.Push(ctx, pushRequest("session-a", "gate-1"))
			Expect(err).To(BeNil())
			// `attention-board` is an operator arm: this builder pushes an
			// `approve` card, which is operator-tier, so a lower arm would now
			// be refused (see operator-tier_test.go).
			_, err = store.Answer(ctx, item.ItemID, "attention-board", "", "", nil, nil, nil)
			Expect(err).To(BeNil())
			closed, err := store.Close(ctx, item.ItemID, "", nil)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
		})

		It("rejects closed -> closed", func() {
			item, err := store.Push(ctx, pushRequest("session-a", "gate-1"))
			Expect(err).To(BeNil())
			_, err = store.Close(ctx, item.ItemID, "", nil)
			Expect(err).To(BeNil())
			_, err = store.Close(ctx, item.ItemID, "", nil)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, pkg.ErrIllegalTransition)).To(BeTrue())
		})

		// pushPermission pushes a `permission` item: a gate the operator alone may
		// answer. It is a question-shaped declaration with the permission mechanism,
		// exactly as the "returns every pushed item while every producer is live"
		// spec builds one.
		pushPermission := func(dedupKey pkg.DedupKey) *pkg.Item {
			request := pushRequest("session-a", dedupKey)
			request.AnswerMechanism = pkg.PermissionAnswerMechanism
			item, err := store.Push(ctx, request)
			Expect(err).To(BeNil())
			return item
		}

		It("refuses an arm-caused close and leaves the gate open", func() {
			item := pushPermission("gate-permission-1")
			liveClaim(item.ItemID)

			_, err := store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(errors.Is(err, pkg.ErrPermissionCloseWithoutDecision)).To(BeTrue())
			// The two refusals must stay distinguishable: `open -> closed` is a row
			// of the table, so "illegal transition" would name the wrong thing.
			Expect(errors.Is(err, pkg.ErrIllegalTransition)).To(BeFalse())

			// The read-back is the point: a guard that returned an error while the
			// write still landed would be strictly worse than none.
			unchanged, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(unchanged.State).To(Equal(pkg.OpenState))
			Expect(unchanged.ClosedAt).To(BeNil())
			Expect(unchanged.AnsweredAt).To(BeNil())
			Expect(unchanged.AnsweredBy).To(BeEmpty())
			Expect(unchanged.AnsweredClient).To(BeNil())
		})

		It("still answers a permission item that carries a decision", func() {
			item := pushPermission("gate-permission-2")
			liveClaim(item.ItemID)

			_, err := store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(errors.Is(err, pkg.ErrPermissionCloseWithoutDecision)).To(BeTrue())

			// The observable that separates a refusal from a consumption: the gate
			// is still answerable after the refused close.
			answered, err := store.Answer(
				ctx,
				item.ItemID,
				"operator",
				"",
				pkg.DenyDecision,
				nil,
				nil,
				nil,
			)
			Expect(err).To(BeNil())
			Expect(answered.AnsweredAt).NotTo(BeNil())
			Expect(answered.Decision).To(Equal(pkg.DenyDecision))
			settled, err := store.SettleAnswer(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(settled.State).To(Equal(pkg.AnsweredState))
		})

		It("still lets a producer withdraw its own item, which names no arm", func() {
			item := pushPermission("gate-permission-3")

			closed, err := store.Close(ctx, item.ItemID, "", nil)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
			Expect(closed.ClosedAt).NotTo(BeNil())
			Expect(closed.AnsweredBy).To(BeEmpty())
		})

		It("leaves the arm-caused close of a non-permission item untouched", func() {
			request := pushRequest("session-a", "gate-ack-1")
			request.AnswerMechanism = pkg.AckAnswerMechanism
			item, err := store.Push(ctx, request)
			Expect(err).To(BeNil())

			closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
			Expect(closed.AnsweredBy).To(Equal("attention-board"))
			Expect(closed.AnsweredAt).To(BeNil())
		})

		// ⚠️ Added 2026-11-21 with the dimmed-card corner X. A HELD card is
		// `open` + answered_at: the store holds an answer it has not delivered,
		// and the board renders it dimmed. The X closes it, and the close must
		// NOT be treated as an acknowledgement — the arm that answered must
		// survive, and a `permission` card must not be refused as an unanswered
		// gate, because it already carries its decision.
		It("closes a held permission card and keeps the arm that answered", func() {
			item := pushPermission("gate-permission-held")
			_, err := store.Answer(
				ctx,
				item.ItemID,
				"attention-watch-auto",
				"",
				pkg.AllowDecision,
				nil,
				nil,
				nil,
			)
			Expect(err).To(BeNil())

			held, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(held.State).To(Equal(pkg.OpenState))
			Expect(held.AnsweredAt).NotTo(BeNil())
			Expect(held.Decision).To(Equal(pkg.AllowDecision))

			// ⚠️ An attempt FIRST, since 2026-12-13: the corner X may retire a
			// held card only once a delivery arm has looked at the answer. See
			// "refuses an arm-named close before any arm has looked".
			_, err = store.RecordAttempt(
				ctx, item.ItemID, "watcher:attention-watcher:retrying", pkg.RetriedOutcome, "",
			)
			Expect(err).To(BeNil())

			closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
			Expect(closed.AnsweredBy).To(Equal("attention-watch-auto"))
			Expect(closed.Decision).To(Equal(pkg.AllowDecision))
			Expect(closed.AnsweredAt).NotTo(BeNil())
		})

		// ⚠️ Added 2026-12-13 on the operator's ruling. Naming an arm was not
		// enough: the board's corner X names `attention-board`, so it passed
		// HELD_CARD_CLOSE_NEEDS_ARM, retired an answer no arm had ever looked at,
		// and `countLostAnswer` counted it as lost from the trail's absence alone.
		// Measured live: eight such closes since the 2026-12-03 baseline
		// (`attention_lost_answers_total` 46 → 55), the last one being the very
		// card that asked how to take the zero-increment window. The ruling keeps
		// the counter's meaning — such a dismissal IS a real loss — and stops the
		// path instead.
		It("refuses an arm-named close before any arm has looked at the answer", func() {
			item := pushPermission("gate-permission-held-unattempted")
			_, err := store.Answer(
				ctx,
				item.ItemID,
				"attention-watch-auto",
				"",
				pkg.AllowDecision,
				nil,
				nil,
				nil,
			)
			Expect(err).To(BeNil())

			_, err = store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(errors.Is(err, pkg.ErrHeldCardNeverAttempted)).To(BeTrue())
			// The arm WAS named, so the needs-arm reading would name the wrong
			// thing.
			Expect(errors.Is(err, pkg.ErrHeldCardCloseNeedsArm)).To(BeFalse())

			// The read-back is the point: a refusal whose write still landed would
			// be strictly worse than none.
			held, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(held.State).To(Equal(pkg.OpenState))
			Expect(held.ClosedAt).To(BeNil())
			Expect(held.AnsweredAt).NotTo(BeNil())

			// And the same close succeeds the moment an arm records an attempt,
			// which is what keeps a genuinely undeliverable card clearable.
			_, err = store.RecordAttempt(
				ctx, item.ItemID, "watcher:attention-watcher:retrying", pkg.RetriedOutcome, "",
			)
			Expect(err).To(BeNil())
			closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
		})

		// ⚠️ Added 2026-11-22 with the close-path fix. The event feed's
		// producer-side clear and the producer-withdrawal route both close by
		// dedup key naming NO arm. On a held card that abandons an answer the
		// delivery arm has not carried yet, so it is refused — the hold owns
		// that transition. Measured live 2026-11-22: nine permission cards left
		// the open set `retrying` and unmarked this way.
		It("refuses a close naming no arm on a held card", func() {
			item := pushPermission("gate-permission-held-noarm")
			_, err := store.Answer(
				ctx,
				item.ItemID,
				"attention-watch-auto",
				"",
				pkg.AllowDecision,
				nil,
				nil,
				nil,
			)
			Expect(err).To(BeNil())

			_, err = store.Close(ctx, item.ItemID, "", nil)
			Expect(errors.Is(err, pkg.ErrHeldCardCloseNeedsArm)).To(BeTrue())
			// `open -> closed` is a row of the table, so "illegal transition"
			// would name the wrong thing.
			Expect(errors.Is(err, pkg.ErrIllegalTransition)).To(BeFalse())

			// The read-back is the point: a refusal whose write still landed
			// would be strictly worse than none.
			held, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(held.State).To(Equal(pkg.OpenState))
			Expect(held.ClosedAt).To(BeNil())
			Expect(held.AnsweredAt).NotTo(BeNil())
		})

		// ⚠️ The other half of the fix. The corner X may still close a held card
		// (the operator's 2026-11-21 ruling), but the close is terminal, so a
		// still-`retrying` answer is now abandoned for good. The record must say
		// so with the undeliverable marker rather than reading "still trying"
		// forever.
		It("marks a still-retrying answer abandoned when an arm closes a held card", func() {
			item := pushPermission("gate-permission-held-retrying")
			_, err := store.Answer(
				ctx,
				item.ItemID,
				"attention-watch-auto",
				"",
				pkg.AllowDecision,
				nil,
				nil,
				nil,
			)
			Expect(err).To(BeNil())
			_, err = store.RecordAttempt(
				ctx,
				item.ItemID,
				"watcher:attention-watcher:retrying",
				pkg.RetriedOutcome,
				"",
			)
			Expect(err).To(BeNil())

			closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))

			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Status).To(Equal(pkg.FailedStatus))
		})

		// ⚠️ Added 2026-12-04 with the carrier split. The watcher's carrier
		// (`watcher:attention-watcher:undeliverable`) asserts the watcher GAVE UP
		// on delivery. The operator's corner X is a different act — deliberately
		// dismissing the card — so it writes its own carrier. Without this a
		// census on the watcher's carrier counted the operator's own dismissals as
		// automatic abandonments.
		It("gives an operator corner-X close its own carrier, not the watcher's", func() {
			item := pushPermission("gate-operator-dismiss")
			_, err := store.Answer(
				ctx, item.ItemID, "attention-watch-auto", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			_, err = store.RecordAttempt(
				ctx, item.ItemID, "watcher:attention-watcher:retrying", pkg.RetriedOutcome, "",
			)
			Expect(err).To(BeNil())

			closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))

			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Status).To(Equal(pkg.FailedStatus))
			Expect(report.Carrier).To(Equal("operator:board:dismissed"),
				"the operator's close must not be labelled the watcher giving up")
		})

		// ⚠️ MF2 from the #398 Codex review. The watcher marks a retrying held card
		// `failed` and leaves it held; when the operator then closes it, the OLD
		// marker must be superseded by the operator's carrier — otherwise the
		// dismissal still counts against the criterion.
		It("supersedes a prior watcher marker with the operator carrier on close", func() {
			item := pushPermission("gate-operator-supersede")
			_, err := store.Answer(
				ctx, item.ItemID, "attention-watch-auto", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			// The watcher's bound marker: a `failed` record under its own carrier.
			_, err = store.RecordAttemptWithReason(
				ctx,
				item.ItemID,
				"watcher:attention-watcher:undeliverable",
				pkg.FailedOutcome,
				"delivery refused: pane reported a failure",
				"",
			)
			Expect(err).To(BeNil())

			_, err = store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())

			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Carrier).To(Equal("operator:board:dismissed"),
				"the operator's dismissal must supersede the watcher's marker")
		})

		// The non-operator control: an UNKNOWN arm closing a retrying held card keeps
		// the watcher carrier. Without it, the operator test above would pass on a
		// build that gave every close the operator carrier.
		It("keeps the watcher carrier for a non-operator close", func() {
			item := pushPermission("gate-unknown-arm")
			_, err := store.Answer(
				ctx, item.ItemID, "attention-watch-auto", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			_, err = store.RecordAttempt(
				ctx, item.ItemID, "watcher:attention-watcher:retrying", pkg.RetriedOutcome, "",
			)
			Expect(err).To(BeNil())

			_, err = store.Close(ctx, item.ItemID, "some-other-arm", nil)
			Expect(err).To(BeNil())

			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Carrier).To(Equal("watcher:attention-watcher:undeliverable"))
		})

		// ⚠️ MF1 from the #398 Codex review. A stale delivery cycle must not rewrite
		// the marker on a card that has already LEFT the queue.
		It("refuses to rewrite the attempt marker on a closed card", func() {
			item := pushPermission("gate-closed-marker")
			_, err := store.Close(ctx, item.ItemID, "", nil)
			Expect(err).To(BeNil())

			_, err = store.RecordAttemptWithReason(
				ctx,
				item.ItemID,
				"watcher:attention-watcher:undeliverable",
				pkg.FailedOutcome,
				"delivery refused: pane reported a failure",
				"",
			)
			Expect(err).To(BeNil())

			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Carrier).NotTo(Equal("watcher:attention-watcher:undeliverable"),
				"a closed card must not gain a watcher marker")
		})
	})
})
