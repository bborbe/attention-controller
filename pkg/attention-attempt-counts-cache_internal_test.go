// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The cache's whole correctness claim is the generation check: a build that
// started before a write must never be stored, because the population it read
// predates a write the store has already accepted. These specs exercise that
// clause directly — the store-level spec in delivery-acceptance_test.go proves
// the wiring, not the race.
var _ = Describe("attempt counts cache", func() {
	countsFor := func(itemID ItemID, count int) map[ItemID]DeliveryAttemptCount {
		return map[ItemID]DeliveryAttemptCount{
			itemID: {ItemID: itemID, Count: count},
		}
	}

	It("misses on a fresh cache", func() {
		cache := newAttemptCountsCache()
		counts, _ := cache.snapshot()
		Expect(counts).To(BeNil())
	})

	It("stores a build read under the current generation", func() {
		cache := newAttemptCountsCache()
		_, gen := cache.snapshot()

		cache.store(gen, countsFor("item-1", 1))

		counts, _ := cache.snapshot()
		Expect(counts).To(HaveLen(1))
		Expect(counts[ItemID("item-1")].Count).To(Equal(1))
	})

	It("drops a build that started before a write", func() {
		cache := newAttemptCountsCache()
		_, gen := cache.snapshot()

		// A write lands while the build is in flight.
		cache.invalidate()
		cache.store(gen, countsFor("item-1", 1))

		counts, _ := cache.snapshot()
		Expect(counts).To(BeNil(),
			"a pre-write build must not become the cached answer")
	})

	It("serves the rebuilt population after an invalidate", func() {
		cache := newAttemptCountsCache()
		_, gen := cache.snapshot()
		cache.store(gen, countsFor("item-1", 1))

		cache.invalidate()
		_, gen = cache.snapshot()
		cache.store(gen, countsFor("item-1", 2))

		counts, _ := cache.snapshot()
		Expect(counts[ItemID("item-1")].Count).To(Equal(2))
	})
})
