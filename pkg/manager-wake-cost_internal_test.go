// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// recordingProvenanceResolver records each Resolve call's items so a spec can
// assert the wake pass resolves only the items a wake line is built for.
type recordingProvenanceResolver struct {
	calls []Items
}

func (r *recordingProvenanceResolver) Resolve(_ context.Context, items Items) Provenances {
	r.calls = append(r.calls, items)
	resolved := make(Provenances, len(items))
	for _, item := range items {
		resolved[item.ItemID] = Provenance{SessionName: "name-" + string(item.ItemID)}
	}
	return resolved
}

var _ = Describe("wake pass cost caches", func() {
	It("ResolvesProvenanceOnlyForTheItemsAskedAndCachesThemPerPass", func() {
		resolver := &recordingProvenanceResolver{}
		pass := &wakePass{
			job: &managerWakeJob{provenance: resolver},
			ctx: context.Background(),
		}
		item1 := Item{ItemID: "item-1"}
		item2 := Item{ItemID: "item-2"}

		got := pass.provenanceFor(Items{item1})
		Expect(resolver.calls).To(HaveLen(1))
		Expect(resolver.calls[0]).To(HaveLen(1))
		Expect(resolver.calls[0][0].ItemID).To(Equal(ItemID("item-1")))
		Expect(got[ItemID("item-1")].SessionName).To(Equal("name-item-1"))

		got = pass.provenanceFor(Items{item1, item2})
		Expect(resolver.calls).To(HaveLen(2))
		Expect(resolver.calls[1]).To(HaveLen(1))
		Expect(resolver.calls[1][0].ItemID).To(Equal(ItemID("item-2")))
		Expect(got[ItemID("item-2")].SessionName).To(Equal("name-item-2"))

		pass.provenanceFor(Items{item1, item2})
		Expect(resolver.calls).To(HaveLen(2), "a cached item was resolved again")
	})

	It("ScansTheLedgerOncePerManagerPerPass", func() {
		pass := &wakePass{
			ctx: context.Background(),
			owners: map[string]SessionLedgerEntry{
				"mgr-1":  {SessionID: "mgr-1", Role: managerLedgerRole},
				"child1": {SessionID: "child1", SpawnerSessionID: "mgr-1"},
			},
			trackedCache: map[string][]string{},
		}

		first := pass.trackedFor("mgr-1")
		Expect(first).To(Equal([]string{"child1", "mgr-1"}))

		pass.owners["child2"] = SessionLedgerEntry{SessionID: "child2", SpawnerSessionID: "mgr-1"}
		second := pass.trackedFor("mgr-1")
		Expect(
			second,
		).To(Equal([]string{"child1", "mgr-1"}), "the ledger was rescanned within the pass")
	})

	It("CachesTheLedgerMapsWithinTheTTLAndRefreshesAfter", func() {
		now := libtime.DateTime(stdtime.Date(2026, 12, 17, 11, 0, 0, 0, stdtime.UTC))
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return now
		})
		ledger := &fakeLedger{entries: SessionLedgerEntries{
			{SessionID: "mgr-1", Role: managerLedgerRole},
			{SessionID: "child1", SpawnerSessionID: "mgr-1"},
		}}
		job := &managerWakeJob{ledger: ledger, currentDateTimeGetter: clock}

		owners, children, err := job.ledgerMaps(context.Background())
		Expect(err).To(BeNil())
		Expect(owners).To(HaveKey("child1"))
		Expect(children["mgr-1"]).To(Equal([]string{"child1"}))

		ledger.entries = append(
			ledger.entries,
			SessionLedgerEntry{SessionID: "child2", SpawnerSessionID: "mgr-1"},
		)
		_, children, err = job.ledgerMaps(context.Background())
		Expect(err).To(BeNil())
		Expect(children["mgr-1"]).To(Equal([]string{"child1"}),
			"the ledger was re-read inside the TTL")

		now = now.Add(libtime.Duration(managerWakeLedgerTTL + stdtime.Second))
		_, children, err = job.ledgerMaps(context.Background())
		Expect(err).To(BeNil())
		Expect(children["mgr-1"]).To(Equal([]string{"child1", "child2"}),
			"the ledger cache did not refresh after the TTL")
	})

	It("PrunesWakeEventsAtMostOncePerWakePruneInterval", func() {
		now := libtime.DateTime(stdtime.Date(2026, 12, 17, 12, 0, 0, 0, stdtime.UTC))
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return now
		})
		store := &countingPruneStore{}
		job := &managerWakeJob{store: store, currentDateTimeGetter: clock}

		job.pruneWakeEvents(context.Background())
		Expect(store.calls).To(Equal(1), "the first pass must prune")

		now = now.Add(libtime.Duration(5 * stdtime.Second))
		job.pruneWakeEvents(context.Background())
		Expect(store.calls).To(Equal(1), "a pass inside the interval must not re-walk")

		now = now.Add(libtime.Duration(30 * stdtime.Second))
		job.pruneWakeEvents(context.Background())
		Expect(store.calls).To(Equal(2), "the prune must run again after the interval")
	})
})

// countingPruneStore counts PruneWakeEvents calls; the other AttentionStore
// methods are unreachable from pruneWakeEvents and are satisfied by the embedded
// interface.
type countingPruneStore struct {
	AttentionStore
	calls int
}

func (c *countingPruneStore) PruneWakeEvents(
	_ context.Context,
	_ libtime.DateTime,
) (int, error) {
	c.calls++
	return 0, nil
}
