// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
)

// pageLookupCacheTTL is the default reuse window for a cached page-existence
// answer.
const pageLookupCacheTTL = 30 * time.Second

// cachedPageLookup reuses a PageLookup answer for a short TTL, so a board
// re-render that asks about the same subject pages does not issue one vault-api
// call per row per render.
//
// ⚠️ Both directions are cached, including "absent", and a failed lookup is
// never cached — a transient vault-api error must not pin a page as missing for
// the whole TTL. Concurrent lookups for one key coalesce onto one call, and
// expired entries are pruned on each write so the map stays bounded.
type cachedPageLookup struct {
	lookup PageLookup
	ttl    time.Duration
	clock  libtime.CurrentDateTimeGetter
	mu     sync.Mutex
	cache  map[string]pageLookupEntry
	// inflight holds one channel per key currently being looked up: callers
	// that arrive while a lookup is running wait for it instead of issuing a
	// second call, then read the cached answer.
	inflight map[string]chan struct{}
}

type pageLookupEntry struct {
	exists  bool
	expires time.Time
}

// NewCachedPageLookup wraps lookup with a TTL cache. A ttl <= 0 uses
// pageLookupCacheTTL; a nil clock uses the wall clock.
func NewCachedPageLookup(
	lookup PageLookup,
	ttl time.Duration,
	clock libtime.CurrentDateTimeGetter,
) PageLookup {
	if ttl <= 0 {
		ttl = pageLookupCacheTTL
	}
	if clock == nil {
		clock = libtime.NewCurrentDateTime()
	}
	return &cachedPageLookup{
		lookup:   lookup,
		ttl:      ttl,
		clock:    clock,
		cache:    make(map[string]pageLookupEntry),
		inflight: make(map[string]chan struct{}),
	}
}

// PageExists implements PageLookup.
func (c *cachedPageLookup) PageExists(
	ctx context.Context,
	vault string,
	path string,
) (bool, error) {
	key := vault + "\x00" + path
	for {
		c.mu.Lock()
		if entry, ok := c.cache[key]; ok && c.clock.Now().Time().Before(entry.expires) {
			exists := entry.exists
			c.mu.Unlock()
			return exists, nil
		}
		if wait, running := c.inflight[key]; running {
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		wait := make(chan struct{})
		c.inflight[key] = wait
		c.mu.Unlock()

		exists, err := c.lookup.PageExists(ctx, vault, path)

		c.mu.Lock()
		if err == nil {
			c.pruneExpiredLocked()
			c.cache[key] = pageLookupEntry{
				exists:  exists,
				expires: c.clock.Now().Time().Add(c.ttl),
			}
		}
		delete(c.inflight, key)
		close(wait)
		c.mu.Unlock()
		return exists, err
	}
}

// pruneExpiredLocked drops every entry whose TTL has passed, keeping the cache
// bounded to the pages currently live on the board.
func (c *cachedPageLookup) pruneExpiredLocked() {
	now := c.clock.Now().Time()
	for key, entry := range c.cache {
		if !now.Before(entry.expires) {
			delete(c.cache, key)
		}
	}
}
