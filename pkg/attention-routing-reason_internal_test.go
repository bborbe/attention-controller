// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// failingLedger is a SessionLedgerStore whose List always fails. The embedded
// nil interface is what keeps this from having to implement the write methods a
// resolution never calls; a spec that reaches one would panic, which is the
// correct outcome for a fake that only models an unreadable ledger.
type failingLedger struct {
	SessionLedgerStore
}

func (failingLedger) List(context.Context) (SessionLedgerEntries, error) {
	return nil, errors.New(context.Background(), "ledger unreadable")
}

// scriptedTier is a PermissionTierer that answers one fixed verdict, or fails
// when err is set.
type scriptedTier struct {
	tier string
	err  error
}

func (t scriptedTier) ClassifyPayload(context.Context, string) (string, error) {
	return t.tier, t.err
}

// goalOwner is a reason-aware resolver: it reports the reason a real ownerTier
// would, so the store's preferred interface is exercised.
type goalOwner struct {
	target Target
	ok     bool
	reason RoutingReason
}

func (o goalOwner) OwnerTier(context.Context, string) (Target, bool) {
	return o.target, o.ok
}

func (o goalOwner) OwnerTierFor(context.Context, string, string) (Target, bool) {
	return o.target, o.ok
}

func (o goalOwner) OwnerTierReason(context.Context, string, string) (Target, bool, RoutingReason) {
	return o.target, o.ok, o.reason
}

// silentOwner is an OwnerTier that implements neither optional interface: it can
// answer, but not say why. It models a resolver written before this field.
type silentOwner struct {
	target Target
	ok     bool
}

func (o silentOwner) OwnerTier(context.Context, string) (Target, bool) {
	return o.target, o.ok
}

// reasonRow is one branch of resolveTarget, with the request and store that
// drive it and the value the stored item must carry.
type reasonRow struct {
	name     string
	expected RoutingReason
	// buildStore is the store this branch needs. A nil value means "no owner
	// resolver attached", which is itself one of the branches.
	buildStore func(db libboltkv.DB) *attentionStore
	// request is the push that takes this branch.
	request func() PushRequest
	// storable is false when a request that reaches this branch cannot pass
	// PushRequest.Validate, so no card can ever carry the value.
	storable bool
	// target is what the resolver must return alongside the reason.
	target Target
}

