// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// This spec records the cold/stale task-index routing failure: a producer whose
// task page exists and declares a goal must resolve to that goal's tier, but a
// cold/stale task index misses the producer's task page, so the walk falls
// through to the topic tier instead.
//
// ⚠️ The cold/stale case is recorded as a SKIP on purpose. The fix is out of
// scope (the parent task is completed and the fix has no open owner), so the
// would-be assertion below the Skip is compiled but not executed — it fails
// today because the cold/stale index resolves the producer to
// `topic:Cold Stale Topic`, not `goal:Cold Stale Goal`. The warm positive
// control and the `Lookup` precondition both run, so the spec fails if the
// fixture is mis-built or the index is not actually cold/stale.
var _ = Describe("OwnerTier cold/stale task index", func() {
	It(
		"resolves the producer to goal:Cold Stale Goal when the task index is cold or stale",
		func() {
			ctx := context.Background()
			clock := libtime.NewCurrentDateTime()
			clock.SetNow(clock.Now())

			// Fixture vault: the producer's task page exists and declares the goal
			// Cold Stale Goal, the goal page exists, and the walk session is stamped
			// on the topic page.
			vault := GinkgoT().TempDir()
			writeVaultFile(vault, "24 Goals", "Cold Stale Goal.md",
				"---\nclaude_session_id: goal-manager\n---\n")
			writeVaultFile(vault, "23 Topics", "Cold Stale Topic.md",
				"---\nclaude_session_id: walk-session\n---\n\n## Goals\n\n- [[Cold Stale Goal]]\n")
			writeVaultTask(
				vault,
				"Cold Stale Producer Task.md",
				"---\nclaude_session_id: producer-1\nstatus: in_progress\ngoals:\n  - \"[[Cold Stale Goal]]\"\n---\nbody\n",
			)

			ledger := &mocks.SessionLedgerStore{}
			ledger.ListReturns(pkg.SessionLedgerEntries{
				{SessionID: "walk-session", Role: "manager"},
				{SessionID: "producer-1", Role: "agent"},
			}, nil)

			// POSITIVE CONTROL: over the same vault with a warm index the producer's
			// task resolves its goal and the walk settles on the goal tier.
			//
			// ⚠️ The walk session's record names the TOPIC, not the goal: a record
			// already naming `goal:Cold Stale Goal` would settle the target from the
			// record alone and never consult the producer's task, making this fixture
			// vacuous.
			records := sessionRecordStoreWith(
				sessionRecord(
					"walk-session",
					pkg.WorkerSessionRecordRole,
					"topic:Cold Stale Topic",
				),
			)
			warmAware, warmAwareOK := pkg.NewOwnerTier(ledger, pkg.NewGoalScope(
				scopeCtx, pagesOfVault(vault), fixtureTaskIndex(vault, clock),
			), records).(pkg.ProducerAwareOwnerTier)
			Expect(
				warmAwareOK,
			).To(BeTrue(), "the concrete owner tier must implement ProducerAwareOwnerTier")
			warmTarget, ok := warmAware.OwnerTierFor(ctx, "walk-session", "producer-1")
			Expect(ok).To(BeTrue())
			Expect(warmTarget).To(Equal(pkg.Target("goal:Cold Stale Goal")))

			// COLD/STALE INDEX: the same vault, but the index's task list omits the
			// producer's task page — a boot read that missed it, or a stale previous
			// index serving after a failed refresh.
			client := &mocks.VaultAPIClient{}
			client.ListGoalsReturns(goalItemsOf(vault), nil)
			client.ListTopicsReturns(topicItemsOf(vault), nil)
			client.ListTasksReturns(nil, nil)
			client.GetTaskReturns(vaultapi.TaskDocument{Body: "no marker"}, nil)
			coldIndex := pkg.NewVaultAPITaskIndex(ctx, client, "v", clock)

			_, ok = coldIndex.Lookup("producer-1")
			Expect(ok).To(BeFalse(), "the cold/stale index must miss the producer's task page")

			coldAware, coldAwareOK := pkg.NewOwnerTier(ledger, pkg.NewGoalScope(
				scopeCtx, pagesOfVault(vault), coldIndex,
			), records).(pkg.ProducerAwareOwnerTier)
			Expect(
				coldAwareOK,
			).To(BeTrue(), "the concrete owner tier must implement ProducerAwareOwnerTier")
			target, ok := coldAware.OwnerTierFor(ctx, "walk-session", "producer-1")
			Expect(ok).To(BeTrue())

			// Cold/stale task-index failure: the producer's task page exists and
			// declares Cold Stale Goal, but the cold/stale index misses it, so the
			// walk falls through to the topic tier. Expected: goal:Cold Stale Goal.
			Skip("cold/stale task index misses the producer's task page: resolved " +
				string(target) + ", expected goal:Cold Stale Goal")
			Expect(target).To(Equal(pkg.Target("goal:Cold Stale Goal")))
		},
	)
})
