// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"
	"sync/atomic"

	libkv "github.com/bborbe/kv"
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

// attemptCountDelta is one attempt-count write a committed transaction made: a
// key and its new count, or a nil count for a removal.
type attemptCountDelta struct {
	key   string
	count *DeliveryAttemptCount
}

// apply folds a committed transaction's attempt-count writes into the cached
// population instead of dropping it, so the next read opens no read transaction
// and decodes no record. The bucket grows with every card ever attempted, so
// the rebuild it replaces grew without bound.
//
// ⚠️ The published map is immutable, so the delta is applied to a copy and the
// copy is published: a reader holding the previous map is unaffected. A nil
// cache (never read yet) stays nil — the next read rebuilds it from the store.
// The generation advances either way, so a rebuild that started before this
// write never stores its pre-write map.
func (c *attemptCountsCache) apply(deltas []attemptCountDelta) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if c.current == nil {
		return
	}
	next := make(map[ItemID]DeliveryAttemptCount, len(c.current)+len(deltas))
	for id, count := range c.current {
		next[id] = count
	}
	for _, delta := range deltas {
		id := ItemID(delta.key)
		if delta.count == nil {
			delete(next, id)
			continue
		}
		next[id] = *delta.count
	}
	c.current = next
}

// trackedAttemptCounts wraps the attempt-count store so a write marks the cache
// dirty and records its delta, which the commit hook folds into the cached
// population once the transaction commits.
type trackedAttemptCounts struct {
	libkv.StoreTx[string, DeliveryAttemptCount]
	dirty atomic.Bool
	// deltas records the attempt-count writes of the transaction in flight. It
	// is written and consumed under the commitHookDB's Update mutex (the hook
	// runs before the next Update can start), so no lock of its own is needed.
	deltas []attemptCountDelta
}

func newTrackedAttemptCounts() *trackedAttemptCounts {
	return &trackedAttemptCounts{
		StoreTx: libkv.NewStoreTx[string, DeliveryAttemptCount](deliveryAttemptCountBucketName),
	}
}

func (t *trackedAttemptCounts) Add(
	ctx context.Context,
	tx libkv.Tx,
	key string,
	count DeliveryAttemptCount,
) error {
	t.dirty.Store(true)
	copied := count
	t.deltas = append(t.deltas, attemptCountDelta{key: key, count: &copied})
	return t.StoreTx.Add(ctx, tx, key, count)
}

func (t *trackedAttemptCounts) Remove(
	ctx context.Context,
	tx libkv.Tx,
	key string,
) error {
	t.dirty.Store(true)
	t.deltas = append(t.deltas, attemptCountDelta{key: key})
	return t.StoreTx.Remove(ctx, tx, key)
}

// takeDeltas returns and clears the transaction's recorded deltas.
func (t *trackedAttemptCounts) takeDeltas() []attemptCountDelta {
	deltas := t.deltas
	t.deltas = nil
	return deltas
}
