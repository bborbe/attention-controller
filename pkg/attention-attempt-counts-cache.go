// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"sync"
)

// attemptCountsCache serves the delivery-attempt population the watcher reads on
// every delivery cycle.
//
// ⚠️ It exists because DeliveryAttemptCounts was 12.57 % cumulative of a
// 10-minute alloc_space delta on v0.129.3 (2026-12-08, pid 48792). The watcher
// ticks every two seconds and rebuilt the whole map from the database on each
// pass, decoding every record: the attempt-count bucket has no delete path and
// grows with every card the store has ever attempted, so a read that cost
// nothing at first grew without bound.
//
// ⚠️ The map it hands out is IMMUTABLE once published. A writer never mutates a
// stored map — invalidate drops the pointer and the next read rebuilds. A reader
// that already holds a map therefore keeps a consistent snapshot for its whole
// pass, which is what makes returning the shared map safe instead of copying it
// on every read. A per-read copy would restore the allocation this cache removes.
//
// ⚠️ Retention is bounded by the population itself, not by a byte budget. The map
// is one copy of data the read already materialised on every pass — the previous
// code allocated an equal map every two seconds and dropped it — so this holds no
// memory class the process did not already allocate. It cannot grow past the
// attempt-count bucket, which is the store's own record set. A byte budget like
// historyPageCacheBudget would be the wrong instrument here: that cache retained
// DECODED Items the read path never held, while this retains exactly what the
// read returns.
//
// ⚠️ Invalidation is by generation, exactly as historyPageCache does it: a build
// that started before a write is never stored, so a racing write costs one cache
// miss, never a stale cache entry. (A caller whose build raced the write still
// receives its own pre-write map for that one call — the same answer an uncached
// read at that instant would give; only the cache refuses to keep it.)
type attemptCountsCache struct {
	mu      sync.Mutex
	gen     uint64
	current map[ItemID]DeliveryAttemptCount
}

// newAttemptCountsCache builds an empty cache.
func newAttemptCountsCache() *attemptCountsCache {
	return &attemptCountsCache{}
}

// snapshot returns the cached population and the generation it was read under.
//
// A nil map is a miss: the caller rebuilds and passes the generation it received
// here to store.
func (c *attemptCountsCache) snapshot() (map[ItemID]DeliveryAttemptCount, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current, c.gen
}

// store publishes a freshly built population, unless a write landed while it was
// being read.
//
// ⚠️ The generation check is the correctness clause, not an optimisation: the
// population was read before gen was compared, so storing it under a different
// generation would serve data that predates a write the store has already
// accepted.
func (c *attemptCountsCache) store(gen uint64, counts map[ItemID]DeliveryAttemptCount) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	c.current = counts
}

// invalidate drops the cached population and advances the generation.
//
// It drops the POINTER; it never clears or mutates the map, so a reader holding
// it is unaffected.
func (c *attemptCountsCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.current = nil
}
