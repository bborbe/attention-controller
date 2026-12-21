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

// The manager-tier answer grace: a permission card the routine policy held for a
// manager refuses an automated arm's answer for ManagerTierAnswerGrace, so the
// manager's wake pass can type it first.
//
// ⚠️ Every assertion drives a REAL store and a controllable clock, and the cases
// are deliberately paired: one refuses and one allows the same fixture. A guard
// that refused everywhere fails the operator/manager/after-window cases; one
// that refused nowhere fails the first.
var _ = Describe("Manager-tier answer grace", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var now libtime.DateTime

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC))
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
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	pushPermission := func(dedupKey string, askedAt *libtime.DateTime) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			AskedAt:         askedAt,
		})
		Expect(err).To(BeNil())
		return item
	}

	holdForManager := func(item *pkg.Item) {
		_, err := store.RecordAttempt(ctx, item.ItemID, "tier-manager", pkg.HeldOutcome, "")
		Expect(err).To(BeNil())
	}

	answer := func(item *pkg.Item, answeredBy string) (*pkg.Item, error) {
		return store.Answer(ctx, item.ItemID, answeredBy, "", pkg.AllowDecision, nil, nil, nil)
	}

	advance := func(d time.Duration) {
		now = libtime.DateTime(now.Time().Add(d))
	}

	It("refuses an automated arm inside the window and leaves the card open", func() {
		item := pushPermission("grace-refuse", nil)
		holdForManager(item)
		advance(30 * time.Second)

		_, err := answer(item, "attention-watch-auto")
		Expect(errors.Is(err, pkg.ErrManagerTierAnswerGrace)).To(BeTrue())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(got.AnsweredAt).To(BeNil())
	})

	// ⚠️ The escape this fix closes. The attempt record is one mutable slot, so a
	// later arm's failed write erased the `tier-manager`/`held` marker and the
	// grace never fired. Measured 2026-12-03 on item 4864d5f1: the supervisor
	// answered 30 s into a 120 s grace with no refusal line.
	It("refuses an automated arm when a later failed attempt overwrote the hold", func() {
		item := pushPermission("grace-hold-overwritten", nil)
		holdForManager(item)
		_, err := store.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			"claude-wrapper:board:park-gone",
			pkg.FailedOutcome,
			"delivery refused: pane reported a failure",
			"",
		)
		Expect(err).To(BeNil())
		advance(30 * time.Second)

		_, err = answer(item, "supervisor")
		Expect(errors.Is(err, pkg.ErrManagerTierAnswerGrace)).To(BeTrue())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.AnsweredAt).To(BeNil())
	})

	// The paired control: a card that was never held must not be refused, however
	// many failed attempts are written against it.
	It("leaves a card with only a failed attempt untouched", func() {
		item := pushPermission("grace-failed-only", nil)
		_, err := store.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			"claude-wrapper:board:park-gone",
			pkg.FailedOutcome,
			"delivery refused: pane reported a failure",
			"",
		)
		Expect(err).To(BeNil())
		advance(30 * time.Second)

		_, err = answer(item, "supervisor")
		Expect(err).To(BeNil())
	})

	// ⚠️ `attention-answer.py` stamps resolved_by from the caller's session on
	// EVERY answer, so the automated watcher sends one too. A non-empty
	// resolved_by on a FIRST write is not a release write and must not be exempt.
	It("refuses an automated arm that carries a resolved_by on its first answer", func() {
		item := pushPermission("grace-auto-resolved", nil)
		holdForManager(item)
		advance(30 * time.Second)

		_, err := store.Answer(
			ctx, item.ItemID, "attention-watch-auto", "inherited-manager-session",
			pkg.AllowDecision, nil, nil, nil,
		)
		Expect(errors.Is(err, pkg.ErrManagerTierAnswerGrace)).To(BeTrue())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.AnsweredAt).To(BeNil())
	})

	It("lets the operator's board answer inside the window", func() {
		item := pushPermission("grace-board", nil)
		holdForManager(item)
		advance(30 * time.Second)

		got, err := answer(item, "attention-board")
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).NotTo(BeNil())
	})

	It("lets a manager arm answer inside the window", func() {
		item := pushPermission("grace-manager", nil)
		holdForManager(item)
		advance(30 * time.Second)

		got, err := answer(item, "supervisor:gate-answerer")
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).NotTo(BeNil())
	})

	It("lets the automated arm answer after the window", func() {
		item := pushPermission("grace-after", nil)
		holdForManager(item)
		advance(121 * time.Second)

		got, err := answer(item, "attention-watch-auto")
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).NotTo(BeNil())
	})

	// ⚠️ The release write is load-bearing: without the resolved_by exemption the
	// guard refuses the delivery arm's own write and every held card inside the
	// window stays open and never settles.
	It("lets the delivery arm's release write land inside the window", func() {
		item := pushPermission("grace-release", nil)
		holdForManager(item)
		advance(30 * time.Second)
		_, err := answer(item, "manager")
		Expect(err).To(BeNil())

		advance(10 * time.Second)
		got, err := store.Answer(
			ctx,
			item.ItemID,
			"watcher:attention-watcher",
			"manager-1",
			pkg.AllowDecision,
			nil,
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		Expect(got.ResolvedBy).To(Equal("manager-1"))
	})

	It("leaves a permission card with no attempt untouched", func() {
		item := pushPermission("grace-no-attempt", nil)
		advance(30 * time.Second)

		_, err := answer(item, "attention-watch-auto")
		Expect(err).To(BeNil())
	})

	It("leaves a card held under another rule untouched", func() {
		item := pushPermission("grace-other-rule", nil)
		_, err := store.RecordAttempt(ctx, item.ItemID, "bash-denied-path", pkg.HeldOutcome, "")
		Expect(err).To(BeNil())
		advance(30 * time.Second)

		_, err = answer(item, "attention-watch-auto")
		Expect(err).To(BeNil())
	})

	It("leaves a message card with a tier-manager attempt untouched", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "grace-message",
			InterruptClass:  "pick",
			Payload:         "which one?",
			Options:         pkg.AnswerOptions{{Label: "alpha"}, {Label: "beta"}},
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		holdForManager(item)
		advance(30 * time.Second)

		_, err = store.Answer(ctx, item.ItemID, "attention-watch-auto", "", "", nil, nil, nil)
		Expect(err).To(BeNil())
	})

	// asked_at is preferred over created_at: an item the store received late but
	// that was asked long ago is past its window even though it was just pushed.
	It("measures the window from asked_at when the item carries one", func() {
		asked := libtime.DateTime(now.Time().Add(-130 * time.Second))
		item := pushPermission("grace-asked-at", &asked)
		holdForManager(item)

		_, err := answer(item, "attention-watch-auto")
		Expect(err).To(BeNil())
	})
})
