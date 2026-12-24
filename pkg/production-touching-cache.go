// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/golang/glog"
)

// productionTouchingCacheFile is the file under DATADIR that persists the
// verdicts across restarts.
const productionTouchingCacheFile = "production-touching-cache.json"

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
// ⚠️ The cache is ALSO persisted to DATADIR so a restart warms from disk
// instead of re-reading up to ~8.8k anchored task documents through `GetTask`
// (measured 2026-12-24: `buildFromAPI` 1.36 s = 0.34 % of a 400 s profile +
// regexp 0.07 s on the v0.180.12 cold restart). The persisted file is keyed by
// the same task id + `updated_at`, so a changed page misses and is re-read; a
// complete build prunes the entries of tasks the vault no longer lists
// (deletes, renames, archive moves) and persists the pruned set.
//
// ⚠️ A FAILED read is never cached: the operator gate is fail-open, and
// caching a transient failure would hold a real marker false until the page
// changed. Only a successful read — positive or negative — is remembered. A
// corrupt or unreadable persisted file yields an empty cache for the same
// reason: the next build re-reads rather than trusting a file it could not
// parse.
type productionTouchingCache struct {
	mu      sync.Mutex
	entries map[string]productionTouchingVerdict
	// path is the persisted cache file. Empty disables persistence (an
	// in-memory-only cache — the test default when no DATADIR is passed).
	path string
	// gen increments on every mutation; persistedGen is the gen last written
	// successfully. The pair replaces a dirty flag so a mutation that lands
	// while a persist is in flight is never lost.
	gen          uint64
	persistedGen uint64
}

// productionTouchingVerdict is one task's cached verdict and the page stamp it
// was derived from. A different stamp means the page changed and the verdict
// must be re-read.
type productionTouchingVerdict struct {
	UpdatedAt string `json:"updated_at"`
	Touching  bool   `json:"touching"`
}

// newProductionTouchingCache returns a cache backed by dataDir when non-empty.
// A persisted file, when present and valid, is loaded so a restart warms from
// disk.
func newProductionTouchingCache(dataDir string) *productionTouchingCache {
	cache := &productionTouchingCache{entries: map[string]productionTouchingVerdict{}}
	if dataDir != "" {
		cache.path = filepath.Join(dataDir, productionTouchingCacheFile)
		cache.load()
	}
	return cache
}

// load reads the persisted verdicts. A missing, unreadable or corrupt file
// yields an empty cache: the next build re-reads the pages it needs rather
// than trusting a file it could not parse.
func (c *productionTouchingCache) load() {
	raw, err := os.ReadFile(c.path)
	if err != nil {
		if !os.IsNotExist(err) {
			glog.Warningf("production-touching cache: read '%s' failed: %v", c.path, err)
		}
		return
	}
	var persisted map[string]productionTouchingVerdict
	if err := json.Unmarshal(raw, &persisted); err != nil {
		glog.Warningf("production-touching cache: parse '%s' failed: %v", c.path, err)
		return
	}
	for id, verdict := range persisted {
		// An entry missing either key could never match a lookup (both are
		// required) or is malformed; drop it rather than carry dead weight.
		if id == "" || verdict.UpdatedAt == "" {
			continue
		}
		c.entries[id] = verdict
	}
}

// persist writes the current verdicts to the persisted file atomically. It is
// a no-op when persistence is disabled or nothing changed since the last
// successful write. A write failure is logged and leaves the cache dirty so a
// later build retries it; the in-memory verdicts remain valid either way.
func (c *productionTouchingCache) persist(ctx context.Context) {
	if c == nil || c.path == "" {
		return
	}
	c.mu.Lock()
	if c.gen == c.persistedGen {
		c.mu.Unlock()
		return
	}
	gen := c.gen
	snapshot := make(map[string]productionTouchingVerdict, len(c.entries))
	for id, verdict := range c.entries {
		snapshot[id] = verdict
	}
	c.mu.Unlock()
	raw, err := json.Marshal(snapshot)
	if err != nil {
		glog.Warningf("production-touching cache: marshal failed: %v", err)
		return
	}
	if err := writeFileAtomic(
		ctx,
		filepath.Dir(c.path),
		".production-touching-cache-*.tmp",
		c.path,
		raw,
	); err != nil {
		glog.Warningf("production-touching cache: persist '%s' failed: %v", c.path, err)
		return
	}
	c.mu.Lock()
	if gen > c.persistedGen {
		c.persistedGen = gen
	}
	c.mu.Unlock()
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
	if !ok || verdict.UpdatedAt != updatedAt {
		return false, false
	}
	return verdict.Touching, true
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
	c.entries[id] = productionTouchingVerdict{UpdatedAt: updatedAt, Touching: touching}
	c.gen++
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
			c.gen++
		}
	}
}
