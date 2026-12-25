// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"sync/atomic"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
)

// batchedIndexSpec describes one derived index built lazily in resumable
// batches: the index bucket and its built marker, the build-state bucket and
// cursor, and the scanner that indexes one batch of items.
//
// ⚠️ It is shared by the two indexes that build in resumable batches (the
// answered-at index and the producer-keyed history index). Both used to carry
// their own copy of the batch transaction and the cursor helpers, which `dupl`
// rejected — the batch transaction is the part that must never drift: a build
// interrupted by a cancelled context must leave its persisted cursor in place
// for the next call to resume.
type batchedIndexSpec struct {
	name        string
	indexBucket libkv.BucketName
	index       libkv.StoreTx[string, Item]
	markerKey   string
	stateBucket libkv.BucketName
	cursorKey   string
	scan        func(ctx context.Context, tx libkv.Tx, bucket libkv.Bucket, cursor string) (string, bool, error)
}

// batchedIndexBuildingKey marks a batched index build as IN PROGRESS inside the
// index bucket itself, beside the built marker.
//
// ⚠️ The in-progress state must live in the index bucket, not only in the
// build-state bucket. A cursor is only meaningful while the index bucket it
// describes still holds what the build had indexed: if the index bucket is
// dropped after an interruption, any ordinary write recreates it (for the
// producer-keyed history index every write does, via reconcileIndexes), and a
// cursor that survived in a separate state bucket would then be trusted — the
// build would skip every item before the cursor and write the built marker,
// permanently omitting those rows from producer-filtered history. Dropping the
// index bucket drops this marker with it, so a cursor whose building marker is
// absent is recognised as stale and the build starts over.
const batchedIndexBuildingKey = "\x01build"

// buildBatchedIndexBatch scans one batch of the items bucket for spec and
// persists the next cursor — or, on the last batch, writes the built marker and
// clears the cursor in the same transaction.
func (a *attentionStore) buildBatchedIndexBatch(
	ctx context.Context,
	spec batchedIndexSpec,
) (bool, error) {
	done := false
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		cursor, err := resolvedBatchedIndexBuildCursor(ctx, tx, spec)
		if err != nil {
			return err
		}
		if err := ensureBatchedIndexBucket(ctx, tx, spec); err != nil {
			return err
		}
		bucket, err := batchedItemsBucket(ctx, tx)
		if err != nil {
			return err
		}
		if bucket == nil {
			done = true
			return finishBatchedIndexBuild(ctx, tx, spec)
		}
		next, exhausted, err := spec.scan(ctx, tx, bucket, cursor)
		if err != nil {
			return err
		}
		if !exhausted {
			return setBatchedIndexBuildCursor(ctx, tx, spec, next)
		}
		done = true
		return finishBatchedIndexBuild(ctx, tx, spec)
	})
	if err != nil {
		return false, errors.Wrapf(ctx, err, "build %s index failed", spec.name)
	}
	return done, nil
}

// ensureBatchedIndexBucket creates the index bucket in the SAME transaction as
// the cursor write: without this a first batch that indexes nothing would leave
// a cursor with no bucket behind it, which resolvedBatchedIndexBuildCursor
// reads as a dropped index and rewinds for ever.
func ensureBatchedIndexBucket(
	ctx context.Context,
	tx libkv.Tx,
	spec batchedIndexSpec,
) error {
	if _, err := tx.CreateBucketIfNotExists(ctx, spec.indexBucket); err != nil {
		return errors.Wrapf(ctx, err, "create %s index bucket failed", spec.name)
	}
	return nil
}

// batchedItemsBucket returns the items bucket, or nil when it does not exist
// (an empty store).
func batchedItemsBucket(ctx context.Context, tx libkv.Tx) (libkv.Bucket, error) {
	bucket, err := tx.Bucket(ctx, AttentionStoreBucketName)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return nil, nil
		}
		return nil, errors.Wrap(ctx, err, "get items bucket failed")
	}
	return bucket, nil
}

// resolvedBatchedIndexBuildCursor reads the resume cursor and discards a stale
// one. A cursor is stale when the index bucket it describes is gone, or when
// the bucket exists but carries no in-progress marker — the bucket was
// recreated by a write after the interruption, so resuming from the cursor
// would skip every item before it. Either way the build starts over instead.
func resolvedBatchedIndexBuildCursor(
	ctx context.Context,
	tx libkv.Tx,
	spec batchedIndexSpec,
) (string, error) {
	cursor, err := batchedIndexBuildCursor(ctx, tx, spec)
	if err != nil || cursor == "" {
		return cursor, err
	}
	if _, berr := tx.Bucket(ctx, spec.indexBucket); berr != nil {
		if errors.Is(berr, libkv.BucketNotFoundError) {
			return "", nil
		}
		return "", errors.Wrapf(ctx, berr, "get %s index bucket failed", spec.name)
	}
	building, berr := spec.index.Exists(ctx, tx, batchedIndexBuildingKey)
	if berr != nil {
		return "", errors.Wrapf(ctx, berr, "check %s build marker failed", spec.name)
	}
	if !building {
		return "", nil
	}
	return cursor, nil
}

