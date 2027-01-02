// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

const (
	// ownDaemonUpgradeAttentionController is the command the reported approve-run
	// card carried: it installs our own board and restarts it.
	ownDaemonUpgradeAttentionController = "brew upgrade --cask attention-controller"
	// ownDaemonUpgradeClaudeWrapper is the same class for the wrapper daemon.
	ownDaemonUpgradeClaudeWrapper = "brew upgrade --cask claude-wrapper"

	// ownDaemonInstallAttentionController and ownDaemonReinstallClaudeWrapper are
	// the other Homebrew verbs that install or replace one of our own daemons.
	ownDaemonInstallAttentionController = "brew install --cask attention-controller"
	ownDaemonReinstallClaudeWrapper     = "brew reinstall --cask claude-wrapper"
)

// An approve-run card for installing or upgrading one of our own daemons through
// Homebrew was stored at the producer's goal manager while gate-answer-check
// refused it to every manager as a risk-class card — the store sent it to a tier
// forbidden to answer it, and it reached the operator only after the 17-minute
// goal → topic → fleet climb.
//
// ⚠️ Every spec below drives the real `store.Push` → `resolveTarget` path and
// asserts the FIRST stored target.
var _ = Describe("an approve card installing one of our own daemons through Homebrew", func() {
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

	goalOwner := func() pkg.OwnerTier {
		return pkg.NewOwnerTier(pkg.NewSessionLedgerStore(db), &stubGoalScope{
			subjects: map[string]stubSubject{
				approveWorkerSession: {goal: "Some Goal", ok: true},
			},
		}, sessionRecordStoreWith(sessionRecord(approveWorkerSession, pkg.WorkerSessionRecordRole, "goal:Some Goal")))
	}

	buildStore := func(tierer pkg.PermissionTierer) pkg.AttentionStore {
		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(goalOwner()),
			pkg.WithPermissionTier(tierer),
		)
	}

	// pushApprove posts the card the approve-run helper posts: the goal-owned
	// session as producer, an `owner:` liveness ref, the helper's dedup-key shape,
	// the run-it/decline options, and the payload built exactly as renderPayload
	// builds it. The helper stamps every card with `risk: risk`.
	pushApprove := func(
		store pkg.AttentionStore,
		command string,
		risk pkg.Risk,
		dedup pkg.DedupKey,
	) *pkg.Item {
		expires := now.Add(libtime.Duration(2 * 60 * 60 * 1e9))
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(approveWorkerSession),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:" + approveWorkerSession),
			DedupKey:        dedup,
			InterruptClass:  pkg.ApproveInterruptClass,
			Risk:            risk,
			Payload:         approveCardPayload(command, approveCardCwd, ""),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "run it", Recommended: true},
				{Label: "no"},
			},
			ExpiresAt: &expires,
		})
		Expect(err).To(BeNil())
		return item
	}

	// Reproduction. The classifier stub rates every command manager — the
	// measured verdict of the pre-fix classifier for the own-daemon command — and
	// the card carries the `risk: risk` the approve-run helper stamps. On the
	// pre-fix commit the card is stored at `goal:Some Goal`; the risk-class rule
	// keeps it with the operator.
	Describe("a risk-class own-daemon install card targets the operator", func() {
		It("targets the operator for an attention-controller upgrade", func() {
			tierer := &managerTierer{}
			item := pushApprove(
				buildStore(tierer),
				ownDaemonUpgradeAttentionController,
				pkg.ElevatedRisk,
				"own-daemon-upgrade-attention-controller",
			)

			Expect(item.Target).To(Equal(pkg.OperatorTarget))
			Expect(item.Target.IsOperator()).To(BeTrue())
			Expect(item.EscalateAt).To(BeNil(), "the operator is terminal")
			Expect(item.RoutingReason).To(Equal(pkg.RoutingReasonApproveRiskClass))
			Expect(tierer.seen).To(BeEmpty(),
				"the risk-class rule decides before the classifier is consulted")
		})

		It("targets the operator for a claude-wrapper upgrade", func() {
			item := pushApprove(
				buildStore(&managerTierer{}),
				ownDaemonUpgradeClaudeWrapper,
				pkg.ElevatedRisk,
				"own-daemon-upgrade-claude-wrapper",
			)

			Expect(item.Target).To(Equal(pkg.OperatorTarget))
			Expect(item.EscalateAt).To(BeNil())
		})

		It("refuses a manager answer on the risk-class card", func() {
			store := buildStore(&managerTierer{})
			item := pushApprove(
				store,
				ownDaemonUpgradeAttentionController,
				pkg.ElevatedRisk,
				"own-daemon-upgrade-answer-refused",
			)

			_, answerErr := store.Answer(ctx, item.ItemID, "manager", "", "", nil, nil, nil)
			Expect(answerErr).ToNot(BeNil())
		})
	})

	// Classifier path: with the new operator-only form the classifier
	// rates the own-daemon commands operator and the store sends the card to the
	// operator even without a risk declaration. The controls keep their
	// pre-existing tier and their manager target.
	Describe("the classifier form routes own-daemon installs to the operator", func() {
		It("targets the operator when the classifier rates the command operator", func() {
			tierer := &approveTier{operatorForms: []string{
				ownDaemonUpgradeAttentionController,
				ownDaemonUpgradeClaudeWrapper,
			}}
			store := buildStore(tierer)

			item := pushApprove(
				store,
				ownDaemonUpgradeAttentionController,
				"",
				"own-daemon-classifier-operator",
			)

			Expect(item.Target).To(Equal(pkg.OperatorTarget))
			Expect(item.EscalateAt).To(BeNil())
			Expect(tierer.seen).To(Equal([]string{"Bash: " + ownDaemonUpgradeAttentionController}))
		})

		DescribeTable("control commands keep the manager target",
			func(command, dedup string) {
				tierer := &approveTier{operatorForms: []string{ownDaemonUpgradeAttentionController}}
				store := buildStore(tierer)

				item := pushApprove(store, command, "", pkg.DedupKey(dedup))

				Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
				Expect(item.Target.IsOperator()).To(BeFalse())
				Expect(item.EscalateAt).ToNot(BeNil())
			},
			Entry("brew info only reads", "brew info attention-controller", "control-brew-info"),
			Entry(
				"a Homebrew install of another cask",
				"brew install --cask firefox",
				"control-brew-other-cask",
			),
			Entry("harmless read-only command", "ls -la", "control-read-only"),
		)
	})

	// The real classifier, per operator-only form. Skipped when claude-wrapper is
	// not installed (CI has no marketplace clone); this is the classifier-named
	// evidence on the operator's machine.
	DescribeTable(
		"the real classifier rates the own-daemon installs operator",
		func(command, wantTier string, wantOperator bool) {
			tierer := pkg.NewDefaultPermissionTierer("")
			if tierer == nil {
				Skip(
					"claude-supervisor permission classifier absent; cannot drive the real classifier",
				)
			}
			tier, err := tierer.ClassifyPayload(ctx, "Bash: "+command)
			Expect(err).To(BeNil())
			Expect(tier).To(Equal(wantTier), "classifier tier for %q", command)

			store := buildStore(tierer)
			item := pushApprove(store, command, "", pkg.DedupKey("real-own-daemon-"+command))

			if wantOperator {
				Expect(item.Target).To(Equal(pkg.OperatorTarget))
				Expect(item.EscalateAt).To(BeNil())
			} else {
				Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
				Expect(item.EscalateAt).ToNot(BeNil())
			}
		},
		Entry(
			"upgrade attention-controller",
			ownDaemonUpgradeAttentionController,
			pkg.RoutineBashTierOperator,
			true,
		),
		Entry(
			"upgrade claude-wrapper",
			ownDaemonUpgradeClaudeWrapper,
			pkg.RoutineBashTierOperator,
			true,
		),
		Entry(
			"install attention-controller",
			ownDaemonInstallAttentionController,
			pkg.RoutineBashTierOperator,
			true,
		),
		Entry(
			"reinstall claude-wrapper",
			ownDaemonReinstallClaudeWrapper,
			pkg.RoutineBashTierOperator,
			true,
		),
		Entry(
			"brew info control",
			"brew info attention-controller",
			pkg.RoutineBashTierManager,
			false,
		),
		Entry(
			"other cask control",
			"brew install --cask firefox",
			pkg.RoutineBashTierManager,
			false,
		),
		Entry("read-only control", "ls -la", pkg.RoutineBashTierAllowlist, false),
	)
})
