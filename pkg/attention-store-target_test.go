// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// The three specs below are the regression tests for the three blocking defects
// a local review found on PR #372. Each fails against the pre-fix code and
// passes only when that defect is actually closed — none is satisfiable by a
// mechanism that merely touches the same lines.
//
// The vault's answer comes from `stubGoalScope` (manager-wake-job_test.go), so
// these specs script the SAME structural resolver the wake job's do.
var _ = Describe("AttentionStore target routing", func() {
	var ctx context.Context

	// ownerScope is the vault: one worker, structurally owned by one goal.
	ownerScope := func() pkg.GoalScope {
		return &stubGoalScope{subjects: map[string]stubSubject{
			"worker-1": {goal: "Some Goal", ok: true},
		}}
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	newStore := func(
		db libkv.DB,
		opts ...pkg.AttentionStoreOption,
	) pkg.AttentionStore {
		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		// ⚠️ A permission card reaches its structural owner only on a
		// manager-tier verdict, so every routing spec below needs one; the
		// operator-tier and undetermined probes attach their own.
		opts = append(opts, pkg.WithPermissionTier(managerTier()))
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			opts...,
		)
	}

	push := func(producerID pkg.ProducerID, dedupKey pkg.DedupKey) pkg.PushRequest {
		// ⚠️ A PERMISSION gate, not an `approve`: `operatorTier()` returns true for
		// `approve`, so an approve push targets the operator before ownership is
		// ever consulted and the routing specs would assert nothing. A permission
		// item is the shape that routes by structural ownership.
		return pkg.PushRequest{
			ProducerID:      producerID,
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + producerID.String()),
			DedupKey:        dedupKey,
			InterruptClass:  "permission",
			Payload:         "Bash: deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		}
	}

	It("resolves the structural owner with the ledger read OUTSIDE the write transaction", func() {
		// Defect (2). The resolver reads THIS store's own Bolt DB, so a resolution
		// taken inside `db.Update` nests a `db.View` under the write lock; the read
		// fails and the failure is swallowed as "the operator owns it". The
		// assertion is on the STORED target, which is what a manager's feed routes
		// on — an operator target here means every card went to the operator.
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()

		store := newStore(db, pkg.WithOwnerTier(
			pkg.NewOwnerTier(
				pkg.NewSessionLedgerStore(db),
				ownerScope(),
				sessionRecordStoreWith(
					sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:Some Goal"),
				),
			),
		))

		item, err := store.Push(ctx, push("worker-1", "dedup-1"))
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(item.EscalateAt).ToNot(BeNil(), "a goal target carries its escalation deadline")
	})

	It(
		"routes an AskUserQuestion permission card by ownership, not the payload classifier",
		func() {
			// A headless worker's AskUserQuestion park is published as `permission` so
			// the wrapper's answer route can deliver the chosen label, but its payload
			// is the question text — no `Tool: text` prefix — so the permission-tier
			// classifier reads it as operator. It is judged by the pick rules and
			// routed by ownership exactly like a pick card.
			db, err := libboltkv.OpenTemp(ctx)
			Expect(err).To(BeNil())
			defer func() { Expect(db.Close()).To(BeNil()) }()
			checker := &mocks.SessionLivenessChecker{}
			checker.IsLiveReturns(true)
			store := pkg.NewAttentionStore(
				db,
				pkg.NewItemIDGenerator(),
				checker,
				libtime.NewCurrentDateTime(),
				libtime.Duration(15*60*1e9),
				pkg.WithOwnerTier(
					pkg.NewOwnerTier(
						pkg.NewSessionLedgerStore(db),
						ownerScope(),
						sessionRecordStoreWith(
							sessionRecord(
								"worker-1",
								pkg.WorkerSessionRecordRole,
								"goal:Some Goal",
							),
						),
					),
				),
				pkg.WithPermissionTier(&stubPermissionTier{tier: pkg.RoutineBashTierOperator}),
			)

			card := pkg.PushRequest{
				ProducerID:      "worker-1",
				ProducerKind:    pkg.SessionProducerKind,
				LivenessRef:     pkg.LivenessRef("session:worker-1"),
				DedupKey:        "dedup-question",
				InterruptClass:  pkg.PickInterruptClass,
				Payload:         "Which approach?",
				AnswerMechanism: pkg.PermissionAnswerMechanism,
				AskTool:         pkg.AskUserQuestionTool,
			}
			item, err := store.Push(ctx, card)
			Expect(err).To(BeNil())
			Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))

			// Control: the same permission card WITHOUT the AskUserQuestion tool keeps
			// the classifier's operator verdict — the exception is narrow.
			control := card
			control.DedupKey = "dedup-control"
			control.AskTool = ""
			other, err := store.Push(ctx, control)
			Expect(err).To(BeNil())
			Expect(other.Target).To(Equal(pkg.OperatorTarget))
		},
	)

	It("routes an operator-word question card to the operator", func() {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()
		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		store := pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(
				pkg.NewOwnerTier(
					pkg.NewSessionLedgerStore(db),
					ownerScope(),
					sessionRecordStoreWith(
						sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:Some Goal"),
					),
				),
			),
			pkg.WithPermissionTier(&stubPermissionTier{tier: pkg.RoutineBashTierOperator}),
		)

		card := pkg.PushRequest{
			ProducerID:      "worker-1",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:worker-1"),
			DedupKey:        "dedup-question-operator",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "Deploy to prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
		}
		item, err := store.Push(ctx, card)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"an operator-only word in the question text keeps the card with the operator")
	})

	It(
		"keeps the classifier path for a permission card claiming AskUserQuestion but not pick-class",
		func() {
			db, err := libboltkv.OpenTemp(ctx)
			Expect(err).To(BeNil())
			defer func() { Expect(db.Close()).To(BeNil()) }()
			checker := &mocks.SessionLivenessChecker{}
			checker.IsLiveReturns(true)
			store := pkg.NewAttentionStore(
				db,
				pkg.NewItemIDGenerator(),
				checker,
				libtime.NewCurrentDateTime(),
				libtime.Duration(15*60*1e9),
				pkg.WithOwnerTier(
					pkg.NewOwnerTier(
						pkg.NewSessionLedgerStore(db),
						ownerScope(),
						sessionRecordStoreWith(
							sessionRecord(
								"worker-1",
								pkg.WorkerSessionRecordRole,
								"goal:Some Goal",
							),
						),
					),
				),
				pkg.WithPermissionTier(&stubPermissionTier{tier: pkg.RoutineBashTierOperator}),
			)

			card := pkg.PushRequest{
				ProducerID:      "worker-1",
				ProducerKind:    pkg.SessionProducerKind,
				LivenessRef:     pkg.LivenessRef("session:worker-1"),
				DedupKey:        "dedup-claiming-asktool",
				InterruptClass:  pkg.ApproveInterruptClass,
				Payload:         "Bash: rm -rf /",
				AnswerMechanism: pkg.PermissionAnswerMechanism,
				AskTool:         pkg.AskUserQuestionTool,
			}
			item, err := store.Push(ctx, card)
			Expect(err).To(BeNil())
			Expect(item.Target).To(Equal(pkg.OperatorTarget),
				"a permission card that merely claims ask_tool=AskUserQuestion keeps the classifier path")
		},
	)

	It("moves a card to the operator when a re-push sets operator_only", func() {
		// Defect (3). `operator_only` was honoured only on first creation, because
		// the re-push path refreshed every mutable field but Target/EscalateAt.
		// ⚠️ The store carries a resolver, so the FIRST push lands on a manager
		// tier — without it the card starts at the operator and a re-push that
		// never refreshes routing still passes, which is the non-discriminating
		// shape this spec exists to avoid.
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()
		store := newStore(db, pkg.WithOwnerTier(
			pkg.NewOwnerTier(
				pkg.NewSessionLedgerStore(db),
				ownerScope(),
				sessionRecordStoreWith(
					sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:Some Goal"),
				),
			),
		))

		first, err := store.Push(ctx, push("worker-1", "dedup-1"))
		Expect(err).To(BeNil())
		Expect(
			first.Target,
		).To(Equal(pkg.Target("goal:Some Goal")), "the first push routes by ownership")

		second := push("worker-1", "dedup-1")
		second.OperatorOnly = true
		updated, err := store.Push(ctx, second)
		Expect(err).To(BeNil())
		Expect(updated.ItemID).To(Equal(first.ItemID), "the dedup key suppresses a second row")
		Expect(updated.Target).To(Equal(pkg.OperatorTarget))
		Expect(updated.EscalateAt).To(BeNil(), "the operator is terminal and carries no deadline")
	})

	It("never lowers an escalated target on a re-push", func() {
		// ⚠️ This guards the FIX, not the defect: pre-fix code passed it trivially by
		// never refreshing routing at all. Its job is to stop defect (3)'s repair
		// from undoing an escalation — a re-push recomputes the STRUCTURAL owner, and
		// escalation may already have carried the card up a tier, so taking the
		// fresh target unconditionally would silently descend (the schema's
		// "nothing descends").
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()
		store := newStore(db, pkg.WithOwnerTier(
			pkg.NewOwnerTier(
				pkg.NewSessionLedgerStore(db),
				ownerScope(),
				sessionRecordStoreWith(
					sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:Some Goal"),
				),
			),
		))

		first, err := store.Push(ctx, push("worker-1", "dedup-1"))
		Expect(err).To(BeNil())
		Expect(first.Target).To(Equal(pkg.Target("goal:Some Goal")))

		// Escalate one tier, exactly as the escalation job does.
		moved, err := store.AdvanceTarget(
			ctx, first.ItemID,
			pkg.Target("goal:Some Goal"), pkg.Target("topic:Some Topic"), nil,
		)
		Expect(err).To(BeNil())
		Expect(moved).To(BeTrue())

		updated, err := store.Push(ctx, push("worker-1", "dedup-1"))
		Expect(err).To(BeNil())
		Expect(
			updated.Target,
		).To(Equal(pkg.Target("topic:Some Topic")), "a re-push must not descend")
	})

	It("refuses a descent even when a caller passes a lower tier", func() {
		// SC4's "nothing descends", enforced at the primitive rather than only in
		// the escalation job's arithmetic: `AdvanceTarget` is exported, and the
		// guarantee must not depend on every future caller computing `to` right.
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()
		store := newStore(db, pkg.WithOwnerTier(
			pkg.NewOwnerTier(
				pkg.NewSessionLedgerStore(db),
				ownerScope(),
				sessionRecordStoreWith(
					sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:Some Goal"),
				),
			),
		))

		first, err := store.Push(ctx, push("worker-1", "dedup-1"))
		Expect(err).To(BeNil())

		moved, err := store.AdvanceTarget(
			ctx, first.ItemID,
			pkg.Target("goal:Some Goal"), pkg.Target("topic:Some Topic"), nil,
		)
		Expect(err).To(BeNil())
		Expect(moved).To(BeTrue())

		// The refused move is not an error: the card stays exactly where it was.
		down, err := store.AdvanceTarget(
			ctx, first.ItemID,
			pkg.Target("topic:Some Topic"), pkg.Target("goal:Some Goal"), nil,
		)
		Expect(err).To(BeNil())
		Expect(down).To(BeFalse())

		item, err := store.Get(ctx, first.ItemID)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("topic:Some Topic")))
	})

	It("refuses to advance an answered card while its answer is held", func() {
		// Regression for 2026-12-28 item 6090b897…: a permission card keeps
		// `State == open` with `AnsweredAt` set until its answer is delivered (the
		// hold), so the escalation job climbed the already-answered card
		// `topic:Echo Sky Run → fleet → operator` and rewrote its target AFTER
		// the answer. The placement control then counted the legitimate manager
		// answer as a lower-tier answer to an operator item.
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()
		store := newStore(db, pkg.WithOwnerTier(
			pkg.NewOwnerTier(
				pkg.NewSessionLedgerStore(db),
				ownerScope(),
				sessionRecordStoreWith(
					sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:Some Goal"),
				),
			),
		))

		first, err := store.Push(ctx, push("worker-1", "dedup-1"))
		Expect(err).To(BeNil())
		Expect(first.Target).To(Equal(pkg.Target("goal:Some Goal")))

		answered, err := store.Answer(
			ctx, first.ItemID, "manager", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.AnsweredAt).ToNot(BeNil(), "a permission answer is HELD open")
		Expect(answered.State).To(Equal(pkg.OpenState))

		moved, err := store.AdvanceTarget(
			ctx, first.ItemID,
			pkg.Target("goal:Some Goal"), pkg.Target("topic:Some Topic"), nil,
		)
		Expect(err).To(BeNil())
		Expect(moved).To(BeFalse(), "an answered card is not escalated")

		item, err := store.Get(ctx, first.ItemID)
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(item.AnsweredAt).ToNot(BeNil())
	})
})