// batchedIndexBuildCursor reads the persisted resume cursor, or "" when the
// build has not started.
func batchedIndexBuildCursor(
	ctx context.Context,
	tx libkv.Tx,
	spec batchedIndexSpec,
) (string, error) {
	bucket, err := tx.Bucket(ctx, spec.stateBucket)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return "", nil
		}
		return "", errors.Wrapf(ctx, err, "get %s build state bucket failed", spec.name)
	}
	entry, err := bucket.Get(ctx, []byte(spec.cursorKey))
	if err != nil {
		return "", errors.Wrapf(ctx, err, "get %s build cursor failed", spec.name)
	}
	if !entry.Exists() {
		return "", nil
	}
	var cursor string
	if err := entry.Value(func(v []byte) error {
		cursor = string(v)
		return nil
	}); err != nil {
		return "", errors.Wrapf(ctx, err, "read %s build cursor failed", spec.name)
	}
	return cursor, nil
}

// setBatchedIndexBuildCursor persists the key the next batch starts at.
func setBatchedIndexBuildCursor(
	ctx context.Context,
	tx libkv.Tx,
	spec batchedIndexSpec,
	cursor string,
) error {
	bucket, err := tx.CreateBucketIfNotExists(ctx, spec.stateBucket)
	if err != nil {
		return errors.Wrapf(ctx, err, "create %s build state bucket failed", spec.name)
	}
	if err := bucket.Put(ctx, []byte(spec.cursorKey), []byte(cursor)); err != nil {
		return errors.Wrapf(ctx, err, "write %s build cursor failed", spec.name)
	}
	if err := spec.index.Add(ctx, tx, batchedIndexBuildingKey, Item{}); err != nil {
		return errors.Wrapf(ctx, err, "mark %s index building failed", spec.name)
	}
	return nil
}

// finishBatchedIndexBuild marks the index built and clears the cursor in the
// caller's transaction, so the marker can never be written while a stale cursor
// survives to mislead a later rebuild.
func finishBatchedIndexBuild(
	ctx context.Context,
	tx libkv.Tx,
	spec batchedIndexSpec,
) error {
	if err := spec.index.Add(ctx, tx, spec.markerKey, Item{}); err != nil {
		return errors.Wrapf(ctx, err, "mark %s index built failed", spec.name)
	}
	if err := spec.index.Remove(ctx, tx, batchedIndexBuildingKey); err != nil {
		return errors.Wrapf(ctx, err, "clear %s build marker failed", spec.name)
	}
	bucket, err := tx.Bucket(ctx, spec.stateBucket)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return nil
		}
		return errors.Wrapf(ctx, err, "get %s build state bucket failed", spec.name)
	}
	if err := bucket.Delete(ctx, []byte(spec.cursorKey)); err != nil {
		return errors.Wrapf(ctx, err, "clear %s build cursor failed", spec.name)
	}
	return nil
}

