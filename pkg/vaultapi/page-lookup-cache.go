// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"sync"
	"time"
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
// the whole TTL.
type cachedPageLookup struct {
	lookup PageLookup
	ttl    time.Duration
	mu     sync.Mutex
	cache  map[string]pageLookupEntry
}

type pageLookupEntry struct {
	exists  bool
	expires time.Time
}

// NewCachedPageLookup wraps lookup with a TTL cache. A ttl <= 0 uses
// pageLookupCacheTTL.
func NewCachedPageLookup(lookup PageLookup, ttl time.Duration) PageLookup {
	if ttl <= 0 {
		ttl = pageLookupCacheTTL
	}
	return &cachedPageLookup{
		lookup: lookup,
		ttl:    ttl,
		cache:  make(map[string]pageLookupEntry),
	}
}

// PageExists implements PageLookup.
func (c *cachedPageLookup) PageExists(ctx context.Context, vault, path string) (bool, error) {
	key := vault + "\x00" + path
	now := time.Now()
	c.mu.Lock()
	entry, ok := c.cache[key]
	c.mu.Unlock()
	if ok && now.Before(entry.expires) {
		return entry.exists, nil
	}
	exists, err := c.lookup.PageExists(ctx, vault, path)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	c.cache[key] = pageLookupEntry{exists: exists, expires: time.Now().Add(c.ttl)}
	c.mu.Unlock()
	return exists, nil
}