var _ = Describe("RoutingReason", func() {
	var (
		ctx context.Context
		db  libboltkv.DB
		now libtime.DateTime
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		now = libtime.NewCurrentDateTime().Now()
	})

	// buildStore assembles the store under test. A nil owner resolver is the
	// "no resolver attached" branch; every other row injects one.
	buildStore := func(
		db libboltkv.DB,
		ownerTier OwnerTier,
		tierer PermissionTierer,
	) *attentionStore {
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		options := []AttentionStoreOption{WithPermissionTier(tierer)}
		if ownerTier != nil {
			options = append(options, WithOwnerTier(ownerTier))
		}
		built, ok := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
			options...,
		).(*attentionStore)
		Expect(ok).To(BeTrue(), "the constructor must build the concrete store")
		return built
	}

	// resolvedOwner is the ordinary success arm: a goal target, resolved.
	resolvedOwner := goalOwner{target: "goal:Some Goal", ok: true, reason: RoutingReasonResolved}
	// operatorOwner names the operator explicitly, which is the defensive arm.
	operatorOwner := goalOwner{
		target: OperatorTarget,
		ok:     true,
		reason: RoutingReasonResolved,
	}
	// noScopeOwner is the real resolver with no vault wired: the walk has no
	// structural fact to stand on.
	noScopeOwner := func() OwnerTier { return NewOwnerTier(nil, nil, nil) }
	// ledgerErrorOwner is the real resolver whose ledger cannot be read. The
	// ledger is consulted before the scope, so a nil scope never masks the error.
	ledgerErrorOwner := func() OwnerTier {
		return NewOwnerTier(failingLedger{}, nil, nil)
	}

	// routineRequest is a card that reaches ownership: no operator-only flag, a
	// named producer, and no operator-tier form.
	routineRequest := func() PushRequest {
		return PushRequest{
			ProducerID:      "worker-1",
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("owner:worker-1"),
			DedupKey:        DedupKey("reason-routine"),
			InterruptClass:  AckInterruptClass,
			Payload:         "a routine question",
			AnswerMechanism: MessageAnswerMechanism,
		}
	}

	// approveRequest is an approve card carrying one fenced command.
	approveRequest := func(command string) PushRequest {
		request := routineRequest()
		request.InterruptClass = ApproveInterruptClass
		request.DedupKey = DedupKey("reason-approve-" + command)
		request.Payload = Payload("please run this\n\n```\n" + command + "\n```\n\ncwd: `/tmp`")
		return request
	}

	// permissionRequest is a held tool gate, tiered by the classifier.
	permissionRequest := func() PushRequest {
		request := routineRequest()
		request.InterruptClass = ApproveInterruptClass
		request.AnswerMechanism = PermissionAnswerMechanism
		request.DedupKey = DedupKey("reason-permission")
		request.Payload = Payload("Bash: kubectl delete pod x")
		return request
	}

	rows := func() []reasonRow {
		return []reasonRow{
			{
				name:     "operator_only request",
				expected: RoutingReasonOperatorOnlyRequest,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, nil)
				},
				request: func() PushRequest {
					request := routineRequest()
					request.OperatorOnly = true
					return request
				},
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:       "no owner resolver attached",
				expected:   RoutingReasonNoResolverAttached,
				buildStore: func(db libboltkv.DB) *attentionStore { return buildStore(db, nil, nil) },
				request:    routineRequest,
				storable:   true,
				target:     OperatorTarget,
			},
			{
				name:     "no producer named",
				expected: RoutingReasonNoProducerNamed,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, nil)
				},
				request: func() PushRequest {
					request := routineRequest()
					request.ProducerID = ""
					request.ProducerKind = ""
					request.LivenessRef = ""
					return request
				},
				// PushRequest.Validate refuses an empty ProducerID, so the
				// resolver arm is reachable only from a caller that skips the
				// gate. No stored card can carry this value.
				storable: false,
				target:   OperatorTarget,
			},
			{
				name:     "approve card carrying an operator-word command",
				expected: RoutingReasonApproveOperatorWord,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, scriptedTier{tier: RoutineBashTierManager})
				},
				request:  func() PushRequest { return approveRequest("git push --force origin master") },
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "approve card carrying a script file",
				expected: RoutingReasonApproveScriptFile,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, scriptedTier{tier: RoutineBashTierManager})
				},
				request:  func() PushRequest { return approveRequest("bash ~/upgrade-sun.sh") },
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "risk-class approve card",
				expected: RoutingReasonApproveRiskClass,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, scriptedTier{tier: RoutineBashTierManager})
				},
				request: func() PushRequest {
					request := approveRequest("git commit -am x")
					request.Risk = ElevatedRisk
					return request
				},
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "approve card carrying no command",
				expected: RoutingReasonApproveNoCommand,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, scriptedTier{tier: RoutineBashTierManager})
				},
				request: func() PushRequest {
					request := routineRequest()
					request.InterruptClass = ApproveInterruptClass
					request.DedupKey = "reason-approve-empty"
					request.Payload = "no fenced command here"
					return request
				},
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "approve card with no classifier attached",
				expected: RoutingReasonApproveClassifierUnavailable,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, nil)
				},
				request:  func() PushRequest { return approveRequest("git commit -am x") },
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "approve card the classifier rates operator",
				expected: RoutingReasonApproveClassifierOperator,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(
						db,
						resolvedOwner,
						scriptedTier{tier: RoutineBashTierOperator},
					)
				},
				request:  func() PushRequest { return approveRequest("git commit -am x") },
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "operator-tier form",
				expected: RoutingReasonOperatorTierForm,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, nil)
				},
				request: func() PushRequest {
					request := routineRequest()
					request.InterruptClass = InterruptClass("decision")
					request.DedupKey = "reason-decision"
					return request
				},
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "permission card the classifier will not place at manager",
				expected: RoutingReasonPermissionTierNotManager,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(
						db,
						resolvedOwner,
						scriptedTier{tier: RoutineBashTierOperator},
					)
				},
				request:  permissionRequest,
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "question card published as permission with an operator-only word",
				expected: RoutingReasonPermissionQuestionOperatorTier,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, nil)
				},
				request: func() PushRequest {
					request := routineRequest()
					request.InterruptClass = PickInterruptClass
					request.AnswerMechanism = PermissionAnswerMechanism
					request.AskTool = AskUserQuestionTool
					request.Payload = "Deploy to prod?"
					request.DedupKey = "reason-question-operator"
					return request
				},
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "fleet resolution reserved for the operator on an answerable class",
				expected: RoutingReasonFleetReservedForOperator,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(
						db,
						goalOwner{target: FleetTarget, ok: true, reason: RoutingReasonResolved},
						nil,
					)
				},
				request:  routineRequest,
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "ownership walk with an unreadable ledger",
				expected: RoutingReasonOwnershipLedgerError,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, ledgerErrorOwner(), nil)
				},
				request:  routineRequest,
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "ownership walk with no vault scope",
				expected: RoutingReasonOwnershipNoScope,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, noScopeOwner(), nil)
				},
				request:  routineRequest,
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "ownership resolver naming the operator",
				expected: RoutingReasonOwnershipResolvedOperator,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, operatorOwner, nil)
				},
				request:  routineRequest,
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "ownership resolver that cannot report why",
				expected: RoutingReasonOwnershipUnreported,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, silentOwner{target: OperatorTarget, ok: false}, nil)
				},
				request:  routineRequest,
				storable: true,
				target:   OperatorTarget,
			},
			{
				name:     "ownership resolved to a manager target",
				expected: RoutingReasonResolved,
				buildStore: func(db libboltkv.DB) *attentionStore {
					return buildStore(db, resolvedOwner, nil)
				},
				request:  routineRequest,
				storable: true,
				target:   Target("goal:Some Goal"),
			},
		}
	}

	It("names one distinct value per branch and leaves no enum value unproduced", func() {
		produced := make([]RoutingReason, 0, len(rows()))
		for _, row := range rows() {
			produced = append(produced, row.expected)
		}
		Expect(produced).To(HaveLen(len(rows())),
			"each branch must carry its own row")
		Expect(produced).To(ConsistOf(AvailableRoutingReasons),
			"the table must produce every enum value exactly once, and no value twice — "+
				"a shared value would re-collapse two branches into one")
	})

	It("returns the branch's own reason from the resolver, per branch", func() {
		for _, row := range rows() {
			store := row.buildStore(db)
			request := row.request()
			request.DedupKey = DedupKey("rk-" + row.name)
			target, _, reason := store.resolveTarget(ctx, request, now)
			Expect(reason).To(Equal(row.expected),
				"branch %q must report its own reason", row.name)
			Expect(target).To(Equal(row.target),
				"branch %q must return the target it explains", row.name)
		}
	})

	It("stores the reason on every card whose request passes the push gate", func() {
		for _, row := range rows() {
			if !row.storable {
				continue
			}
			store := row.buildStore(db)
			// ⚠️ One dedup key per row: a shared key would route every later row
			// through the re-push path, where a target that does not climb keeps
			// the reason it already had — and the spec would then assert nothing
			// about the branch it named.
			request := row.request()
			request.DedupKey = DedupKey("rk-" + row.name)
			item, err := store.Push(ctx, request)
			Expect(err).To(BeNil(), "branch %q must push", row.name)
			Expect(item.RoutingReason).To(Equal(row.expected),
				"branch %q must store its own reason", row.name)
			// The read path behind GET /api/1.0/attention/{itemID} is Get.
			stored, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(stored.RoutingReason).To(Equal(row.expected),
				"branch %q must read back the reason it stored", row.name)
		}
	})

	It("cannot store the no-producer reason, because the push gate refuses that request", func() {
		// ⚠️ This is a recorded limitation, not an oversight: the resolver has an
		// arm for a request naming no producer, and PushRequest.Validate refuses
		// the same request before it reaches the resolver. The value is real for a
		// direct resolver caller and unreachable for a stored card.
		var row reasonRow
		for _, candidate := range rows() {
			if candidate.expected == RoutingReasonNoProducerNamed {
				row = candidate
			}
		}
		Expect(row.expected).To(Equal(RoutingReasonNoProducerNamed))
		store := row.buildStore(db)
		_, err := store.Push(ctx, row.request())
		Expect(err).NotTo(BeNil())
	})

	It("keeps the three ownership failure values distinct", func() {
		// SC2: a reader counts ledger-error cards without the source tree the
		// store was built from, so the three arms must not share a value.
		distinct := map[RoutingReason]struct{}{
			RoutingReasonOwnershipLedgerError:      {},
			RoutingReasonOwnershipNoScope:          {},
			RoutingReasonOwnershipResolvedOperator: {},
			RoutingReasonOwnershipUnreported:       {},
		}
		Expect(distinct).To(HaveLen(4))
		ledgerStore := buildStore(db, ledgerErrorOwner(), nil)
		noScopeStore := buildStore(db, noScopeOwner(), nil)
		operatorStore := buildStore(db, operatorOwner, nil)
		_, _, ledgerReason := ledgerStore.resolveTarget(ctx, routineRequest(), now)
		_, _, noScopeReason := noScopeStore.resolveTarget(ctx, routineRequest(), now)
		_, _, operatorReason := operatorStore.resolveTarget(ctx, routineRequest(), now)
		Expect([]RoutingReason{ledgerReason, noScopeReason, operatorReason}).To(
			ConsistOf(
				RoutingReasonOwnershipLedgerError,
				RoutingReasonOwnershipNoScope,
				RoutingReasonOwnershipResolvedOperator,
			),
			"the three ownership failures must be three different stored values",
		)
	})

	It("refreshes the stored reason when a dedup re-push moves the target", func() {
		store := buildStore(db, resolvedOwner, nil)
		first, err := store.Push(ctx, routineRequest())
		Expect(err).To(BeNil())
		Expect(first.RoutingReason).To(Equal(RoutingReasonResolved))

		// The same dedup key, now carrying operator_only: the target climbs to the
		// operator and the reason must follow it, never describe the old decision.
		repush := routineRequest()
		repush.OperatorOnly = true
		updated, err := store.Push(ctx, repush)
		Expect(err).To(BeNil())
		Expect(updated.ItemID).To(Equal(first.ItemID))
		Expect(updated.Target).To(Equal(OperatorTarget))
		Expect(updated.RoutingReason).To(Equal(RoutingReasonOperatorOnlyRequest))
	})

	It("leaves the reason absent on an item minted before the field existed", func() {
		// A stored item carrying no routing_reason decodes with the field absent,
		// and that absence is legal — never backfilled, never guessed.
		Expect(RoutingReason("").Validate(ctx)).To(Succeed())
		Expect(RoutingReason("not-a-reason").Validate(ctx)).NotTo(Succeed())
	})
})
