// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "sync"

// productionTouchingCache remembers each task's production-touching verdict
// keyed by the task id and the page's `updated_at`, so a complete rebuild
// re-reads only the tasks whose page changed since the verdict was recorded.
//
// ⚠️ The verdict lives in the page BODY, which only `GetTask` serves, so before
// this cache a complete rebuild fetched and regexp-scanned every anchored task
// page every five minutes — measured 2026-12-24 on the live vault: 1.10 s of
// the 1.28 s complete build (8,823 anchored tasks, 2,584 marker-bearing pages),
// triggered from the board render path via `SubjectTitles`. A page whose
// `updated_at` is unchanged answers from here with no `GetTask` and no regexp.
//
// ⚠️ A FAILED read is never cached: the operator gate is fail-open, and
// caching a transient failure would hold a real marker false until the page
// changed. Only a successful read — positive or negative — is remembered.
type productionTouchingCache struct {
	mu      sync.Mutex
	entries map[string]productionTouchingVerdict
}

// productionTouchingVerdict is one task's cached verdict and the page stamp it
// was derived from. A different stamp means the page changed and the verdict
// must be re-read.
type productionTouchingVerdict struct {
	updatedAt string
	touching  bool
}

// newProductionTouchingCache returns an empty cache.
func newProductionTouchingCache() *productionTouchingCache {
	return &productionTouchingCache{entries: map[string]productionTouchingVerdict{}}
}

// lookup returns the cached verdict for the task at updatedAt. ok is false when
// the cache is nil, the task is unknown, or its page carries no updated_at
// stamp (a stamp that cannot be compared cannot prove the page unchanged).
func (c *productionTouchingCache) lookup(id, updatedAt string) (bool, bool) {
	if c == nil || id == "" || updatedAt == "" {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	verdict, ok := c.entries[id]
	if !ok || verdict.updatedAt != updatedAt {
		return false, false
	}
	return verdict.touching, true
}

// store records one successful read's verdict. An empty updatedAt is not
// stored: it could never match on a later lookup, so the entry would be dead
// weight.
func (c *productionTouchingCache) store(id, updatedAt string, touching bool) {
	if c == nil || id == "" || updatedAt == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[id] = productionTouchingVerdict{updatedAt: updatedAt, touching: touching}
}

// retain drops every entry whose task id is not in keep. It is called after a
// COMPLETE build, which has seen every task, so an entry it drops belongs to a
// task that no longer exists — the cache stays bounded by the vault instead of
// growing across deletes and renames.
func (c *productionTouchingCache) retain(keep map[string]struct{}) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.entries {
		if _, ok := keep[id]; !ok {
			delete(c.entries, id)
		}
	}
}
