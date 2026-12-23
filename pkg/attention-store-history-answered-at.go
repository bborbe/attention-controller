// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the answered-at-ordered index, its batched lazy build and the
// history walk that reads an `answered_at` range from it. It lives beside
// attention-store-history-page.go rather than inside it because that file is the
// page/expiry contract and this one is the answered-at index's lifecycle.

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"sync/atomic"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// ErrAnsweredAtIndexBuilding is returned by a filtered history read while the
// one-time lazy build of the answered-at index is running in another caller.
//
// ⚠️ It exists so a caller arriving mid-build gets an explicit retryable error
// rather than a partial page: the index is only trustworthy once its marker is
// written, and the marker is written in the same transaction as the last batch.
var ErrAnsweredAtIndexBuilding = stderrors.New("answered-at index is building")

// answeredAtIndexBuildStateBucketName holds the resume cursor of an interrupted
// or in-progress answered-at index build, so the build can continue in the next
// batch/transaction instead of holding the write lock for the whole store.
var answeredAtIndexBuildStateBucketName = libkv.NewBucketName(
	"attention-answered-at-index-build",
)

// answeredAtIndexBuildCursorKey is the one key in the build-state bucket.
const answeredAtIndexBuildCursorKey = "cursor"

// answeredAtIndexBuildBatchSize is how many items one build transaction scans
// and indexes before releasing the write lock for the next batch.
//
// ⚠️ It is a var so a spec can lower it to force several batches and pause the
// build between them.
var answeredAtIndexBuildBatchSize = 2000

// answeredAtIndexBatchHook, when non-nil, runs after each build batch outside
// the write transaction. Production never sets it; a spec uses it to pause the
// build and write/answer mid-build.
var answeredAtIndexBatchHook func()

// answeredAtIndexBuild is the in-process guard that lets exactly one caller
// build the index; a second caller sees ErrAnsweredAtIndexBuilding instead of
// waiting on a lock for the whole walk.
type answeredAtIndexBuild struct {
	running atomic.Bool
}