// ensureBatchedIndexBuild runs the shared single-builder loop of a lazily built
// derived index: it checks the built marker, takes the in-process guard, and
// runs batch until it reports done or the context ends. A caller that finds the
// guard held gets buildingErr instead of waiting on a lock for the whole walk.
func ensureBatchedIndexBuild(
	ctx context.Context,
	guard *atomic.Bool,
	buildingErr error,
	built func(context.Context) (bool, error),
	batch func(context.Context) (bool, error),
	afterBatch func(),
) error {
	ok, err := built(ctx)
	if err != nil || ok {
		return err
	}
	if !guard.CompareAndSwap(false, true) {
		return buildingErr
	}
	defer guard.Store(false)
	// Re-checked under the guard: a build that just finished has written the
	// marker, and a second build would do the whole walk again.
	ok, err = built(ctx)
	if err != nil || ok {
		return err
	}
	for {
		done, err := batch(ctx)
		if err != nil {
			return err
		}
		if afterBatch != nil {
			afterBatch()
		}
		if done {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// This file holds the store's DERIVED INDEXES: the bucket names, the built
// markers, the key functions and the reconcile/remove helpers they share.
//
// ⚠️ It is a split by responsibility rather than by line count, and it was made
// when `attention-store-impl.go` reached 1937 lines against `revive`'s
// `file-length-limit: max: 2000`. The indexes it declares are one subject:
// each is a copy of the items bucket's data in a shape one read can use, each is
// rebuildable from that bucket, and each is maintained by `reconcileIndexes` on
// the way in and `removeIndexEntry` on the way out.
//
// ⚠️ `rebuildIndex` and the three `ensure*` / `*Built` pairs deliberately STAY in
// `attention-store-impl.go`. `rebuildIndex` holds the only surviving
// `a.store.Map` call site, and moving it would make that fact un-greppable from
// the file the index comment names.

// attentionLiveIndexBucketName is the bucket the read scans instead of the
// items bucket. It holds a copy of every item whose state is not `ClosedState`
// — the exact set `classifyForRead` can keep or remove — keyed by the same item
// id, so a read decodes the live population rather than the whole store.
//
// ⚠️ It is a STORAGE layout, not a schema: [[Attention Item Schema]] is
// untouched by it, which is what the task's SC5 requires. The bucket is derived
// data and can be rebuilt from the items bucket at any time, which is what
// makes a lost or suspect index recoverable rather than corrupting.
var attentionLiveIndexBucketName = libkv.NewBucketName("attention-live-index")

// liveIndexMarkerKey marks the live index as BUILT.
//
// ⚠️ Its presence is load-bearing and the bucket's own existence is NOT a
// substitute: `putItem` creates the bucket on the first write, so a store that
// takes a write before its first read would otherwise look "built" while
// holding one entry — and the read would silently UNDER-return, which is the
// failure mode this whole design is guarded against.
//
// `!` (0x21) sorts before every character a UUID can contain (hex digits and
// `-`, 0x2D and up), so it can never collide with an item id, and the scan
// skips it by key.
const liveIndexMarkerKey = "!"

// attentionOpenIndexBucketName is the bucket the OPEN-ONLY read scans. It holds
// a copy of every item whose state is `OpenState`, keyed by the same item id.
//
// ⚠️ It exists because the live index admits `answered` items and the JSON read
// API every supervisor polls does not want them: `Read` decoded the whole live
// index and then threw the answered half away in `classifyForRead` — measured
// 2026-10-03 at 2,547 decoded to return 16. The answered max age bounds that
// backlog; this index is what stops it coming back, because the open-only read
// then costs the OPEN population whatever the backlog does.
//
// Like the live index it is a STORAGE layout and not a schema — the item schema
// is untouched — and it is derived data, rebuildable from the items bucket.
var attentionOpenIndexBucketName = libkv.NewBucketName("attention-open-index")

// openIndexMarkerKey marks the open index as BUILT. It carries the same spelling
// as the live index's marker because the two live in different buckets, so `!`
// in either means the same thing to a reader.
const openIndexMarkerKey = "!"

// attentionHistoryIndexBucketName is the bucket `History` scans. It holds a copy
// of every item — History never filters on state or liveness — its one narrowing is an expired OPEN item, which is neither what resolved nor what escalated — keyed by
// `created_at|item_id` rather than by the item id, so a cursor reads it
// NEWEST-FIRST and a page costs the page rather than the store.
//
// ⚠️ It exists because `History` was an unbounded scan: it decoded all 22,381
// rows (~18.8 MB) on every request, including the ~19,500 closed ones. Bounding
// that scan without an ordering would have returned an ARBITRARY page — item ids
// are random 128-bit hex (`item-id-generator.go`), so items-bucket key order
// carries no time meaning, and "the first 1000" would be a different 1000 on
// every store. An index is what makes the bound mean something.
//
// Like the live and open indexes it is a STORAGE layout and not a schema — the
// item schema is untouched — and it is derived data, rebuildable from the items
// bucket.
var attentionHistoryIndexBucketName = libkv.NewBucketName("attention-history-index")

// historyIndexMarkerKey marks the history index as BUILT, with the same spelling
// and the same reasoning as its two siblings. `!` (0x21) still sorts before every
// key this index holds, because those begin with a digit (0x30).
const historyIndexMarkerKey = "!"

// historyIndexKeyLayout is the fixed-width time prefix of a history index key.
//
// ⚠️ Fixed width is load-bearing, and `time.RFC3339Nano` is the trap here rather
// than the obvious choice. It TRIMS trailing zeros in the fraction, so an item
// created at exactly `…:37Z` and one at `…:37.1Z` produce `…37Z` and `…37.1Z` —
// and lexicographically `.` (0x2E) sorts before `Z` (0x5A), putting 37.1 BEFORE
// 37. The index would then return a newest-first page that is not newest-first,
// silently, and only for the items whose timestamps happened to fall on a whole
// second. Nine fixed digits removes the ambiguity.
//
// The trailing `Z` normalizes to UTC, so the keys of items created in different
// local offsets still sort against one another.
const historyIndexKeyLayout = "2006-01-02T15:04:05.000000000Z"

// historyIndexSeparator joins the time prefix to the item id. It sorts above
// every character in the prefix and in a hex id, so it can never be confused
// with either, and it makes the id recoverable by splitting on the LAST
// occurrence.
const historyIndexSeparator = "|"

// attentionAnsweredAtIndexBucketName is the bucket that holds every ANSWERED
// item keyed by `answered_at|item_id`, so the history read narrowed by an
// `answered_at` range walks only that range instead of the whole
// creation-ordered history index.
//
// ⚠️ It exists because the history index is keyed by `created_at` and an item
// created arbitrarily long ago can be answered inside any window, so no
// creation-time lower bound is sound — without this index the range read is a
// whole-history walk. Like its siblings it is a STORAGE layout and not a schema
// and is derived data, rebuildable from the items bucket.
var attentionAnsweredAtIndexBucketName = libkv.NewBucketName("attention-answered-at-index")

// answeredAtIndexMarkerKey marks the answered-at index as BUILT, with the same
// spelling and the same reasoning as its siblings: `!` (0x21) sorts below every
// character a real key can begin with (a time prefix starts with a digit).
const answeredAtIndexMarkerKey = "!"

// answeredAtIndexKey derives the answered-at index key: the fixed-width UTC
// answered time, the shared separator, then the item id so two items answered in
// one nanosecond cannot collide.
func answeredAtIndexKey(item Item) string {
	return item.AnsweredAt.Time().UTC().Format(historyIndexKeyLayout) +
		historyIndexSeparator + item.ItemID.String()
}

// attentionDedupIndexBucketName is the bucket `Push` resolves duplicate
// suppression against. It holds a copy of every item whose state is
// `OpenState`, keyed on `producer_id` and `dedup_key` rather than on the item
// id — the one index in this file whose key is not the items-bucket key.
//
// ⚠️ It is OPEN-ONLY, and that is the point rather than a filter: suppression
// only ever collapses onto an open row, so `findOpenByDedupKey`'s state guard
// is satisfied by construction and the index can never return a row the old
// scan would have skipped.
//
// Like the live, open and history indexes it is a STORAGE layout and not a
// schema — the item schema is untouched — and it is derived data, rebuildable
// from the items bucket.
var attentionDedupIndexBucketName = libkv.NewBucketName("attention-dedup-index")

// dedupIndexMarkerKey marks the dedup index as BUILT, with the same spelling
// and the same reasoning as its three siblings.
//
// ⚠️ It cannot collide with a real key, and by LENGTH rather than by sort
// order: every key this index holds is `producer_id + "\x00" + dedup_key`,
// both halves validated non-empty, so the shortest real key is three bytes
// while the marker is one.
const dedupIndexMarkerKey = "!"

// dedupIndexSeparator joins the producer id to the dedup key. It is the same
// `"\x00"` the answered record's `askIdentity` uses between the dedup key and
// the payload, so one separator spells every identity in this file and the two
// cannot drift apart.
//
// ⚠️ The join is NOT injective — `("a\x00b", "c")` and `("a", "b\x00c")` produce
// one key. The scan this index replaces compared the two FIELDS and could not
// conflate them. It is theoretical here rather than merely unlikely: both halves
// are validated only `NotEmptyString` (`attention-store.go`), so nothing forbids
// an embedded NUL, but the values are session ids and gate names, and a NUL would
// have to be crafted. Kept for the consistency above; a length-prefixed encoding
// would be the fix if a producer ever emits one.
const dedupIndexSeparator = "\x00"

// indexKeyFunc derives one index's key for one item.
//
// ⚠️ The items-bucket key is passed rather than re-derived, because the live and
// open indexes ARE keyed by it and the history index is not. Both live behind
// this one type so `reconcileIndex` and `rebuildIndex` stay single functions:
// three near-identical copies is the shape `dupl` already rejected once on this
// file, and the second copy is the one that drifts.
type indexKeyFunc func(bucketKey string, item Item) string

// itemIDIndexKey keys an index by the item id — the items-bucket key, unchanged.
// The live and open indexes use it.
func itemIDIndexKey(bucketKey string, _ Item) string { return bucketKey }

// timeOrderedIndexKey derives the history index key: the fixed-width UTC
// creation time, a separator, then the item id.
//
// ⚠️ The id is appended rather than left implicit because two items CAN share a
// nanosecond — a batch push writes several inside one transaction — and a key
// collision would silently drop one of them from the history. The id makes the
// key total.
func timeOrderedIndexKey(_ string, item Item) string {
	return item.CreatedAt.Time().UTC().Format(historyIndexKeyLayout) +
		historyIndexSeparator + item.ItemID.String()
}

// dedupIndexKeyOf derives the index key from the two fields suppression
// compares. It is the single spelling of that key: the lookup and the entry
// are built by this one function.
func dedupIndexKeyOf(producerID ProducerID, dedupKey DedupKey) string {
	return producerID.String() + dedupIndexSeparator + dedupKey.String()
}

// dedupIndexKey adapts dedupIndexKeyOf to indexKeyFunc so `rebuildIndex`
// stays a single function. ⚠️ The items-bucket key is ignored because this
// index is not keyed by it.
func dedupIndexKey(_ string, item Item) string {
	return dedupIndexKeyOf(item.ProducerID, item.DedupKey)
}

// liveIndexWorthy reports whether an item belongs in the live index.
//
// ⚠️ The predicate is deliberately "not closed" rather than "is open or
// answered". `classifyForRead` keeps or removes only for `OpenState` and — when
// asked — `AnsweredState`, so excluding exactly the closed items is equivalent
// today, and a state added to the schema later lands IN the index by default.
// That is the safe direction: over-including costs decodes, while
// under-including makes the read return less than it should, silently.
func liveIndexWorthy(item Item) bool {
	return item.State != ClosedState
}

// openIndexWorthy reports whether an item belongs in the open-only index, which
// is the exact set `Read` can keep: an answered item is dropped by
// `classifyForRead` when includeAnswered is false, so indexing it would only
// make the open-only read decode something it discards.
//
// ⚠️ The DEDUP index reuses this predicate rather than declaring its own. It is
// the same set suppression can collapse onto, so a second predicate spelling
// the same test would be the copy that drifts.
func openIndexWorthy(item Item) bool {
	return item.State == OpenState
}

// markIndexesBuilt marks every derived index as built, inside the caller's
// transaction. `putItem` runs it only when the items bucket did not exist before
// that write, so the indexes — which the same write has just maintained — are
// complete by construction.
//
// ⚠️ One loop rather than five nested calls. `putItem`'s `firstEver` branch is
// already the deepest block in that function, and the fifth `if err := …` there
// tripped `nestif` (complexity 4). The set is the same one `reconcileIndexes`
// maintains, so an index added later belongs in both.
//
// ⚠️ The history index is deliberately absent, as it always was: its marker is
// written by `ensureHistoryIndex`, which builds it from the whole items bucket.
// Marking it here would claim a build that had never seen the pre-existing rows.
func (a *attentionStore) markIndexesBuilt(ctx context.Context, tx libkv.Tx) error {
	for _, index := range []struct {
		store libkv.StoreTx[string, Item]
		key   string
		name  string
	}{
		{a.liveIndex, liveIndexMarkerKey, "live"},
		{a.openIndex, openIndexMarkerKey, "open"},
		{a.dedupIndex, dedupIndexMarkerKey, "dedup"},
		{a.answeredIndex, answeredIndexMarkerKey, "answered"},
		{a.answeredByProducerIndex, answeredByProducerIndexMarkerKey, "answered-by-producer"},
		{a.answeredAtIndex, answeredAtIndexMarkerKey, "answered-at"},
		{
			a.historyByProducerIndex,
			historyByProducerIndexMarkerKey,
			"history-by-producer",
		},
	} {
		if err := index.store.Add(ctx, tx, index.key, Item{}); err != nil {
			return errors.Wrapf(ctx, err, "mark %s index built failed", index.name)
		}
	}
	return nil
}

// reconcileIndexes brings ALL SIX derived indexes in line with one item: the
// live index holds everything not closed, the open-only index holds open items
// only, the dedup index holds open items keyed by producer and dedup key, the
// answered index holds one entry per answered ASK, the answered-by-producer
// index holds every answered item keyed by producer and time, and the history
// index holds everything, keyed by creation time.
//
// ⚠️ One function for all six rather than six call sites that must agree. An
// item moving between states has to leave one index as it enters the other, and
// splitting that across callers is how an index silently drifts — the failure
// `rebuildIndex` exists to repair.
func (a *attentionStore) reconcileIndexes(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	previous *Item,
) error {
	if err := a.reconcileIndex(
		ctx, tx, a.liveIndex, "live", item, liveIndexWorthy(item), itemIDIndexKey,
	); err != nil {
		return err
	}
	if err := a.reconcileIndex(
		ctx, tx, a.openIndex, "open", item, openIndexWorthy(item), itemIDIndexKey,
	); err != nil {
		return err
	}
	// ⚠️ The dedup index takes no `previous`, unlike the history block below, and
	// the reason is that its key cannot MOVE. It is derived from `ProducerID` and
	// `DedupKey`, the two fields `updateExistingIfLive` never rewrites, so the
	// key an item had before a suppressed push is the key it has after. History
	// is the only index whose key is derived from a field a rewrite touches
	// (`CreatedAt`), which is why it is the only one that needs the previous item.
	if err := a.reconcileDedupIndex(ctx, tx, item); err != nil {
		return err
	}
	// ⚠️ The answered record is the one index whose entry is NOT owned by the
	// item that writes it: it is keyed by the ASK, and every re-raise of that
	// ask shares the key. Its reconcile therefore only ever adds — see
	// reconcileAnsweredIndex — because the generic remove-on-unworthy would erase
	// the record when a re-raise (an open item) is written.
	if err := a.reconcileAnsweredIndex(ctx, tx, item); err != nil {
		return err
	}
	// ⚠️ The answered-by-producer index is per ITEM (its key carries the item
	// id), so the generic add/remove reconcile is correct: an item whose
	// AnsweredAt is cleared leaves the index on its next write.
	if err := a.reconcileAnsweredByProducerIndex(ctx, tx, item); err != nil {
		return err
	}
	// ⚠️ The answered-at index key is derived from AnsweredAt, which a reopen
	// CLEARS and a re-answer rewrites — so unlike answered-by-producer it needs
	// `previous` to remove the key the item held before this write.
	if err := a.reconcileAnsweredAtIndex(ctx, tx, item, previous); err != nil {
		return err
	}
	// ⚠️ History is the one index whose predicate is constant — every item belongs
	// whatever its state, because History narrows only on expiry — an expired OPEN item, which is neither what resolved nor what escalated — and it is also the one
	// index whose key can MOVE, because that key is derived from CreatedAt.
	//
	// ⚠️ An earlier version of this comment claimed CreatedAt "is written once and
	// never rewritten", and that claim was FALSE: `updateExistingIfLive` rewrites
	// it on a duplicate-suppressed push. Since `reconcileIndex` only ever ADDS for
	// this index, the row written under the old key was stranded and the reverse
	// cursor returned the same ItemID once per suppressed push — defeating the
	// counting purpose the endpoint exists for. The removal below is the fix; the
	// false claim is recorded rather than deleted because the assumption reads as
	// obviously true and is not.
	if previous != nil {
		oldKey := timeOrderedIndexKey("", *previous)
		if newKey := timeOrderedIndexKey("", item); oldKey != newKey {
			if err := a.removeIndexKey(ctx, tx, a.historyIndex, oldKey, "history"); err != nil {
				return err
			}
		}
	}
	if err := a.reconcileIndex(
		ctx, tx, a.historyIndex, "history", item, true, timeOrderedIndexKey,
	); err != nil {
		return err
	}
	// ⚠️ The producer-keyed history index shares the history index's properties:
	// every item belongs, and its key is derived from CreatedAt (which
	// `updateExistingIfLive` rewrites), so a moved key must be removed too.
	return a.reconcileHistoryByProducerIndex(ctx, tx, item, previous)
}

// reconcileIndex adds the item to index when it belongs there and removes it
// otherwise. The key comes from keyOf so the live and open indexes can key by
// item id while the history index keys by creation time.
func (a *attentionStore) reconcileIndex(
	ctx context.Context,
	tx libkv.Tx,
	index libkv.StoreTx[string, Item],
	name string,
	item Item,
	worthy bool,
	keyOf indexKeyFunc,
) error {
	key := keyOf(item.ItemID.String(), item)
	if worthy {
		if err := index.Add(ctx, tx, key, item); err != nil {
			return errors.Wrapf(ctx, err, "add %s index entry failed", name)
		}
		return nil
	}
	return a.removeIndexKey(ctx, tx, index, key, name)
}

// reconcileDedupIndex brings the dedup index in line with one item: an open
// item becomes the entry for its `(producer_id, dedup_key)`, and any other
// state drops the entry — but only when the entry IS this item.
//
// ⚠️ `previous` is deliberately not a parameter. The key is derived from
// `ProducerID` and `DedupKey`, the two fields `updateExistingIfLive` never
// rewrites, so — unlike the history index, whose key is derived from
// `CreatedAt` and therefore MOVES — this key is immutable for a given item
// and there is no stale key to clear.
func (a *attentionStore) reconcileDedupIndex(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
) error {
	key := dedupIndexKeyOf(item.ProducerID, item.DedupKey)
	if openIndexWorthy(item) {
		if err := a.dedupIndex.Add(ctx, tx, key, item); err != nil {
			return errors.Wrap(ctx, err, "add dedup index entry failed")
		}
		return nil
	}
	return a.removeDedupIndexEntry(ctx, tx, key, item.ItemID)
}

// removeIndexEntry drops one item's entries from every index, treating "not
// there" as success so callers stay idempotent. Each removeIndexKey checks first
// because `kv`'s Remove would otherwise create the index bucket to delete
// nothing from it.
//
// ⚠️ item may be nil, and the nil case is handled explicitly rather than folded
// in. The live and open indexes are keyed by the item id, so they can be cleared
// from the key alone; the history index cannot. When the item is already gone
// its entry is LEFT for the rebuild to clear rather than guessed at — a wrong
// key removes nothing and reports success, which is the silent-drift shape this
// file is built to avoid.
//
// ⚠️ That branch is DEFENSIVE rather than reachable, and saying so is better
// than testing it. `removeItem`'s only caller is `pruneExpired`, which asks
// `stillRemovable` first — and that returns false for a key that is not found
// ("another read pruned it first"), so a missing item never reaches here through
// any public path. Reaching it in a spec would mean fabricating index drift by
// writing a bucket entry directly, which would pin a contrived state rather than
// the contract. It is kept because `removeItem` is this file's deletion
// primitive: a future caller that does not pre-filter would otherwise strand the
// entry silently, which is the failure this whole comment exists to name.
//
// ⚠️ The DEDUP index is dropped only after that guard, and the asymmetry with
// the live and open indexes above is forced rather than stylistic: its key is
// derived from `ProducerID` and `DedupKey`, so it cannot be built from the
// items-bucket key alone. With no item there is nothing to derive it from, so
// the entry is left for the rebuild — exactly as the history entry is, and for
// the same reason.
func (a *attentionStore) removeIndexEntry(
	ctx context.Context,
	tx libkv.Tx,
	key string,
	item *Item,
) error {
	if err := a.removeIndexKey(ctx, tx, a.liveIndex, key, "live"); err != nil {
		return err
	}
	if err := a.removeIndexKey(ctx, tx, a.openIndex, key, "open"); err != nil {
		return err
	}
	if item == nil {
		return nil
	}
	if err := a.removeDedupIndexEntry(
		ctx,
		tx,
		dedupIndexKeyOf(item.ProducerID, item.DedupKey),
		item.ItemID,
	); err != nil {
		return err
	}
	// The answered record is dropped only when the deleted item was the ANSWER
	// itself. An expired-open row carries none, and a re-raise shares the record
	// with the twin that wrote it — removing it there would unsuppress the very
	// ask this record exists to keep answered.
	if item.AnsweredAt != nil {
		if err := a.removeIndexKey(
			ctx, tx, a.answeredIndex, askIdentity(*item), "answered",
		); err != nil {
			return err
		}
		// The item is GONE, so no later putItem reconcile can repair a missing
		// removal: an entry left behind would be returned by
		// AnsweredByProducersJSON until a rebuild, which never runs while the
		// marker is set.
		if err := a.removeIndexKey(
			ctx, tx, a.answeredByProducerIndex,
			answeredByProducerIndexKey(item.ProducerID, *item), "answered-by-producer",
		); err != nil {
			return err
		}
		if err := a.removeIndexKey(
			ctx, tx, a.answeredAtIndex, answeredAtIndexKey(*item), "answered-at",
		); err != nil {
			return err
		}
	}
	if err := a.removeIndexKey(
		ctx,
		tx,
		a.historyByProducerIndex,
		historyByProducerIndexKey(item.ProducerID, *item),
		"history-by-producer",
	); err != nil {
		return err
	}
	return a.removeIndexKey(ctx, tx, a.historyIndex, timeOrderedIndexKey(key, *item), "history")
}

// reconcileAnsweredAtIndex keeps the answered-at index in line with one item.
//
// ⚠️ The key is derived from AnsweredAt, which is NOT immutable: a reopen
// CLEARS it and a re-answer rewrites it (an awaiting-evidence re-answer). So the
// previous item's key is removed in the same transaction whenever it is no
// longer the current key — an item whose answer was cleared leaves the index,
// and an item answered at a new time moves. Add-only would strand the old key
// and return the same item under a stale time.
func (a *attentionStore) reconcileAnsweredAtIndex(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	previous *Item,
) error {
	if previous != nil && previous.AnsweredAt != nil {
		oldKey := answeredAtIndexKey(*previous)
		if item.AnsweredAt == nil || oldKey != answeredAtIndexKey(item) {
			if err := a.removeIndexKey(
				ctx, tx, a.answeredAtIndex, oldKey, "answered-at",
			); err != nil {
				return err
			}
		}
	}
	if item.AnsweredAt == nil {
		return nil
	}
	if err := a.answeredAtIndex.Add(ctx, tx, answeredAtIndexKey(item), item); err != nil {
		return errors.Wrap(ctx, err, "add answered-at index entry failed")
	}
	return nil
}

// removeIndexKey removes one key from one index, tolerating its absence — a
// removal can run after a state change that already took the entry out.
func (a *attentionStore) removeIndexKey(
	ctx context.Context,
	tx libkv.Tx,
	index libkv.StoreTx[string, Item],
	key string,
	name string,
) error {
	exists, err := index.Exists(ctx, tx, key)
	if err != nil {
		return errors.Wrapf(ctx, err, "check %s index entry %s failed", name, key)
	}
	if !exists {
		return nil
	}
	if err := index.Remove(ctx, tx, key); err != nil {
		return errors.Wrapf(ctx, err, "remove %s index entry %s failed", name, key)
	}
	return nil
}

// removeDedupIndexEntry removes the entry under key ONLY when that entry is
// this item's, and treats "no entry" as success so callers stay idempotent.
//
// ⚠️ The ItemID compare is load-bearing, not defensive. Two open rows can share
// one key — legacy state only since 2026-11-15, see Reachability below — so the
// entry under it may belong to the other row; removing it would leave that row
// unindexed and let the next re-push of the same key write a duplicate — the
// operator-visible defect this store already carries. A mismatch is therefore
// LEFT for the rebuild rather than guessed at.
//
// ⚠️ The mirror case is NOT covered, and it is the spec's Failure Modes row 2:
// when the REPRESENTATIVE itself closes while a sibling open row survives, this
// removal is taken and the survivor is left unindexed. ⚠️ The recovery is
// OPERATOR-DRIVEN and NOT automatic: nothing in production drops the built-marker,
// so no later push rebuilds on this path — the survivor stays unindexed until an
// operator deletes the `attention-dedup-index` bucket (or its marker) and the next
// push rebuilds from the items bucket. Until then a re-push of that key finds
// nothing to collapse onto and writes a third row. Do not read the compare above
// as a guarantee that every open row is indexed.
//
// ⚠️ Reachability, so the above is not read as routine: it needs two open rows on
// one key, then the representative to close while the older row survives.
// ⚠️ Since 2026-11-15 the store can no longer WRITE that state: duplicate
// suppression stopped consulting liveness, so a re-push collapses onto the open
// row whatever its subject reads, and the dead-producer path that used to leave
// a second open row is gone. What remains is a store migrated from before that
// change, whose two open rows survive until their `expires_at` (24h by default,
// renewed while the subject is alive) — so the guard is a legacy-compatibility
// one rather than a path a live push can reach. See the follow-up task rather
// than assuming it cannot happen.
//
// The Get is also what makes an absent bucket safe: `StoreTx.Get` on a bucket
// that was never created fails with an error `isNotFound` recognises.
func (a *attentionStore) removeDedupIndexEntry(
	ctx context.Context,
	tx libkv.Tx,
	key string,
	itemID ItemID,
) error {
	entry, err := a.dedupIndex.Get(ctx, tx, key)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return errors.Wrapf(ctx, err, "get dedup index entry %s failed", key)
	}
	if entry.ItemID != itemID {
		return nil
	}
	if err := a.dedupIndex.Remove(ctx, tx, key); err != nil {
		return errors.Wrapf(ctx, err, "remove dedup index entry %s failed", key)
	}
	return nil
}

// decodeHistoryIndexEntry unmarshals one history index entry into an Item.
//
// ⚠️ It exists because History reads the bucket directly instead of going through
// `storeTx.Map`, and the reason is the cursor rather than the decode: Map always
// rewinds FORWARD and always visits every entry, while this read needs reverse
// order and an early stop. Keeping the unmarshal here — rather than inlining it —
// is what stops the two decoders disagreeing about the encoding later.
func decodeHistoryIndexEntry(ctx context.Context, it libkv.Item) (Item, error) {
	var item Item
	err := it.Value(func(v []byte) error {
		if err := json.Unmarshal(v, &item); err != nil {
			return errors.Wrapf(ctx, err, "unmarshal history index entry failed")
		}
		return nil
	})
	if err != nil {
		return Item{}, errors.Wrap(ctx, err, "read history index entry failed")
	}
	return item, nil
}
