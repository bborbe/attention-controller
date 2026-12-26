// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
)

// This file holds the two index scans the read path decodes its items through
// (the live index for ReadBoard, the open index for Read) and the decoded
// snapshot cache they share. It lives beside attention-store-impl.go because
// that file is at the repository's line ceiling.

// readOpenItems decodes the OPEN items inside a read-only transaction.
//
// It is readItems' open-only twin: same shape, different index. Read uses this
// one, so the JSON API every supervisor polls never decodes an answered item —
// the cost the answered max age bounds, and the dependence this index removes.
func (a *attentionStore) readOpenItems(ctx context.Context) ([]storedItem, error) {
	if err := a.ensureOpenIndex(ctx); err != nil {
		return nil, err
	}
	return a.readSnapshotDecoded(
		ctx, false, a.openIndex, openIndexMarkerKey, "read open items failed",
	)
}

// readItems decodes the LIVE items inside a read-only transaction.
//
// It scans the live index rather than the items bucket, so what it decodes
// tracks the live population instead of the whole store. On the census this
// task was filed from that is ~131 items decoded to return ~46, against 12,472
// for the same 46 — the ~270× the task exists to remove.
//
// It is deliberately a `View` and not an `Update`: the scan itself mutates
// nothing, and taking a writer lock for it is what let a list read block every
// Push behind it.
//
// ⚠️ The `key` it returns is the index key, which IS the item id — the same key
// the items bucket uses — so `pruneExpired` still removes exactly the key the scan
// enumerated, and the property `storedItem` documents is preserved rather than
// weakened.
func (a *attentionStore) readItems(ctx context.Context) ([]storedItem, error) {
	if err := a.ensureLiveIndex(ctx); err != nil {
		return nil, err
	}
	return a.readSnapshotDecoded(
		ctx, true, a.liveIndex, liveIndexMarkerKey, "map live index failed",
	)
}

// readSnapshotDecoded returns the cached decoded list for the index, or maps
// the index inside one read-only transaction and stores the decoded list under
// the generation it was read at. A committed write drops the cache (see
// writeCommitted), so a decode that started before a write is never stored.
func (a *attentionStore) readSnapshotDecoded(
	ctx context.Context,
	live bool,
	index libkv.StoreTx[string, Item],
	markerKey string,
	decodeErr string,
) ([]storedItem, error) {
	if items, _ := a.readSnapshot.snapshot(live); items != nil {
		return items, nil
	}
	_, gen := a.readSnapshot.snapshot(live)
	items := make([]storedItem, 0)
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return index.Map(ctx, tx, func(ctx context.Context, key string, item Item) error {
			if key == markerKey {
				return nil
			}
			items = append(items, storedItem{key: key, item: item})
			return nil
		})
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, decodeErr)
	}
	a.readSnapshot.store(live, gen, items)
	return items, nil
}
