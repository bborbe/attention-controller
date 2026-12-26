// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "sync"

// readSnapshotCache holds the decoded item lists the read path maps out of
// bbolt — the live index for ReadBoard, the open index for Read — between
// writes.
//
// ⚠️ It exists because every board read decoded the whole index again: measured
// on the v0.182.1 180 s profile 2026-12-25 (pid 49903, 8.72 s = 4.84 % of one
// core), ReadBoard 0.92 s / 10.55 % (readItems 0.86 s / 9.86 %, readOpenItems
// 0.24 s, boltkv View 1.58 s / 18.12 %, encoding/json Unmarshal 1.07 s /
// 12.27 %, plus the decode's mallocgc/memclr), while the store is written
// rarely between reads (commitHookDB.Update 0.47 s / 5.39 % in the same
// profile). The decoded slices are immutable once published: read copies each
// item into its own kept slice and no consumer mutates an item; a committed
// write drops both.
//
// ⚠️ Updates are by generation, exactly as pendingDeliveriesCache and
// attemptCountsCache do it: a decode that started before a write is never
// stored, so a racing write costs one cache miss, never a stale cache entry.
type readSnapshotCache struct {
	mu   sync.Mutex
	gen  uint64
	live []storedItem
	open []storedItem
}

// newReadSnapshotCache builds an empty cache.
func newReadSnapshotCache() *readSnapshotCache {
	return &readSnapshotCache{}
}

// snapshot returns the cached decoded list and the generation it was read
// under. A nil list is a miss: the caller decodes and passes the generation it
// received here to store.
func (c *readSnapshotCache) snapshot(live bool) ([]storedItem, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if live {
		return c.live, c.gen
	}
	return c.open, c.gen
}

// store publishes a freshly decoded list, unless a write landed while it was
// being decoded.
func (c *readSnapshotCache) store(live bool, gen uint64, items []storedItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	if live {
		c.live = items
		return
	}
	c.open = items
}

// invalidate drops both decoded lists and advances the generation. Called after
// every committed write, because any write may change the items or the indexes
// the lists were decoded from.
func (c *readSnapshotCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.live = nil
	c.open = nil
}