// ensureAnsweredAtIndex builds the answered-at index on first use, in batches
// that each take and release the write lock, then returns nil.
//
// ⚠️ A concurrent caller arriving mid-build gets ErrAnsweredAtIndexBuilding —
// never a partial page and never a second builder. A build interrupted by a
// cancelled context leaves its cursor persisted, so the next call resumes.
func (a *attentionStore) ensureAnsweredAtIndex(ctx context.Context) error {
	built, err := a.answeredAtIndexBuilt(ctx)
	if err != nil || built {
		return err
	}
	if !a.answeredAtIndexBuild.running.CompareAndSwap(false, true) {
		return ErrAnsweredAtIndexBuilding
	}
	defer a.answeredAtIndexBuild.running.Store(false)
	// Re-checked under the guard: a build that just finished has written the
	// marker, and a second build would do the whole walk again.
	built, err = a.answeredAtIndexBuilt(ctx)
	if err != nil || built {
		return err
	}
	for {
		done, err := a.buildAnsweredAtIndexBatch(ctx)
		if err != nil {
			return err
		}
		if hook := answeredAtIndexBatchHook; hook != nil {
			hook()
		}
		if done {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// buildAnsweredAtIndexBatch scans one batch of the items bucket and indexes its
// answered items, persisting the next cursor — or, on the last batch, writes
// the built marker and clears the cursor in the same transaction.
func (a *attentionStore) buildAnsweredAtIndexBatch(ctx context.Context) (bool, error) {
	done := false
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		cursor, err := resolvedAnsweredAtIndexBuildCursor(ctx, tx)
		if err != nil {
			return err
		}
		// ⚠️ Create the index bucket in the SAME transaction as the cursor write:
		// a first batch with no answered items writes no entries, and without this
		// the bucket would be absent while the cursor exists — which
		// resolvedAnsweredAtIndexBuildCursor reads as a dropped index and rewinds
		// for ever.
		if _, err := tx.CreateBucketIfNotExists(ctx, attentionAnsweredAtIndexBucketName); err != nil {
			return errors.Wrap(ctx, err, "create answered-at index bucket failed")
		}
		bucket, err := tx.Bucket(ctx, AttentionStoreBucketName)
		if err != nil {
			if errors.Is(err, libkv.BucketNotFoundError) {
				done = true
				return finishAnsweredAtIndexBuild(ctx, tx, a.answeredAtIndex)
			}
			return errors.Wrap(ctx, err, "get items bucket failed")
		}
		next, exhausted, err := a.scanAnsweredAtIndexBatch(ctx, tx, bucket, cursor)
		if err != nil {
			return err
		}
		if !exhausted {
			return setAnsweredAtIndexBuildCursor(ctx, tx, next)
		}
		done = true
		return finishAnsweredAtIndexBuild(ctx, tx, a.answeredAtIndex)
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "build answered-at index failed")
	}
	return done, nil
}

// resolvedAnsweredAtIndexBuildCursor reads the resume cursor and discards a
// stale one.
//
// ⚠️ A cursor with no index bucket behind it is stale (the bucket was dropped
// after an interrupted build); resuming from it would skip every item before
// the cursor, so the build starts over instead.
func resolvedAnsweredAtIndexBuildCursor(ctx context.Context, tx libkv.Tx) (string, error) {
	cursor, err := answeredAtIndexBuildCursor(ctx, tx)
	if err != nil || cursor == "" {
		return cursor, err
	}
	if _, berr := tx.Bucket(ctx, attentionAnsweredAtIndexBucketName); berr != nil {
		if errors.Is(berr, libkv.BucketNotFoundError) {
			return "", nil
		}
		return "", errors.Wrap(ctx, berr, "get answered-at index bucket failed")
	}
	return cursor, nil
}

// scanAnsweredAtIndexBatch indexes up to answeredAtIndexBuildBatchSize items
// starting at cursor, and returns the next key to resume from (exhausted=false)
// or exhausted=true when the items bucket ended.
func (a *attentionStore) scanAnsweredAtIndexBatch(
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
	for ; it.Valid() && scanned < answeredAtIndexBuildBatchSize; it.Next() {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if err := a.indexOneAnsweredAtItem(ctx, tx, it.Item()); err != nil {
			return "", false, err
		}
		scanned++
	}
	if it.Valid() {
		return string(it.Item().Key()), false, nil
	}
	return "", true, nil
}

// indexOneAnsweredAtItem decodes one items-bucket entry and adds it to the
// answered-at index when it carries an answer.
func (a *attentionStore) indexOneAnsweredAtItem(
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
	if item.AnsweredAt == nil {
		return nil
	}
	if err := a.answeredAtIndex.Add(ctx, tx, answeredAtIndexKey(item), item); err != nil {
		return errors.Wrapf(ctx, err, "add answered-at index entry %s failed", key)
	}
	return nil
}

// answeredAtIndexBuildCursor reads the persisted resume cursor, or "" when the
// build has not started.
func answeredAtIndexBuildCursor(ctx context.Context, tx libkv.Tx) (string, error) {
	bucket, err := tx.Bucket(ctx, answeredAtIndexBuildStateBucketName)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return "", nil
		}
		return "", errors.Wrap(ctx, err, "get answered-at build state bucket failed")
	}
	entry, err := bucket.Get(ctx, []byte(answeredAtIndexBuildCursorKey))
	if err != nil {
		return "", errors.Wrap(ctx, err, "get answered-at build cursor failed")
	}
	if !entry.Exists() {
		return "", nil
	}
	var cursor string
	if err := entry.Value(func(v []byte) error {
		cursor = string(v)
		return nil
	}); err != nil {
		return "", errors.Wrap(ctx, err, "read answered-at build cursor failed")
	}
	return cursor, nil
}

// setAnsweredAtIndexBuildCursor persists the key the next batch starts at.
func setAnsweredAtIndexBuildCursor(ctx context.Context, tx libkv.Tx, cursor string) error {
	bucket, err := tx.CreateBucketIfNotExists(ctx, answeredAtIndexBuildStateBucketName)
	if err != nil {
		return errors.Wrap(ctx, err, "create answered-at build state bucket failed")
	}
	if err := bucket.Put(
		ctx, []byte(answeredAtIndexBuildCursorKey), []byte(cursor),
	); err != nil {
		return errors.Wrap(ctx, err, "write answered-at build cursor failed")
	}
	return nil
}

// finishAnsweredAtIndexBuild marks the index built and clears the cursor in the
// caller's transaction, so the marker can never be written while a stale cursor
// survives to mislead a later rebuild.
func finishAnsweredAtIndexBuild(
	ctx context.Context,
	tx libkv.Tx,
	index libkv.StoreTx[string, Item],
) error {
	if err := index.Add(ctx, tx, answeredAtIndexMarkerKey, Item{}); err != nil {
		return errors.Wrap(ctx, err, "mark answered-at index built failed")
	}
	bucket, err := tx.Bucket(ctx, answeredAtIndexBuildStateBucketName)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return nil
		}
		return errors.Wrap(ctx, err, "get answered-at build state bucket failed")
	}
	if err := bucket.Delete(ctx, []byte(answeredAtIndexBuildCursorKey)); err != nil {
		return errors.Wrap(ctx, err, "clear answered-at build cursor failed")
	}
	return nil
}

