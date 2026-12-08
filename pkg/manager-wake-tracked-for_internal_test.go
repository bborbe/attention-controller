// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// An INTERNAL test, deliberately: `trackedFor` is unexported, and the claim is
// about which sessions one manager's pass observes — a `pkg_test` spec cannot
// reach it, and driving a whole pass would bury the one-line predicate under
// store, liveness and goal-scope fixtures.

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("wakePass.trackedFor", func() {
	// ⚠️ This is the regression. A manager row spawned by another manager is
	// tracked by BOTH before the fix: the spawner's trackedFor carries it, and
	// it carries itself. Both then hand the same `park:<sid>` to `retractPark`,
	// one closes the card and the other fails `transition closed -> closed`.
	It("does not track a child that is itself a manager", func() {
		pass := &wakePass{owners: map[string]SessionLedgerEntry{
			"parent": {SessionID: "parent", Role: managerLedgerRole},
			"childmgr": {
				SessionID:        "childmgr",
				Role:             managerLedgerRole,
				SpawnerSessionID: "parent",
			},
			"worker": {SessionID: "worker", Role: "agent", SpawnerSessionID: "parent"},
		}}

		Expect(pass.trackedFor("parent")).To(Equal([]string{"parent", "worker"}))
	})

	// The other half of the pair: the child manager still tracks itself, so the
	// park it owns is retracted exactly once.
	It("tracks its own session even when it was spawned by a manager", func() {
		pass := &wakePass{owners: map[string]SessionLedgerEntry{
			"parent": {SessionID: "parent", Role: managerLedgerRole},
			"childmgr": {
				SessionID:        "childmgr",
				Role:             managerLedgerRole,
				SpawnerSessionID: "parent",
			},
		}}

		Expect(pass.trackedFor("childmgr")).To(Equal([]string{"childmgr"}))
	})

	// A non-manager child keeps its spawner as the one manager that can withdraw
	// its park — the fix must not empty the tracked set for ordinary workers.
	It("still tracks a non-manager child", func() {
		pass := &wakePass{owners: map[string]SessionLedgerEntry{
			"parent": {SessionID: "parent", Role: managerLedgerRole},
			"worker": {SessionID: "worker", Role: "agent", SpawnerSessionID: "parent"},
		}}

		Expect(pass.trackedFor("parent")).To(Equal([]string{"parent", "worker"}))
	})
})
