// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// managerWakeLedgerTTL bounds how stale the cached ledger-derived maps may be.
//
// ⚠️ The wake pass rebuilt both maps (owners by session id and children by
// spawner) on EVERY pass: ledgerBySession 0.12 s + childrenBySpawner 0.09 s in
// the after7 profile (2026-12-17, 68 passes). The ledger changes on spawn, and
// a 120 s reuse covers twelve 10 s wake ticks.
const managerWakeLedgerTTL = 120 * time.Second

// wakeLedgerCache holds the ledger-derived maps for managerWakeLedgerTTL. A
// clock rollback (negative age) refreshes, like the other TTL caches.
type wakeLedgerCache struct {
	mu       sync.Mutex
	owners   map[string]SessionLedgerEntry
	children map[string][]string
	at       libtime.DateTime
	loaded   bool
}

// ledgerMaps returns the by-session and by-spawner indexes of the session
// ledger, reusing a cached pair younger than managerWakeLedgerTTL. A ledger
// read error is returned uncached so the next pass retries.
func (j *managerWakeJob) ledgerMaps(
	ctx context.Context,
) (map[string]SessionLedgerEntry, map[string][]string, error) {
	if j.ledgerCache == nil {
		j.ledgerCache = &wakeLedgerCache{}
	}
	cache := j.ledgerCache
	now := j.currentDateTimeGetter.Now()
	cache.mu.Lock()
	age := now.Sub(cache.at)
	if cache.loaded && age >= 0 && age < libtime.Duration(managerWakeLedgerTTL) {
		owners, children := cache.owners, cache.children
		cache.mu.Unlock()
		return owners, children, nil
	}
	cache.mu.Unlock()
	entries, err := j.ledger.List(ctx)
	if err != nil {
		return nil, nil, errors.Wrap(ctx, err, "read session ledger failed")
	}
	owners, children := ledgerMaps(entries)
	cache.mu.Lock()
	cache.owners = owners
	cache.children = children
	cache.at = now
	cache.loaded = true
	cache.mu.Unlock()
	return owners, children, nil
}

// ledgerMaps builds the by-session index and the by-spawner child index in one
// pass over the ledger entries. A manager-role child is excluded from the
// spawner index for the same reason trackedFor skips it: it tracks its own
// session, so listing it under its spawner would make two managers observe the
// same park card.
func ledgerMaps(
	entries SessionLedgerEntries,
) (map[string]SessionLedgerEntry, map[string][]string) {
	owners := make(map[string]SessionLedgerEntry, len(entries))
	children := make(map[string][]string, len(entries))
	for _, entry := range entries {
		if entry.SessionID == "" {
			continue
		}
		owners[entry.SessionID] = entry
		if entry.SpawnerSessionID == "" || entry.Role == managerLedgerRole {
			continue
		}
		children[entry.SpawnerSessionID] = append(children[entry.SpawnerSessionID], entry.SessionID)
	}
	return owners, children
}

// childrenByOwners is the by-spawner index over an already-built owners map,
// for a wakePass built by hand (a spec) without newPass's ledgerMaps.
func childrenByOwners(owners map[string]SessionLedgerEntry) map[string][]string {
	children := make(map[string][]string, len(owners))
	for sessionID, entry := range owners {
		if entry.SpawnerSessionID == "" || entry.Role == managerLedgerRole {
			continue
		}
		children[entry.SpawnerSessionID] = append(children[entry.SpawnerSessionID], sessionID)
	}
	return children
}
