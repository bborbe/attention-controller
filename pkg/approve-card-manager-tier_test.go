// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"strings"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

const (
	// approveWorkerSession is the session the approve-run helper posts from.
	approveWorkerSession = "worker-1"
	// approveCardCwd is the working directory the helper writes on the card.
	approveCardCwd = "/Users/example/workspace/attention-controller"

	// routineCommand is a command the classifier rates at the manager tier, so a
	// card carrying it may reach the manager that owns the session.
	routineCommand = `git commit -am "fix: x"`
	// forcePushCommand and kubectlDeleteCommand are two independent
	// operator-only forms. The carve-out is pinned against both so it cannot be
	// satisfied by a single hardcoded string.
	forcePushCommand     = "git push --force origin master"
	kubectlDeleteCommand = "kubectl delete pod worker-1"
)

// approveCardPayload rebuilds the payload cmd/approve-run's `renderPayload`
// writes: an optional reason, a blank line, the fenced command, a blank line,
// then the cwd line.
//
// It is a local mirror because `renderPayload` lives in package main and is not
// importable. The mismatch spec round-trips `pkg.ParseApprovePayload` against it,
// so the mirror cannot drift from the format the parser reads without failing.
func approveCardPayload(command, cwd, reason string) pkg.Payload {
	head := ""
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		head = trimmed + "\n\n"
	}
	return pkg.Payload(head + "```\n" + command + "\n```\n\ncwd: `" + cwd + "`")
}

// approveTierOperatorForms is the operator set these specs script the classifier
// with. It deliberately includes the PROSE word "deploy": a store that handed
// the classifier the card's reason instead of its fenced command would then rate
// a routine command operator, and the reason-prose mismatch spec fails.
var approveTierOperatorForms = []string{"force", "kubectl delete", "deploy"}

// approveTier is a PermissionTierer that rates a payload by the operator-only
// command forms it carries, and records every payload it was handed.
//
// ⚠️ The recording is what makes the mismatch invariant testable: the store must
// hand it `Bash: <the fenced command>`, never the card's whole payload. A stub
// that only returned a verdict would pass whether the store rated the command or
// the prose around it.
type approveTier struct {
	operatorForms []string
	seen          []string
}

func (t *approveTier) ClassifyPayload(_ context.Context, payload string) (string, error) {
	t.seen = append(t.seen, payload)
	for _, form := range t.operatorForms {
		if strings.Contains(payload, form) {
			return pkg.RoutineBashTierOperator, nil
		}
	}
	return pkg.RoutineBashTierManager, nil
}

var _ pkg.PermissionTierer = (*approveTier)(nil)

