// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

const (
	// prodDeployCommand is the command card 41528a34… carried on 2026-12-08: a
	// prod deploy of the agent component through the private vault's publish
	// script. The Decision Table classes a prod deploy as `ask (card)`, and its
	// operator word is `prod`.
	prodDeployCommand = "/Users/example/Obsidian/private-personal/.claude/scripts/k8s-apply-publish.sh prod agent"

	// managerAnswerableCommand is a routine command carrying no operator word, so
	// a manager that owns the session may answer it.
	managerAnswerableCommand = `git commit -am "fix: x"`
)

// managerTierer rates every payload `manager` — the measured verdict the real
// classifier returns for prodDeployCommand (permission-tier.py, 2026-12-08:
// {"tier": "manager", "form": null, "reason": "no operator-only form in any
// segment"}). It is a stub, not the script: the spec must not depend on the
// marketplace clone being installed.
type managerTierer struct{ seen []string }

func (t *managerTierer) ClassifyPayload(_ context.Context, payload string) (string, error) {
	t.seen = append(t.seen, payload)
	return pkg.RoutineBashTierManager, nil
}

var _ pkg.PermissionTierer = (*managerTierer)(nil)

// undeterminedTierer is a classifier that cannot answer. A timeout, an unknown
// tier and an absent classifier all read as "the store does not know".
type undeterminedTierer struct{ tier string }

func (t undeterminedTierer) ClassifyPayload(_ context.Context, _ string) (string, error) {
	if t.tier != "" {
		return t.tier, nil
	}
	return "", errors.Errorf(context.Background(), "classifier class=timeout did not complete")
}

var _ pkg.PermissionTierer = (undeterminedTierer{})

// An `approve` card posted with `answer_mechanism=message` is tiered by the
// fenced command it carries. The classifier rates a prod deploy `manager`
// because it recognises `BRANCH=prod`, `-prod` paths and the kubectl wrappers
// but not a bare `prod` positional, so the store fell through to the structural
// owner and the card hopped goal → fleet → operator twelve minutes late.
//
// ⚠️ Every spec drives the real `store.Push` → `resolveTarget` path, and asserts
// the FIRST stored target — the field escalation later moves.
var _ = Describe("an approve card carrying an operator-word command", func() {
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

	// goalOwner is the store-side resolver: the session is structurally owned by
	// the goal "Some Goal", which is the tier resolveTarget falls through to when
	// it trusts the classifier's manager verdict.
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

	// push posts the card the approve-run helper posts: the goal-owned session as
	// producer, an `owner:` liveness ref, the run-it/decline options, and the
	// payload renderPayload writes.
	push := func(store pkg.AttentionStore, command, dedup string) *pkg.Item {
		expires := now.Add(libtime.Duration(2 * 60 * 60 * 1e9))
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(approveWorkerSession),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:" + approveWorkerSession),
			DedupKey:        pkg.DedupKey(dedup),
			InterruptClass:  pkg.ApproveInterruptClass,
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

	// SC1 + SC2 operator-only case. On the pre-fix commit the classifier's
	// `manager` verdict is trusted and the card is stored at `goal:Some Goal`.
	It("SC2 targets the operator for an operator-word command, not the goal manager", func() {
		tierer := &managerTierer{}
		item := push(buildStore(tierer), prodDeployCommand, "prod-deploy")

		Expect(tierer.seen).To(BeEmpty(),
			"the operator-word rule decides from the fenced command, before the classifier runs")
		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"a prod deploy is operator-only: it must not start at the producer's goal manager")
		Expect(item.Target.IsOperator()).To(BeTrue())
		Expect(item.EscalateAt).To(BeNil(), "the operator is terminal")
	})

	// An operator word ANYWHERE in the command is enough — including one inside a
	// quoted argument. That is deliberate and fail-safe: the rule can only move a
	// card toward the operator, and a command that mentions a secret or a prod
	// target is not one to delegate on a string match's finer reading. Pinned so
	// the behaviour is a decision, not an accident of the regex.
	It("SC2 sends a routine command with an incidental operator word to the operator", func() {
		tierer := &managerTierer{}
		item := push(buildStore(tierer), `git commit -am "rotate token"`, "incidental-word")

		Expect(tierer.seen).To(BeEmpty())
		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"a command naming an operator word is the operator's, however incidental")
		Expect(item.EscalateAt).To(BeNil())
	})

	// SC2 control case: the operator-word rule must not swallow a routine card.
	It("SC2 control keeps the structural owner for a manager-answerable command", func() {
		item := push(buildStore(&managerTierer{}), managerAnswerableCommand, "routine")

		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
			"a routine command still reaches the manager that owns the session")
		Expect(item.EscalateAt).ToNot(BeNil())
	})

	// SC3 — an undetermined class fails closed to the operator. Defaulting to the
	// structural owner on an unknown class is not a pass.
	DescribeTable(
		"SC3 fails closed to the operator when the class is undetermined",
		func(tierer pkg.PermissionTierer, command, dedup string) {
			item := push(buildStore(tierer), command, dedup)

			Expect(item.Target).To(Equal(pkg.OperatorTarget),
				"an undetermined class must never default to the structural owner")
			Expect(item.EscalateAt).To(BeNil())
		},
		Entry(
			"classifier errors",
			undeterminedTierer{},
			managerAnswerableCommand,
			"undetermined-error",
		),
		Entry(
			"classifier returns an unknown tier",
			undeterminedTierer{tier: "unrecognised"},
			managerAnswerableCommand,
			"undetermined-unknown",
		),
		Entry("no classifier attached", nil, managerAnswerableCommand, "undetermined-absent"),
		Entry(
			"operator-word command with a failing classifier",
			undeterminedTierer{},
			prodDeployCommand,
			"undetermined-prod",
		),
	)
})
