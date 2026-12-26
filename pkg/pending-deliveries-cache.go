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

// pendingDeliveriesCache serves the pending-delivery population the watcher's
// expiry pass reads on every delivery cycle.
//
// ⚠️ It exists because ExpirePendingDeliveries ran pendingExpiryPlan on every
// two-second tick and that plan mapped the WHOLE pending-delivery bucket —
// terminal records included, kept for pendingDeliveryRetention (7 days) — and
// decoded every one of them. Measured 2026-12-24 on v0.180.5: 0.73 s of a 180 s
// CPU profile (4.50 %) in pendingExpiryPlan, on a tick that almost always had
// nothing to expire. The bucket changes only when a pending-delivery record is
// written, so the decoded population is cached and a committed write's deltas
// are folded into it.
//
// ⚠️ The map it hands out is IMMUTABLE once published: a writer never mutates a
// stored map — apply copies it, folds the deltas in and publishes the copy. A
// reader that already holds a map therefore keeps a consistent snapshot for its
// whole pass.
//
// ⚠️ Updates are by generation, exactly as attemptCountsCache does it: a build
// that started before a write is never stored, so a racing write costs one
// cache miss, never a stale cache entry.
type pendingDeliveriesCache struct {
	mu      sync.Mutex
	gen     uint64
	current map[string]PendingDelivery
}

// newPendingDeliveriesCache builds an empty cache.
func newPendingDeliveriesCache() *pendingDeliveriesCache {
	return &pendingDeliveriesCache{}
}

// snapshot returns the cached population and the generation it was read under.
// A nil map is a miss: the caller rebuilds and passes the generation it received
// here to store.
func (c *pendingDeliveriesCache) snapshot() (map[string]PendingDelivery, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current, c.gen
}

// store publishes a freshly built population, unless a write landed while it was
// being read.
func (c *pendingDeliveriesCache) store(gen uint64, entries map[string]PendingDelivery) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	c.current = entries
}

// pendingDeliveryDelta is one pending-delivery write a committed transaction
// made: a key and its new value, or a nil value for a removal.
type pendingDeliveryDelta struct {
	key     string
	pending *PendingDelivery
}

// apply folds a committed transaction's pending-delivery writes into the cached
// population instead of dropping it, so the next read opens no read transaction
// and decodes no record.
//
// ⚠️ The published map is immutable, so the delta is applied to a copy and the
// copy is published: a reader holding the previous map is unaffected. A nil
// cache (never read yet) stays nil — the next read rebuilds it from the store.
// The generation advances either way, so a rebuild that started before this
// write never stores its pre-write map.
func (c *pendingDeliveriesCache) apply(deltas []pendingDeliveryDelta) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if c.current == nil {
		return
	}
	next := make(map[string]PendingDelivery, len(c.current)+len(deltas))
	for key, pending := range c.current {
		next[key] = pending
	}
	for _, delta := range deltas {
		if delta.pending == nil {
			delete(next, delta.key)
			continue
		}
		next[delta.key] = *delta.pending
	}
	c.current = next
}

// trackedPendingDeliveries wraps the pending-delivery store so a write marks
// the cache dirty and records its delta, which the DB wrapper folds into the
// cache once the enclosing write transaction has committed (or drops on
// rollback).
//
// ⚠️ The delta must be applied AFTER the enclosing Update returns, never from
// the inner Add/Remove: those helpers run inside a caller's transaction, and a
// reader that rebuilt the snapshot between the inner write and the commit would
// publish pre-commit state under the post-write generation — a stale cache that
// no later write would clear.
type trackedPendingDeliveries struct {
	inner libkv.StoreTx[string, PendingDelivery]
	dirty atomic.Bool
	// deltas records the pending-delivery writes of the transaction in flight.
	// It is written and consumed under the commitHookDB's Update mutex (the
	// hook runs before the next Update can start), so no lock of its own is
	// needed.
	deltas []pendingDeliveryDelta
}