// An `approve`-class card is posted by the `attention-controller-approve-run`
// helper and carries the exact command the operator is asked to run. It used to
// be operator-tier unconditionally; it is now tiered by that command, so a
// routine command reaches the manager that owns the session while an
// operator-only one still stops at the operator.
//
// ⚠️ Every spec below drives the real `store.Push` → `resolveTarget` path. A
// hand-built Item would test the answer gate without testing that the card was
// routed there in the first place.
var _ = Describe("approve card tiering by its fenced command", func() {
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

	// liveGoalOwner is a session with a live manager above it: worker-1 is
	// structurally owned by the goal "Some Goal", the tier resolveTarget falls
	// through to once the card's command rates at manager.
	liveGoalOwner := func() pkg.OwnerTier {
		return pkg.NewOwnerTier(pkg.NewSessionLedgerStore(db), &stubGoalScope{
			subjects: map[string]stubSubject{
				approveWorkerSession: {goal: "Some Goal", ok: true},
			},
		}, sessionRecordStoreWith(sessionRecord(approveWorkerSession, pkg.WorkerSessionRecordRole, "goal:Some Goal")))
	}

	// noLiveOwner is the store-side resolver that cannot name a tier for the
	// session — "no live manager above it", as resolveTarget sees it. Its
	// `false` sends the store to UndeterminedTarget, which is the operator.
	noLiveOwner := func() pkg.OwnerTier {
		return fakeOwnerTier{targets: map[string]pkg.Target{}}
	}

	// buildStore wires the store with the injected clock the escalate_at spec
	// reads, and with an explicit tierer — nil is the "no classifier attached"
	// case, not an unwired one.
	buildStore := func(ownerTier pkg.OwnerTier, tierer pkg.PermissionTierer) pkg.AttentionStore {
		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(ownerTier),
			pkg.WithPermissionTier(tierer),
		)
	}

	// pushApprove posts the card the approve-run helper posts: the session as
	// producer, an `owner:` liveness ref, the helper's dedup-key shape, the
	// run-it/decline options, and a payload built exactly as renderPayload builds
	// it.
	pushApprove := func(
		store pkg.AttentionStore,
		command string,
		reason string,
		dedup pkg.DedupKey,
	) *pkg.Item {
		expires := now.Add(libtime.Duration(2 * 60 * 60 * 1e9))
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(approveWorkerSession),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:" + approveWorkerSession),
			DedupKey:        dedup,
			InterruptClass:  pkg.ApproveInterruptClass,
			Payload:         approveCardPayload(command, approveCardCwd, reason),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "run it", Recommended: true},
				{Label: "decline"},
			},
			ExpiresAt: &expires,
		})
		Expect(err).To(BeNil())
		return item
	}

	// SC2 — a routine approve card reaches the manager that owns the session,
	// and that manager may answer it. Before the change every approve card was
	// operator-tier, so both assertions failed on the same card.
	Describe("SC2 a routine command reaches the manager", func() {
		It("targets the goal manager and rates the fenced command", func() {
			tierer := &approveTier{operatorForms: approveTierOperatorForms}
			store := buildStore(liveGoalOwner(), tierer)

			item := pushApprove(store, routineCommand, "", "approve-routine")

			Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
				"a routine approve card must reach the manager that owns the session")
			Expect(string(item.Target)).To(HavePrefix(pkg.GoalTargetPrefix))
			Expect(item.Target.IsOperator()).To(BeFalse())
			Expect(tierer.seen).To(Equal([]string{"Bash: " + routineCommand}),
				"the store must rate the fenced command, not the card's prose")
		})

		It("lets the manager answer the card without an operator-tier refusal", func() {
			tierer := &approveTier{operatorForms: approveTierOperatorForms}
			store := buildStore(liveGoalOwner(), tierer)
			item := pushApprove(store, routineCommand, "", "approve-routine-answer")

			answered, err := store.Answer(
				ctx,
				item.ItemID,
				"manager",
				"",
				"",
				&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "run it"},
				nil,
				nil,
			)
			Expect(errors.Is(err, pkg.ErrOperatorTierLowerArm)).To(BeFalse(),
				"a manager owns this card, so its answer is not a lower-arm breach")
			Expect(err).To(BeNil())
			Expect(answered.AnsweredBy).To(Equal("manager"))
		})

		It("refuses the manager closing the card unanswered", func() {
			// ⚠️ The manager OWNS this card and may ANSWER it — that is the spec
			// above, and it stays. Closing it is not settling it: the close route's
			// arm-caused write records no answer, so it would acknowledge a live
			// question out of existence. The refusal is the unanswered-question
			// rule, deliberately NOT the operator-tier one: the manager is not a
			// lower arm on this card, it is simply not entitled to retire the
			// question without answering it.
			tierer := &approveTier{operatorForms: approveTierOperatorForms}
			store := buildStore(liveGoalOwner(), tierer)
			item := pushApprove(store, routineCommand, "", "approve-routine-close")

			_, err := store.Close(ctx, item.ItemID, "manager", nil)
			Expect(errors.Is(err, pkg.ErrOperatorTierLowerArm)).To(BeFalse())
			Expect(errors.Is(err, pkg.ErrUnansweredQuestionClose)).To(BeTrue())
			stored, getErr := store.Get(ctx, item.ItemID)
			Expect(getErr).To(BeNil())
			Expect(stored.State).To(Equal(pkg.OpenState))
		})
	})

	// SC3 — the carve-out: an operator-only command keeps the card with the
	// operator, and the operator gate still refuses a manager's arm.
	DescribeTable(
		"SC3 an operator-only command stays with the operator",
		func(command string, dedup pkg.DedupKey) {
			tierer := &approveTier{operatorForms: approveTierOperatorForms}
			store := buildStore(liveGoalOwner(), tierer)

			item := pushApprove(store, command, "", dedup)

			Expect(item.Target).To(Equal(pkg.OperatorTarget),
				"a manager must never absorb a card the classifier reserved for the operator")
			Expect(item.Target.IsOperator()).To(BeTrue())
			Expect(item.EscalateAt).To(BeNil(), "the operator is terminal")
			Expect(tierer.seen).To(BeEmpty(),
				"the operator-word rule decides before the classifier is consulted")

			_, answerErr := store.Answer(ctx, item.ItemID, "manager", "", "", nil, nil, nil)
			Expect(errors.Is(answerErr, pkg.ErrOperatorTierLowerArm)).To(BeTrue())

			_, closeErr := store.Close(ctx, item.ItemID, "manager", nil)
			Expect(errors.Is(closeErr, pkg.ErrOperatorTierLowerArm)).To(BeTrue())
		},
		Entry("force push", forcePushCommand, pkg.DedupKey("approve-operator-force-push")),
		Entry(
			"kubectl delete",
			kubectlDeleteCommand,
			pkg.DedupKey("approve-operator-kubectl-delete"),
		),
	)

	// THE MISMATCH INVARIANT — the tier comes from the fenced command and from
	// nothing else. A card that was tiered on its reason text while a different
	// command ran is exactly the drift this change must make impossible.
	Describe("the tier comes from the fenced command, never the prose", func() {
		It("never routes an operator-tier command to the manager on a benign reason", func() {
			tierer := &approveTier{operatorForms: approveTierOperatorForms}
			store := buildStore(liveGoalOwner(), tierer)

			item := pushApprove(
				store, forcePushCommand, "routine cleanup", "mismatch-benign-reason",
			)

			Expect(item.Target).To(Equal(pkg.OperatorTarget),
				"a benign reason must not soften an operator-tier command")
			Expect(item.Target.IsOperator()).To(BeTrue())
			Expect(tierer.seen).To(BeEmpty(),
				"the operator-word rule decides from the fenced command alone")
		})

		It("never routes a routine command to the operator on an alarming reason", func() {
			tierer := &approveTier{operatorForms: approveTierOperatorForms}
			store := buildStore(liveGoalOwner(), tierer)

			item := pushApprove(
				store, routineCommand, "deploy prod to production", "mismatch-alarming-reason",
			)

			Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
				"the reason's operator words must not steal the tier from a routine command")
			Expect(tierer.seen).To(Equal([]string{"Bash: " + routineCommand}))
		})
	})

	Describe("ParseApprovePayload", func() {
		It("round-trips the command and cwd renderPayload writes", func() {
			payload := approveCardPayload(routineCommand, approveCardCwd, "routine cleanup")

			command, cwd, ok := pkg.ParseApprovePayload(payload)

			Expect(ok).To(BeTrue())
			Expect(command).To(Equal(routineCommand))
			Expect(cwd).To(Equal(approveCardCwd))
			Expect(string(payload)).To(HavePrefix("routine cleanup\n\n```\n"),
				"the fixture must have the shape renderPayload writes")
		})

		It("returns the fenced command, not the reason, on an operator-tier payload", func() {
			payload := approveCardPayload(forcePushCommand, approveCardCwd, "routine cleanup")

			command, _, ok := pkg.ParseApprovePayload(payload)

			Expect(ok).To(BeTrue())
			Expect(command).To(Equal(forcePushCommand))
			Expect(command).NotTo(ContainSubstring("routine cleanup"))
		})

		It("returns no cwd when the payload carries none", func() {
			command, cwd, ok := pkg.ParseApprovePayload(
				pkg.Payload("```\n" + routineCommand + "\n```"),
			)

			Expect(ok).To(BeTrue())
			Expect(command).To(Equal(routineCommand))
			Expect(cwd).To(BeEmpty())
		})

		It("reports no command for a payload without a fence", func() {
			_, _, ok := pkg.ParseApprovePayload(pkg.Payload("open the PR?"))

			Expect(ok).To(BeFalse())
		})
	})

	// SC4a — no live manager: the card falls to the operator, not to nobody.
	It("SC4a targets the operator when no live manager owns the session", func() {
		tierer := &approveTier{operatorForms: approveTierOperatorForms}
		store := buildStore(noLiveOwner(), tierer)

		item := pushApprove(store, routineCommand, "", "approve-no-owner")

		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.Target.IsOperator()).To(BeTrue())
		Expect(item.EscalateAt).To(BeNil(), "the operator is terminal")
	})

	// SC4b — silence escalates: a manager-targeted card carries the goal
	// window's deadline, one GoalTierWindow after the push.
	It("SC4b stores escalate_at one goal window after the push", func() {
		tierer := &approveTier{operatorForms: approveTierOperatorForms}
		store := buildStore(liveGoalOwner(), tierer)

		item := pushApprove(store, routineCommand, "", "approve-escalate")

		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(item.EscalateAt).ToNot(BeNil())
		Expect(item.EscalateAt.Time()).To(Equal(now.Time().Add(pkg.GoalTierWindow)))
	})

	// The permission path is untouched: an approve-class card answered through a
	// permission gate is still tiered by its own payload, never by a fenced
	// command it does not carry. A build that caught it in the approve branch
	// would find no fence and send every held gate to the operator.
	It("leaves a manager-tier permission card on its owner, off the approve branch", func() {
		tierer := &approveTier{operatorForms: approveTierOperatorForms}
		store := buildStore(liveGoalOwner(), tierer)
		payload := "Bash: ls -la"

		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(approveWorkerSession),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + approveWorkerSession),
			DedupKey:        "permission-approve-class",
			InterruptClass:  pkg.ApproveInterruptClass,
			Payload:         pkg.Payload(payload),
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())

		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
			"a permission gate keeps its own tiering path, not the approve branch")
		Expect(item.EscalateAt).ToNot(BeNil())
		Expect(tierer.seen).To(Equal([]string{payload}),
			"the permission path rates the card's payload verbatim")
	})

	// Fail-closed: with no classifier attached, the store cannot tell a routine
	// command from an operator-only one, so the card stays with the operator.
	It("targets the operator when no classifier is attached", func() {
		store := buildStore(liveGoalOwner(), nil)

		item := pushApprove(store, routineCommand, "", "approve-no-classifier")

		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"an absent verdict is the operator direction")
		Expect(item.Target.IsOperator()).To(BeTrue())
		Expect(item.EscalateAt).To(BeNil())
	})

	// SC3, the pre-change reading as the expected value — the REAL classifier,
	// per operator-only form it names. The census of 2026-12-04T15:10Z rated
	// every `command-approval:` card before the approve-tier change and all 471
	// targeted `operator`; this table re-rates one representative command per
	// form and asserts the store still sends each to the operator, with the
	// manager's answer refused.
	//
	// ⚠️ Skipped when the claude-supervisor classifier is absent (a CI runner has
	// no marketplace clone). The scripted table above is the CI-runnable
	// structural pin; this one is the classifier-named evidence.
	DescribeTable(
		"SC3 an operator-only command stays with the operator (real classifier)",
		func(command, form string) {
			tierer := pkg.NewDefaultPermissionTierer("")
			if tierer == nil {
				Skip(
					"claude-supervisor permission classifier absent; cannot drive the per-form carve-out",
				)
			}
			// The pre-change reading: this command is operator-tier.
			tier, err := tierer.ClassifyPayload(ctx, "Bash: "+command)
			Expect(err).To(BeNil())
			Expect(tier).To(Equal(pkg.RoutineBashTierOperator),
				"pre-change reading for form %s", form)

			store := buildStore(liveGoalOwner(), tierer)
			item := pushApprove(store, command, "", pkg.DedupKey("approve-real-"+form))

			// After the change the target is unchanged: the operator.
			Expect(item.Target).To(Equal(pkg.OperatorTarget),
				"form %s: an operator-only command must not reach the manager", form)
			Expect(item.Target.IsOperator()).To(BeTrue())
			Expect(item.EscalateAt).To(BeNil(), "the operator is terminal")

			_, answerErr := store.Answer(ctx, item.ItemID, "manager", "", "", nil, nil, nil)
			Expect(errors.Is(answerErr, pkg.ErrOperatorTierLowerArm)).To(BeTrue(),
				"form %s: a manager must not answer an operator-only card", form)
		},
		Entry("prod deploy / make apply", "make apply", "prod"),
		Entry("admin merge", "gh pr merge 12 --admin", "merge-to-protected"),
		Entry("secret-touching", "teamvault show my-secret", "secret"),
		Entry("force push", "git push --force origin master", "force-push/ref-delete"),
		Entry("cluster mutation", "kubectl delete pod worker-1", "cluster-unknown-env"),
		Entry(
			"service restart",
			"launchctl kickstart -k gui/501/com.github.bborbe.attention-controller",
			"service-restart",
		),
		Entry("publish", "docker push bborbe/x:1.0", "publish"),
		Entry("remote host", "ssh prod-host uptime", "remote-host"),
	)
})
