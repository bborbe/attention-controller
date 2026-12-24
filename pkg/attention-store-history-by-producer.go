// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the producer-keyed history index and the walk a
// producer-filtered History page takes over it. It lives beside
// attention-store-history-page.go rather than inside attention-store-impl.go,
// which sits at the repository's 2000-line ceiling.

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"strings"
	"sync/atomic"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// attentionHistoryByProducerIndexBucketName is the bucket a producer-filtered
// History page walks instead of the whole history index.
//
// ⚠️ It exists because a `producer_id`-filtered History request — every
// session's answer-pointer / answer-drain hook polls
// `?producer_id=<session>&limit=1000` — walked the ENTIRE creation-ordered
// history index (~22k rows) in reverse and ran `bytes.Contains` over every row's
// full Item JSON to rule it out. Measured on the 2026-12-24 21:02 CET 180 s
// profile (v0.180.9): `HistoryJSON` 1.52 s = 0.84 % of one core, with
// `historyMatcher.decode` 1.30 s and `bytes.Contains` 1.22 s = 0.68 %; on the
// 20:37 30 s profile: 0.54 s of which `bytes.Contains` 0.45 s = 1.49 %. The
// history page cache is dropped on every store write, so each poll paid the
// full walk again.
//
// Like its six siblings it is a STORAGE layout and not a schema — [[Attention
// Item Schema]] is untouched by it — and it is derived data, rebuildable from
// the items bucket.
var attentionHistoryByProducerIndexBucketName = libkv.NewBucketName(
	"attention-history-by-producer",
)

// historyByProducerIndexMarkerKey marks the producer-keyed history index as
// BUILT, with the same spelling and the same reasoning as its siblings: `!`
// (0x21) sorts below every character a real key can begin with.
const historyByProducerIndexMarkerKey = "!"

// historyByProducerIndexSeparator joins the producer id to the time-ordered key.
// A NUL cannot appear in a producer id (they are session ids), and the
// fixed-width time prefix plus the item id makes the rest of the key total.
const historyByProducerIndexSeparator = "\x00"

// historyByProducerIndexKey derives the producer-keyed history index key: the
// producer id, a NUL, then the history index's own time-ordered key, so one
// producer's entries sort newest-first under a reverse cursor exactly as the
// history index does.
func historyByProducerIndexKey(producerID ProducerID, item Item) string {
	return producerID.String() + historyByProducerIndexSeparator + timeOrderedIndexKey("", item)
}

// historyByProducerIndexKeyFunc adapts historyByProducerIndexKey to indexKeyFunc
// so `reconcileIndex` and `rebuildIndex` stay single functions.
func historyByProducerIndexKeyFunc(_ string, item Item) string {
	return historyByProducerIndexKey(item.ProducerID, item)
}

// reconcileHistoryByProducerIndex keeps the producer-keyed history index in
// line with one item.
//
// ⚠️ The key is derived from `CreatedAt`, which `updateExistingIfLive` rewrites
// on a duplicate-suppressed push, so `previous` is needed to remove the key the
// item held before this write — the same reason the history index takes it.
func (a *attentionStore) reconcileHistoryByProducerIndex(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	previous *Item,
) error {
	if previous != nil {
		oldKey := historyByProducerIndexKey(previous.ProducerID, *previous)
		if newKey := historyByProducerIndexKey(item.ProducerID, item); oldKey != newKey {
			if err := a.removeIndexKey(
				ctx,
				tx,
				a.historyByProducerIndex,
				oldKey,
				"history-by-producer",
			); err != nil {
				return err
			}
		}
	}
	return a.reconcileIndex(
		ctx,
		tx,
		a.historyByProducerIndex,
		"history-by-producer",
		item,
		true,
		historyByProducerIndexKeyFunc,
	)
}

// ErrHistoryByProducerIndexBuilding is returned by a producer-filtered history
// read while the producer-keyed history index is being built; the caller
// retries after Retry-After instead of waiting on a lock for the whole walk.
var ErrHistoryByProducerIndexBuilding = stderrors.New(
	"history-by-producer index is building",
)

// historyByProducerBuildStateBucketName holds the resume cursor of an
// interrupted producer-keyed history index build.
var historyByProducerBuildStateBucketName = libkv.NewBucketName(
	"attention-history-by-producer-build-state",
)

// historyByProducerBuildCursorKey is the one key in the build-state bucket.
const historyByProducerBuildCursorKey = "cursor"

// historyByProducerBuildBatchSize is how many items one build transaction scans
// and indexes before releasing the write lock for the next batch.
//
// ⚠️ The build MUST be batched and resumable. A single transaction over the
// whole items bucket measured ~6 s on the live store, and every caller that
// triggers the build is an HTTP request whose context is cancelled long before
// that — the first deployed build rolled back on every attempt with `context
// canceled` and served 500s for ever. A batch commits its cursor, so a
// cancelled request loses at most the current batch and the next call resumes.
var historyByProducerBuildBatchSize = 2000

