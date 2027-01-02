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

// The `worker_exited` close reason: the wrapper's arm-less close of a
// permission card whose worker exited with the park open. It is a named reason,
// so managerTierCloseAllowed's reason exemption lets it through — and it is
// accepted only on an open, unanswered permission card whose declared session
// does not read live.
var _ = Describe("worker_exited close reason", func() {
	const workerExitedReason = pkg.CloseReason("worker_exited")

	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var liveness *mocks.SessionLivenessChecker
	var now libtime.DateTime

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })

		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())

		liveness = &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(false)

		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
			managerTierPermissionStoreOptions()...,
		)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	pushPermission := func(dedupKey string) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	pushMessage := func(dedupKey string) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "open the PR?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	holdForManager := func(item *pkg.Item) {
		_, err := store.RecordAttempt(ctx, item.ItemID, "tier-manager", pkg.HeldOutcome, "")
		Expect(err).To(BeNil())
	}

	advancePastGrace := func() {
		now = libtime.DateTime(now.Time().Add(pkg.ManagerTierAnswerGrace + time.Second))
	}

	It(
		"closes a tier-manager held permission card on an arm-less close with worker_exited",
		func() {
			item := pushPermission("worker-exited-close")
			holdForManager(item)
			advancePastGrace()

			got, err := store.CloseWithReason(ctx, item.ItemID, workerExitedReason)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(pkg.ClosedState))
			Expect(got.CloseReason).To(Equal(workerExitedReason))
		},
	)

	It("keeps refusing an arm-less close with no reason", func() {
		item := pushPermission("worker-exited-no-reason")
		holdForManager(item)
		advancePastGrace()

		_, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(errors.Is(err, pkg.ErrManagerTierCloseBeforeDispatch)).To(BeTrue())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("refuses an unknown reason and leaves the card open", func() {
		item := pushPermission("worker-exited-unknown-reason")
		holdForManager(item)
		advancePastGrace()

		_, err := store.CloseWithReason(ctx, item.ItemID, pkg.CloseReason("not_a_reason"))
		Expect(err).NotTo(BeNil())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	// The store's smallest liveness check: a permission card whose declared
	// session still reads live is refused the exited-worker close.
	It("refuses worker_exited while the declared session reads live", func() {
		item := pushPermission("worker-exited-live")
		holdForManager(item)
		liveness.IsLiveReturns(true)
		advancePastGrace()

		_, err := store.CloseWithReason(ctx, item.ItemID, workerExitedReason)
		Expect(err).NotTo(BeNil())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("keeps other card types out of reach of worker_exited", func() {
		item := pushMessage("worker-exited-message")
		advancePastGrace()

		_, err := store.CloseWithReason(ctx, item.ItemID, workerExitedReason)
		Expect(err).NotTo(BeNil())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("does not touch an already answered card", func() {
		item := pushPermission("worker-exited-answered")
		holdForManager(item)
		advancePastGrace()
		_, err := store.Answer(
			ctx, item.ItemID, "attention-watch-auto", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())

		_, err = store.CloseWithReason(ctx, item.ItemID, workerExitedReason)
		Expect(err).NotTo(BeNil())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.CloseReason).NotTo(Equal(workerExitedReason))
	})
})
