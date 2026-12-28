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
	// sunUpgradeCommand is the command card 15e69dd4… carried on 2026-12-08: the
	// private vault's sun upgrade script, run through `bash` with its output
	// redirected. It carries NO operator word — `upgrade-sun.sh` names no prod
	// target, no deploy verb and no other `OperatorTierWords` term — so the
	// operator-word rule cannot be what reserves it.
	sunUpgradeCommand = "bash /Users/example/Obsidian/private-personal/.claude/scripts/upgrade-sun.sh > /tmp/upgrade-sun-2026-12.log 2>&1"

	// pythonScriptCommand is the same class through a different interpreter, so
	// the predicate cannot be satisfied by one hardcoded `bash` prefix.
	pythonScriptCommand = "python3 /tmp/reconcile.py --dry-run"

	// pathScriptCommand is a path script with no interpreter word at all: the
	// executable bit is the only thing that makes it code.
	//
	// ⚠️ The filename must carry no `OperatorTierWords` term. `release.sh` would
	// match the word `release` and route to the operator for that reason, so the
	// spec would pass without the script-file rule existing at all.
	pathScriptCommand = "./hack/precommit.sh"

	// scriptFileControlCommand is the SC2 control: a manager-answerable command
	// that runs no script file, so the fix must leave it with the structural
	// owner rather than sweeping every approve card to the operator.
	scriptFileControlCommand = "git status --short"
)

// An `approve` card carrying a script-file command is the residual the
// operator-word rule does not reach. The classifier rates `bash
// …/upgrade-sun.sh` at the manager tier ("no operator-only form in any
// segment"), so `resolveTarget` falls through to the producer's structural owner
// — but claude-supervisor's `gate-answer-check.py` refuses that same card in
// clause 3 with "Bash runs a script file — unseen code", because the command's
// body is code no check there has read. The store therefore sent the card to a
// tier that was forbidden to answer it, and the operator saw it only when the
// escalation window expired: measured on card 15e69dd4…, ten minutes hidden.
//
// ⚠️ The store's routing predicate must be at least as strict as the answer
// check's, never narrower. The two are one rule seen from two sides: a command
// whose body no check has read is not a command a manager may release, so it is
// the operator's from the moment it is stored.
//
// ⚠️ Every spec drives the real `store.Push` → `resolveTarget` path and asserts
// the FIRST stored target — the field escalation later moves.
var _ = Describe("an approve card carrying a script-file command", func() {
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
	// it trusts the classifier's manager verdict. It is the WRONG answer for a
	// script-file card, and it is what the pre-fix build stores.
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

	// SC1 — the measured card. `managerTierer` is the real classifier's verdict
	// for this command, so on the pre-fix build the card is stored at
	// `goal:Some Goal` and this spec fails on the target assertion.
	DescribeTable(
		"SC1 targets the operator for a script-file command carrying no operator word",
		func(command, dedup string) {
			item := push(buildStore(&managerTierer{}), command, dedup)

			Expect(item.Target).To(Equal(pkg.OperatorTarget),
				"a command whose body no answer-side check has read is the operator's, "+
					"never the manager that owns the session")
			Expect(item.Target.IsOperator()).To(BeTrue())
			Expect(item.EscalateAt).To(BeNil(),
				"the operator is terminal: there is no tier above it to climb to")
		},
		Entry("bash runs a script file with output redirected", sunUpgradeCommand, "script-bash"),
		Entry("python3 runs a script file", pythonScriptCommand, "script-python"),
		Entry("a bare path script", pathScriptCommand, "script-path"),
	)

	// SC2 control — the fix must not send every approve card to the operator. A
	// command that runs no script file keeps its structural owner AND its
	// escalate_at, so the assertion is two-sided: a store that answered `operator`
	// here would fail the target, and one that left escalate_at nil would fail the
	// deadline.
	It("SC2 control keeps the structural owner for a command that runs no script file", func() {
		item := push(buildStore(&managerTierer{}), scriptFileControlCommand, "script-control")

		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
			"a routine command still reaches the manager that owns the session")
		Expect(item.EscalateAt).ToNot(BeNil(),
			"a manager-tier card keeps its escalation deadline")
	})
})
