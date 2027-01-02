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

// The manager-tier close guard: a `permission` card the routine policy held for
// a manager refuses an ARM-LESS, REASON-LESS close, so the producing session's
// hook cannot retire it before a manager is dispatched.
//
// ⚠️ Every assertion drives a REAL store, and the cases are deliberately paired:
// one refuses and the rest allow. A guard that refused every close fails the
// operator / manager / reason / other-rule / message / no-attempt cases; one that
// refused none fails the first.
var _ = Describe("Manager-tier close before dispatch", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var now libtime.DateTime

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC))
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

	holdForManager := func(item *pkg.Item) {
		_, err := store.RecordAttempt(ctx, item.ItemID, "tier-manager", pkg.HeldOutcome, "")
		Expect(err).To(BeNil())
	}

	// The defect this guard exists to stop: the event feed's producer-side clear
	// names no arm and carries no reason, and without this refusal it retires a
	// held manager-tier gate before any manager is dispatched.
	It("refuses an arm-less close of a tier-manager gate and leaves it open", func() {
		item := pushPermission("close-refuse")
		holdForManager(item)

		_, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(errors.Is(err, pkg.ErrManagerTierCloseBeforeDispatch)).To(BeTrue())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(got.ClosedAt).To(BeNil())
	})

	// The paired control: the operator's own arm settles the gate, so it is not
	// withdrawn — it is closed by the actor entitled to close it.
	It("allows the operator's board arm to close a tier-manager gate", func() {
		item := pushPermission("close-board")
		holdForManager(item)

		_, err := store.Close(ctx, item.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.ClosedState))
	})

	// A manager settles a permission gate by ANSWERING it, not by closing it —
	// the store's existing permission rule refuses a non-operator arm-caused close.
	// This guard must not add its own refusal on top of that: it owns only the
	// arm-less withdrawal, so the manager-arm close fails for the permission rule's
	// reason, not this one.
	It("does not add its own refusal to a manager arm close", func() {
		item := pushPermission("close-manager-arm")
		holdForManager(item)

		_, err := store.Close(ctx, item.ItemID, "supervisor:gate-answerer", nil)
		Expect(err).NotTo(BeNil())
		Expect(errors.Is(err, pkg.ErrManagerTierCloseBeforeDispatch)).To(BeFalse())
	})

	// A reason names a real close path (the expiry sweep, the question
	// reconciler). Those must keep working, or a card past its deadline and a
	// genuinely resolved question would both be stranded. Inside the manager-tier
	// answer grace window the close is deferred instead (see
	// managerTierCloseDeferred), so this asserts it lands once the window elapses.
	It("allows a reason-bearing close of a tier-manager gate", func() {
		item := pushPermission("close-reason")
		holdForManager(item)
		now = libtime.DateTime(now.Time().Add(pkg.ManagerTierAnswerGrace + time.Second))

		got, err := store.CloseWithReason(ctx, item.ItemID, pkg.QuestionClosedCloseReason)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.ClosedState))
		Expect(got.CloseReason).To(Equal(pkg.QuestionClosedCloseReason))
	})

	It("leaves a card held under another rule closeable", func() {
		item := pushPermission("close-other-rule")
		_, err := store.RecordAttempt(ctx, item.ItemID, "bash-denied-path", pkg.HeldOutcome, "")
		Expect(err).To(BeNil())

		_, err = store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())
	})

	// The hold keys on the carrier, but the guard is scoped to the permission
	// class: a message card answered by content is not this guard's business.
	It("leaves a message card with a tier-manager attempt closeable", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "close-message",
			InterruptClass:  "pick",
			Payload:         "which one?",
			Options:         pkg.AnswerOptions{{Label: "alpha"}, {Label: "beta"}},
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		holdForManager(item)

		_, err = store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())
	})

	It("leaves a permission card with no attempt closeable", func() {
		item := pushPermission("close-no-attempt")

		_, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())
	})

	// A later arm's failed write must not make the gate closable: the hold is
	// read from the durable marker, which survives the overwrite.
	It("still refuses when a later failed attempt overwrote the hold", func() {
		item := pushPermission("close-hold-overwritten")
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

		_, err = store.Close(ctx, item.ItemID, "", nil)
		Expect(errors.Is(err, pkg.ErrManagerTierCloseBeforeDispatch)).To(BeTrue())
	})
	// Residual mechanism 1 (measured 2026-12-21, 12 of 15 premature closes):
	// the routine policy re-holds the gate under another rule
	// (`bash-denied-path`, `tier-error`) before the close, overwriting the
	// attempt carrier — `heldCarrierOf(attempt)` no longer reads `tier-manager`
	// and the guard fails open. The tier-manager hold must survive a re-hold.
	It(
		"still refuses when a later hold under another rule overwrote the tier-manager hold",
		func() {
			item := pushPermission("close-rehold-other-rule")
			holdForManager(item)
			_, err := store.RecordAttempt(ctx, item.ItemID, "bash-denied-path", pkg.HeldOutcome, "")
			Expect(err).To(BeNil())

			_, err = store.Close(ctx, item.ItemID, "", nil)
			Expect(errors.Is(err, pkg.ErrManagerTierCloseBeforeDispatch)).To(BeTrue())

			got, getErr := store.Get(ctx, item.ItemID)
			Expect(getErr).To(BeNil())
			Expect(got.State).To(Equal(pkg.OpenState))

			// The deadline arm: past expires_at an arm-less close is still refused,
			// and only a reason-bearing close retires the gate.
			Expect(got.ExpiresAt).NotTo(BeNil())
			now = libtime.DateTime(time.Time(*got.ExpiresAt).Add(time.Second))
			_, err = store.Close(ctx, item.ItemID, "", nil)
			Expect(errors.Is(err, pkg.ErrManagerTierCloseBeforeDispatch)).To(BeTrue())
			still, stillErr := store.Get(ctx, item.ItemID)
			Expect(stillErr).To(BeNil())
			Expect(still.State).To(Equal(pkg.OpenState))
			closed, closeErr := store.CloseWithReason(
				ctx,
				item.ItemID,
				pkg.QuestionClosedCloseReason,
			)
			Expect(closeErr).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
			Expect(closed.CloseReason).To(Equal(pkg.QuestionClosedCloseReason))
		},
	)

	// Residual mechanism 2 (measured 2026-12-21, 3 of 15 premature closes): the
	// arm-less close can arrive before the first `hold_routine_gate
	// rule=tier-manager` tick — `attempt == nil` at close time — and the guard
	// fails open on that too.
	It("refuses an arm-less close of an unanswered permission gate before the first hold", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "close-before-first-hold",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())

		_, err = store.Close(ctx, item.ItemID, "", nil)
		Expect(errors.Is(err, pkg.ErrManagerTierCloseBeforeDispatch)).To(BeTrue())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))

		// The deadline arm: still open at its deadline, and only a reason-bearing
		// close retires the gate.
		Expect(got.ExpiresAt).NotTo(BeNil())
		now = libtime.DateTime(time.Time(*got.ExpiresAt).Add(time.Second))
		still, stillErr := store.Get(ctx, item.ItemID)
		Expect(stillErr).To(BeNil())
		Expect(still.State).To(Equal(pkg.OpenState))
		closed, closeErr := store.CloseWithReason(ctx, item.ItemID, pkg.QuestionClosedCloseReason)
		Expect(closeErr).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.QuestionClosedCloseReason))
	})

	// Residual mechanism 3 (measured 2026-12-28, 3 of 4,199 agent-produced
	// gates in the 7-day window 2026-12-21T16:41:49Z -> 2026-12-28T16:41:49Z):
	// a headless worker gate's first hold can land well past the 8 s routine
	// settle window — first holds 13.4 s, 18.4 s and 61.0 s after creation — so
	// the arm-less close arrived while `attempt == nil` and the guard failed
	// open. A headless gate is refused until its first hold lands, however long
	// the classification takes.
	It(
		"refuses an arm-less close of a headless gate before the first hold past the routine settle window",
		func() {
			item, err := store.Push(ctx, pkg.PushRequest{
				ProducerID:      "session-a",
				ProducerKind:    pkg.SessionProducerKind,
				ProvenanceClass: pkg.HookProvenanceClass,
				WorkerMode:      pkg.HeadlessWorkerMode,
				LivenessRef:     pkg.LivenessRef("session:session-a"),
				DedupKey:        "close-headless-before-first-hold",
				InterruptClass:  "approve",
				Payload:         "deploy prod?",
				AnswerMechanism: pkg.PermissionAnswerMechanism,
			})
			Expect(err).To(BeNil())

			// A minute after creation — well past routineGatePreHoldWindow (8 s) and
			// before the first hold (measured up to 61 s).
			now = libtime.DateTime(time.Time(item.CreatedAt).Add(time.Minute))

			_, err = store.Close(ctx, item.ItemID, "", nil)
			Expect(errors.Is(err, pkg.ErrManagerTierCloseBeforeDispatch)).To(BeTrue())

			got, getErr := store.Get(ctx, item.ItemID)
			Expect(getErr).To(BeNil())
			Expect(got.State).To(Equal(pkg.OpenState))

			// The deadline arm: still open at its deadline, and only a reason-bearing
			// close retires the gate.
			Expect(got.ExpiresAt).NotTo(BeNil())
			now = libtime.DateTime(time.Time(*got.ExpiresAt).Add(time.Second))
			still, stillErr := store.Get(ctx, item.ItemID)
			Expect(stillErr).To(BeNil())
			Expect(still.State).To(Equal(pkg.OpenState))
			closed, closeErr := store.CloseWithReason(
				ctx,
				item.ItemID,
				pkg.QuestionClosedCloseReason,
			)
			Expect(closeErr).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
			Expect(closed.CloseReason).To(Equal(pkg.QuestionClosedCloseReason))
		},
	)

	// The paired control: once the first hold lands under another rule the
	// headless gate is no longer waiting for its classification and stays
	// closeable arm-less.
	It("leaves a headless gate held under another rule closeable", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			WorkerMode:      pkg.HeadlessWorkerMode,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "close-headless-other-rule",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		_, err = store.RecordAttempt(ctx, item.ItemID, "bash-denied-path", pkg.HeldOutcome, "")
		Expect(err).To(BeNil())

		now = libtime.DateTime(time.Time(item.CreatedAt).Add(time.Minute))

		_, err = store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.ClosedState))
	})

	// The narrowing control: a hook-provenance approve permission gate with no
	// attempt record that is past the routine settle window never received a
	// manager hold (an interactive/tab gate answered in the pane) and stays
	// closeable arm-less.
	It("leaves a pre-hold gate closeable after the routine settle window", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "close-interactive-gate",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())

		now = libtime.DateTime(time.Time(item.CreatedAt).Add(time.Minute))

		_, err = store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())

		got, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(got.State).To(Equal(pkg.ClosedState))
	})
})