// historyByProducerBatchHook, when non-nil, runs after each build batch outside
// the write transaction. Production never sets it; a spec uses it to pause the
// build and cancel mid-way.
var historyByProducerBatchHook func()

// historyByProducerBuild is the in-process guard that lets exactly one caller
// build the index; a second caller sees ErrHistoryByProducerIndexBuilding
// instead of waiting on a lock for the whole walk.
type historyByProducerBuild struct {
	running atomic.Bool
}

// ensureHistoryByProducerIndex builds the producer-keyed history index if it has
// not been built, and is a no-op otherwise.
//
// Same shape as ensureAnsweredAtIndex: batches that each take and release the
// write lock, a persisted resume cursor, and a single builder — a concurrent
// caller arriving mid-build gets ErrHistoryByProducerIndexBuilding rather than
// waiting or starting a second build.
func (a *attentionStore) ensureHistoryByProducerIndex(ctx context.Context) error {
	return ensureBatchedIndexBuild(
		ctx,
		&a.historyByProducerBuild.running,
		ErrHistoryByProducerIndexBuilding,
		a.historyByProducerIndexBuilt,
		a.buildHistoryByProducerBatch,
		func() {
			if hook := historyByProducerBatchHook; hook != nil {
				hook()
			}
		},
	)
}

// historyByProducerBuildSpec describes the producer-keyed history index build
// to the shared batched builder.
func (a *attentionStore) historyByProducerBuildSpec() batchedIndexSpec {
	return batchedIndexSpec{
		name:        "history-by-producer",
		indexBucket: attentionHistoryByProducerIndexBucketName,
		index:       a.historyByProducerIndex,
		markerKey:   historyByProducerIndexMarkerKey,
		stateBucket: historyByProducerBuildStateBucketName,
		cursorKey:   historyByProducerBuildCursorKey,
		scan:        a.scanHistoryByProducerBatch,
	}
}

// buildHistoryByProducerBatch scans one batch of the items bucket and indexes
// it, persisting the next cursor — or, on the last batch, writing the built
// marker and clearing the cursor in the same transaction.
func (a *attentionStore) buildHistoryByProducerBatch(ctx context.Context) (bool, error) {
	return a.buildBatchedIndexBatch(ctx, a.historyByProducerBuildSpec())
}

// scanHistoryByProducerBatch indexes up to historyByProducerBuildBatchSize
// items starting at cursor, and returns the next key to resume from
// (exhausted=false) or exhausted=true when the items bucket ended.
func (a *attentionStore) scanHistoryByProducerBatch(
	ctx context.Context,
	tx libkv.Tx,
	bucket libkv.Bucket,
	cursor string,
) (string, bool, error) {
	it := bucket.Iterator()
	defer it.Close()
	if cursor == "" {
		it.Rewind()
	} else {
		it.Seek([]byte(cursor))
	}
	scanned := 0
	for ; it.Valid() && scanned < historyByProducerBuildBatchSize; it.Next() {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if err := a.indexOneHistoryByProducerItem(ctx, tx, it.Item()); err != nil {
			return "", false, err
		}
		scanned++
	}
	if it.Valid() {
		return string(it.Item().Key()), false, nil
	}
	return "", true, nil
}

// indexOneHistoryByProducerItem decodes one items-bucket entry and adds it to
// the producer-keyed history index. Every item belongs: the index serves a
// producer-filtered History page, which reports every state of that producer's
// items.
func (a *attentionStore) indexOneHistoryByProducerItem(
	ctx context.Context,
	tx libkv.Tx,
	entry libkv.Item,
) error {
	key := string(entry.Key())
	var item Item
	if err := entry.Value(func(v []byte) error {
		return json.Unmarshal(v, &item)
	}); err != nil {
		return errors.Wrapf(ctx, err, "decode item %s failed", key)
	}
	if err := a.historyByProducerIndex.Add(
		ctx,
		tx,
		historyByProducerIndexKey(item.ProducerID, item),
		item,
	); err != nil {
		return errors.Wrapf(ctx, err, "add history-by-producer index entry %s failed", key)
	}
	return nil
}

// historyByProducerIndexBuilt reports whether the marker is present, in a
// read-only transaction.
func (a *attentionStore) historyByProducerIndexBuilt(ctx context.Context) (bool, error) {
	var built bool
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		var err error
		built, err = a.historyByProducerIndex.Exists(
			ctx,
			tx,
			historyByProducerIndexMarkerKey,
		)
		return err
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "check history-by-producer index failed")
	}
	return built, nil
}