func newTrackedPendingDeliveries() *trackedPendingDeliveries {
	return &trackedPendingDeliveries{
		inner: libkv.NewStoreTx[string, PendingDelivery](pendingDeliveryBucketName),
	}
}

func (t *trackedPendingDeliveries) Add(
	ctx context.Context,
	tx libkv.Tx,
	key string,
	pending PendingDelivery,
) error {
	t.dirty.Store(true)
	copied := pending
	t.deltas = append(t.deltas, pendingDeliveryDelta{key: key, pending: &copied})
	return t.inner.Add(ctx, tx, key, pending)
}

func (t *trackedPendingDeliveries) Remove(
	ctx context.Context,
	tx libkv.Tx,
	key string,
) error {
	t.dirty.Store(true)
	t.deltas = append(t.deltas, pendingDeliveryDelta{key: key})
	return t.inner.Remove(ctx, tx, key)
}

// takeDeltas returns and clears the transaction's recorded deltas.
func (t *trackedPendingDeliveries) takeDeltas() []pendingDeliveryDelta {
	deltas := t.deltas
	t.deltas = nil
	return deltas
}

func (t *trackedPendingDeliveries) Get(
	ctx context.Context,
	tx libkv.Tx,
	key string,
) (*PendingDelivery, error) {
	return t.inner.Get(ctx, tx, key)
}

func (t *trackedPendingDeliveries) Map(
	ctx context.Context,
	tx libkv.Tx,
	fn func(ctx context.Context, key string, object PendingDelivery) error,
) error {
	return t.inner.Map(ctx, tx, fn)
}

// commitHookDB wraps the store's DB so a write transaction that touched the
// pending-delivery bucket folds its deltas into the cached population once it
// commits.
//
// ⚠️ The mutex serialises Update calls so the dirty flag belongs to the
// transaction that set it: bbolt already admits one writer at a time, and
// holding the lock across the afterUpdate callback closes the window in which a
// second writer could clear the flag before the first one invalidated.
type commitHookDB struct {
	libkv.DB
	mu          sync.Mutex
	afterUpdate func(committed bool)
}

func newCommitHookDB(db libkv.DB, afterUpdate func(committed bool)) *commitHookDB {
	return &commitHookDB{DB: db, afterUpdate: afterUpdate}
}

// writeCommitted clears the dirty flags and folds the committed transaction's
// deltas into the cached pending-delivery and attempt-count populations. A
// rolled-back transaction clears the flags and drops its deltas without
// touching either cache.
//
// ⚠️ The delta is recorded by the tracked store on every Add/Remove, including
// the two close writers (`recordOperatorDismissal`, `recordQuestionEndedAttempt`)
// that previously wrote the count bucket with no cache invalidation at all, so
// DeliveryReports could serve a stale LastReason from the cached population.
func (a *attentionStore) writeCommitted(committed bool) {
	if a.pendingDeliveries.dirty.Swap(false) {
		deltas := a.pendingDeliveries.takeDeltas()
		if committed {
			a.pendingDeliveriesCache.apply(deltas)
		}
	}
	if a.attemptCounts.dirty.Swap(false) {
		deltas := a.attemptCounts.takeDeltas()
		if committed {
			a.attemptCountsCache.apply(deltas)
		}
	}
	// ⚠️ A committed write may have changed the items or the indexes the read
	// snapshot was decoded from (any writer, not only the tracked stores), so
	// the decoded lists are dropped on every commit. A rolled-back write changed
	// nothing and keeps the snapshot.
	if committed {
		a.readSnapshot.invalidate()
	}
}

func (d *commitHookDB) Update(
	ctx context.Context,
	fn func(ctx context.Context, tx libkv.Tx) error,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	err := d.DB.Update(ctx, fn)
	if d.afterUpdate != nil {
		d.afterUpdate(err == nil)
	}
	return err
}
