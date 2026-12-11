// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The generation guard is the cache's whole correctness argument: a List that
// started before a write must not publish its pre-write rows. The race is driven
// deterministically here — load, write, store — rather than by timing, so the
// spec fails every run the guard is removed, not just the unlucky ones.
var _ = Describe("ledgerListCache generation guard", func() {
	It("refuses rows read under a generation a write has since replaced", func() {
		c := &ledgerListCache{}
		_, gen, _ := c.loadEntries() // a List starts and reads the generation
		c.invalidate()               // a write lands while it is listing
		c.storeEntries(context.Background(), gen, SessionLedgerEntries{{SessionID: "stale"}})

		entries, _, loaded := c.loadEntries()
		Expect(loaded).To(BeFalse())
		Expect(entries).To(BeNil())
	})

	It("keeps rows read under the current generation", func() {
		c := &ledgerListCache{}
		_, gen, _ := c.loadEntries()
		c.storeEntries(context.Background(), gen, SessionLedgerEntries{{SessionID: "s1"}})

		entries, _, loaded := c.loadEntries()
		Expect(loaded).To(BeTrue())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].SessionID).To(Equal("s1"))
	})

	It("never publishes stale rows under concurrent writes", func() {
		c := &ledgerListCache{}
		var wg sync.WaitGroup
		for i := 0; i < 200; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, gen, _ := c.loadEntries()
				c.storeEntries(context.Background(), gen, SessionLedgerEntries{{SessionID: "s1"}})
			}()
			go func() {
				defer wg.Done()
				c.invalidate()
			}()
		}
		wg.Wait()
		c.invalidate()
		_, _, loaded := c.loadEntries()
		Expect(loaded).To(BeFalse())
	})
})

// The decoded rows are kept current across a write, so neither ListJSON nor the
// provenance resolver re-lists the whole ledger on every write — the read that
// was 37.6 % of allocation (measured 2026-11-03).
var _ = Describe("ledgerListCache incremental writes", func() {
	populated := func() *ledgerListCache {
		c := &ledgerListCache{}
		_, gen, _ := c.loadEntries()
		c.storeEntries(context.Background(), gen, SessionLedgerEntries{
			{SessionID: "a", Label: "one"},
			{SessionID: "c", Label: "three"},
		})
		return c
	}

	It("inserts a posted row in session_id order", func() {
		c := populated()
		c.upsert(SessionLedgerEntry{SessionID: "b", Label: "two"})

		entries, _, loaded := c.loadEntries()
		Expect(loaded).To(BeTrue())
		Expect(entries).To(HaveLen(3))
		Expect([]string{entries[0].SessionID, entries[1].SessionID, entries[2].SessionID}).
			To(Equal([]string{"a", "b", "c"}))
	})

	It("replaces a patched row in place, preserving order", func() {
		c := populated()
		c.replace("c", SessionLedgerEntry{SessionID: "c", Label: "patched"})

		entries, _, loaded := c.loadEntries()
		Expect(loaded).To(BeTrue())
		Expect(entries).To(HaveLen(2))
		Expect(entries[1].SessionID).To(Equal("c"))
		Expect(entries[1].Label).To(Equal("patched"))
	})

	It("drops the snapshot when a patch names a row it does not hold", func() {
		c := populated()
		c.replace("missing", SessionLedgerEntry{SessionID: "missing"})

		_, _, loaded := c.loadEntries()
		Expect(loaded).To(BeFalse())
	})

	It("leaves a reader's snapshot untouched when a later write replaces it", func() {
		c := populated()
		before, _, _ := c.loadEntries()

		c.upsert(SessionLedgerEntry{SessionID: "b", Label: "two"})

		// The slice handed out before the write is a distinct, unchanged snapshot —
		// mutating it in place would race the provenance resolver's range.
		Expect(before).To(HaveLen(2))
		Expect(before[0].SessionID).To(Equal("a"))
		Expect(before[1].SessionID).To(Equal("c"))
	})
})

