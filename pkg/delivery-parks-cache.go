// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "sync"

// deliveryParksCache serves the delivery-park population the watcher's
// delivery cycle reads on every snapshot rebuild.
//
// ⚠️ It exists because DeliveryParks mapped and decoded the whole parks bucket
// on every read and had no cache — the watcher's snapshot is rebuilt whenever
// the store notifier generation moves, which is on every write, so the scan ran
// far more often than the parks themselves changed. Measured 2026-12-24 on
// v0.180.5: 0.19 s of a 30 s CPU profile (3.29 %) in DeliveryParks, and the
// parks change only on ParkDelivery / ClearDeliveryPark.
//
// ⚠️ The map it hands out is IMMUTABLE once published: a writer never mutates a
// stored map, invalidate drops the pointer and the next read rebuilds.
//
// ⚠️ Invalidation is by generation, exactly as attemptCountsCache does it: a
// build that started before a write is never stored, so a racing write costs
// one cache miss, never a stale cache entry.
type deliveryParksCache struct {
	mu      sync.Mutex
	gen     uint64
	current map[ItemID]DeliveryPark
}

func newDeliveryParksCache() *deliveryParksCache {
	return &deliveryParksCache{}
}

// snapshot returns the cached population and the generation it was read under.
// A nil map is a miss.
func (c *deliveryParksCache) snapshot() (map[ItemID]DeliveryPark, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current, c.gen
}

// store publishes a freshly built population, unless a write landed while it was
// being read.
func (c *deliveryParksCache) store(gen uint64, parks map[ItemID]DeliveryPark) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	c.current = parks
}

// invalidate drops the cached population and advances the generation.
func (c *deliveryParksCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.current = nil
}