// producerHistoryCursor is one producer's reverse cursor over the producer-keyed
// history index, positioned at its current row.
type producerHistoryCursor struct {
	prefix string
	it     libkv.Iterator
	// suffix is the current row's time-ordered key (the key after the producer
	// prefix), which is what the merge orders by.
	suffix string
	valid  bool
}

// newProducerHistoryCursor positions a reverse cursor on the producer's newest
// row. ⚠️ libkv's reverse Seek positions at the greatest key <= the target, so
// it seeks to an upper bound (`prefix + "\xff"`) rather than to the bare prefix,
// which would land below the producer's range and return zero rows.
func newProducerHistoryCursor(
	bucket libkv.Bucket,
	producer ProducerID,
) *producerHistoryCursor {
	prefix := producer.String() + historyByProducerIndexSeparator
	cursor := &producerHistoryCursor{prefix: prefix, it: bucket.IteratorReverse()}
	cursor.it.Seek([]byte(prefix + "\xff"))
	cursor.advance()
	return cursor
}

// advance moves the cursor past rows outside the producer's prefix until it
// lands on the producer's next row or runs out.
func (c *producerHistoryCursor) advance() {
	for c.it.Valid() {
		key := string(c.it.Item().Key())
		if key == historyByProducerIndexMarkerKey || key == batchedIndexBuildingKey {
			c.it.Next()
			continue
		}
		if !strings.HasPrefix(key, c.prefix) {
			c.valid = false
			return
		}
		c.suffix = key[len(c.prefix):]
		c.valid = true
		return
	}
	c.valid = false
}

// next steps to the producer's next row.
func (c *producerHistoryCursor) next() {
	c.it.Next()
	c.advance()
}

// walkHistoryByProducerPage walks the producer-keyed history index for the
// producers the filter names, newest-first across all of them, and hands each
// page row to visit.
//
// It mirrors walkHistoryPage's rules — the expired-OPEN skip, the horizon
// before the offset, the offset and limit bounds — so a producer-filtered page
// is the same page the whole-index walk produced. The difference is the
// population: it reads only the named producers' rows instead of every row in
// the history index.
func (a *attentionStore) walkHistoryByProducerPage(
	ctx context.Context,
	tx libkv.Tx,
	limit int,
	offset int,
	filter historyMatcher,
	visit func(Item, []byte) error,
) (libtime.DateTime, error) {
	bucket, err := tx.Bucket(ctx, attentionHistoryByProducerIndexBucketName)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return libtime.DateTime{}, nil
		}
		return libtime.DateTime{}, errors.Wrap(
			ctx,
			err,
			"get history-by-producer index bucket failed",
		)
	}
	cursors := newProducerHistoryCursors(bucket, filter.producerIDs())
	defer closeProducerHistoryCursors(cursors)
	// One `now` for the whole walk, matching walkHistoryPage: a deadline crossed
	// mid-walk must not drop a row from a set the caller is counting.
	now := a.currentDateTimeGetter.Now()
	var horizon libtime.DateTime
	skipped := 0
	kept := 0
	for {
		select {
		case <-ctx.Done():
			return libtime.DateTime{}, ctx.Err()
		default:
		}
		cursor := newestProducerHistoryCursor(cursors)
		if cursor == nil {
			break
		}
		item, raw, keep, err := historyPageRow(ctx, cursor.it.Item(), filter)
		if err != nil {
			return libtime.DateTime{}, err
		}
		cursor.next()
		if !keep {
			continue
		}
		if historyPageRowExpired(&item, now) {
			continue
		}
		horizon = historyPageHorizon(horizon, item)
		if skipped < offset {
			skipped++
			continue
		}
		if historyPageFull(limit, kept) {
			break
		}
		if err := visit(item, raw); err != nil {
			return libtime.DateTime{}, err
		}
		kept++
	}
	return horizon, nil
}

// newProducerHistoryCursors builds one reverse cursor per producer.
func newProducerHistoryCursors(
	bucket libkv.Bucket,
	producers []ProducerID,
) []*producerHistoryCursor {
	cursors := make([]*producerHistoryCursor, 0, len(producers))
	for _, producer := range producers {
		cursors = append(cursors, newProducerHistoryCursor(bucket, producer))
	}
	return cursors
}

// closeProducerHistoryCursors closes every cursor's iterator.
func closeProducerHistoryCursors(cursors []*producerHistoryCursor) {
	for _, cursor := range cursors {
		cursor.it.Close()
	}
}

// newestProducerHistoryCursor returns the valid cursor whose current row has the
// greatest time-ordered suffix, or nil when none is valid.
func newestProducerHistoryCursor(
	cursors []*producerHistoryCursor,
) *producerHistoryCursor {
	var newest *producerHistoryCursor
	for _, cursor := range cursors {
		if !cursor.valid {
			continue
		}
		if newest == nil || cursor.suffix > newest.suffix {
			newest = cursor
		}
	}
	return newest
}