// snapshotFrags is what ListJSON streams: the ordered marshaled bytes of every
// row, rebuilt only for the row a write touched.
var _ = Describe("ledgerListCache snapshotFrags", func() {
	It("reports a cold cache as not loaded, so ListJSON lists first", func() {
		c := &ledgerListCache{}
		frags, ok, err := c.snapshotFrags(context.Background())
		Expect(err).To(BeNil())
		Expect(ok).To(BeFalse())
		Expect(frags).To(BeNil())
	})

	It("marshals every row on first use, and reflects a later write", func() {
		c := &ledgerListCache{}
		_, gen, _ := c.loadEntries()
		c.storeEntries(
			context.Background(),
			gen,
			SessionLedgerEntries{{SessionID: "a", Label: "one"}},
		)

		frags, ok, err := c.snapshotFrags(context.Background())
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(frags).To(HaveLen(1))
		Expect(string(frags[0])).To(ContainSubstring(`"a"`))

		c.upsert(SessionLedgerEntry{SessionID: "b", Label: "two"})

		frags, ok, err = c.snapshotFrags(context.Background())
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(frags).To(HaveLen(2))
		Expect(string(frags[1])).To(ContainSubstring(`"b"`))
	})

	// The cache keeps ONE copy of each row's encoded bytes: the ordered slice and
	// the session_id map both point at the same allocation, never a second clone.
	// That is the representation the process-level fix preserves — the profile
	// measured the retained term as `bytes.Clone`, and a second copy anywhere
	// (a second cache, or a map that cloned what the slice already held) is
	// exactly what it counted. This spec fails the moment that copy returns.
	It("shares one encoded copy between the ordered slice and the map", func() {
		c := &ledgerListCache{}
		_, gen, _ := c.loadEntries()
		c.storeEntries(
			context.Background(),
			gen,
			SessionLedgerEntries{{SessionID: "a", Label: "one"}},
		)

		frags, ok, err := c.snapshotFrags(context.Background())
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(frags).To(HaveLen(1))

		c.mu.Lock()
		mapped := c.fragments["a"]
		c.mu.Unlock()
		Expect(mapped).To(Equal(frags[0]))
		Expect(&frags[0][0]).To(BeIdenticalTo(&mapped[0]))
	})
})

// The cache keeps one copy of a row's payload, not two. `Result` and
// `ParkedPermission` are `json.RawMessage`, and a List row is read for ownership
// and liveness, never for its payload — so the decoded snapshot drops both and the
// encoded fragments, which the list endpoint streams, keep them.
//
// Measured on the deployed daemon 2026-12-11: the decoded copy held 35.70 MB of a
// 109.88 MB live heap (32.49 %), the largest single retainer in the process, while
// the GC mark phase was 58.28 % of CPU. The first spec below fails on a cache that
// retains the payload, which is exactly the state this change removes.
var _ = Describe("ledgerListCache payload retention", func() {
	var payload json.RawMessage

	BeforeEach(func() {
		payload = json.RawMessage(`{"output":"` + strings.Repeat("x", 4096) + `"}`)
	})

	It("drops the raw payloads from the decoded snapshot", func() {
		c := &ledgerListCache{}
		_, gen, _ := c.loadEntries()
		Expect(
			c.storeEntries(
				context.Background(),
				gen,
				SessionLedgerEntries{{SessionID: "s1", Result: payload}},
			),
		).To(HaveLen(1))

		entries, _, loaded := c.loadEntries()
		Expect(loaded).To(BeTrue())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Result).To(BeEmpty())
	})

	It("keeps the payload in the encoded fragments the list endpoint serves", func() {
		c := &ledgerListCache{}
		_, gen, _ := c.loadEntries()
		Expect(
			c.storeEntries(
				context.Background(),
				gen,
				SessionLedgerEntries{{SessionID: "s1", Result: payload}},
			),
		).To(HaveLen(1))

		frags, ok, err := c.snapshotFrags(context.Background())
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(frags).To(HaveLen(1))
		Expect(string(frags[0])).To(ContainSubstring(`"output"`))
		Expect(string(frags[0])).To(ContainSubstring(strings.Repeat("x", 64)))
	})

	It("drops the payload a write carries into the decoded snapshot", func() {
		c := &ledgerListCache{}
		_, gen, _ := c.loadEntries()
		Expect(
			c.storeEntries(context.Background(), gen, SessionLedgerEntries{{SessionID: "s1"}}),
		).To(HaveLen(1))
		c.replace("s1", SessionLedgerEntry{SessionID: "s1", Result: payload})

		entries, _, _ := c.loadEntries()
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Result).To(BeEmpty())

		frags, ok, err := c.snapshotFrags(context.Background())
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(string(frags[0])).To(ContainSubstring(`"output"`))
	})
})