// answeredAtIndexBuilt reports whether the marker is present, in a read-only
// transaction.
func (a *attentionStore) answeredAtIndexBuilt(ctx context.Context) (bool, error) {
	var built bool
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		var err error
		built, err = a.answeredAtIndex.Exists(ctx, tx, answeredAtIndexMarkerKey)
		return err
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "check answered-at index failed")
	}
	return built, nil
}

// answeredAtIndexTimePrefix formats one answered_at bound as the index key
// prefix. `|` sorts above every digit, so `key < prefix` means strictly earlier
// than the bound and a key at the exact bound sorts at or above it.
func answeredAtIndexTimePrefix(t libtime.DateTime) string {
	return t.Time().UTC().Format(historyIndexKeyLayout) + historyIndexSeparator
}

// walkAnsweredAtPage walks the answered-at index newest-first within the
// filter's inclusive [AnsweredFrom, AnsweredTo] range and hands each page row to
// visit.
//
// ⚠️ Both bounds are INCLUSIVE: the seek lands at the greatest key <=
// toPrefix+"\xff", so an answer at exactly `to` is included, and the reverse
// walk breaks only on a key strictly below `fromPrefix`, so an answer at exactly
// `from` is included. One second outside either edge falls outside the key
// range and is never decoded.
func (a *attentionStore) walkAnsweredAtPage(
	ctx context.Context,
	tx libkv.Tx,
	limit int,
	offset int,
	filter historyMatcher,
	visit func(Item, []byte) error,
) (libtime.DateTime, error) {
	bucket, err := tx.Bucket(ctx, attentionAnsweredAtIndexBucketName)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return libtime.DateTime{}, nil
		}
		return libtime.DateTime{}, errors.Wrap(ctx, err, "get answered-at index bucket failed")
	}
	it := bucket.IteratorReverse()
	defer it.Close()
	now := a.currentDateTimeGetter.Now()
	var horizon libtime.DateTime
	skipped := 0
	kept := 0
	seekAnsweredAtIndex(it, filter)
	fromBound := answeredAtFromBound(filter)
	for ; it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return libtime.DateTime{}, err
		}
		inRange, stop := answeredAtKeyInRange(string(it.Item().Key()), fromBound)
		if stop {
			break
		}
		if !inRange {
			continue
		}
		item, keep, err := decodeAnsweredAtRow(ctx, filter, it.Item(), now)
		if err != nil {
			return libtime.DateTime{}, err
		}
		if !keep {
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
		if err := visit(item, nil); err != nil {
			return libtime.DateTime{}, err
		}
		kept++
	}
	return horizon, nil
}

// decodeAnsweredAtRow decodes one answered-at index entry and applies the
// matcher and History's expired-open narrowing. It is split out to keep the
// walk's cognitive complexity within the linter budget.
func decodeAnsweredAtRow(
	ctx context.Context,
	filter historyMatcher,
	entry libkv.Item,
	now libtime.DateTime,
) (Item, bool, error) {
	item, keep, err := filter.decode(ctx, entry)
	if err != nil {
		return Item{}, false, err
	}
	if !keep || historyPageRowExpired(&item, now) {
		return Item{}, false, nil
	}
	return item, true, nil
}

// seekAnsweredAtIndex positions the reverse cursor at the greatest answered_at
// key at or below the filter's upper bound, or at the newest entry when the
// filter has no upper bound.
func seekAnsweredAtIndex(it libkv.Iterator, filter historyMatcher) {
	if filter.answeredTo != nil {
		it.Seek([]byte(answeredAtIndexTimePrefix(*filter.answeredTo) + "\xff"))
		return
	}
	it.Rewind()
}

// answeredAtFromBound returns the lower-bound key prefix, or "" when unbounded.
func answeredAtFromBound(filter historyMatcher) string {
	if filter.answeredFrom == nil {
		return ""
	}
	return answeredAtIndexTimePrefix(*filter.answeredFrom)
}

// answeredAtKeyInRange decides one index key against the marker and the lower
// bound: keep=false+stop=false skips the marker, stop=true ends the walk.
func answeredAtKeyInRange(key string, fromBound string) (keep bool, stop bool) {
	if key == answeredAtIndexMarkerKey {
		return false, false
	}
	if fromBound != "" && key < fromBound {
		return false, true
	}
	return true, false
}
