// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the producer-keyed answered index and the read the wake job
// uses for its answered view. It lives beside attention-store-answered-twins.go
// rather than inside attention-store-impl.go, which sits at the repository's
// 2000-line ceiling.

import (
	"bytes"
	"context"
	"sort"
	"strings"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	"github.com/golang/glog"
)

// attentionAnsweredByProducerIndexBucketName is the bucket that holds every
// answered item keyed by its producer, so a producer-filtered answered read
// walks only that producer's rows instead of the whole history index.
//
// ⚠️ It exists because the wake job's answered read was a full-index scan: the
// history index holds every item (~10k rows, ~12 MB of values) and
// `historyMatcher.mayMatch` ran `bytes.Contains` over every row's value to find
// one or two producers — measured 0.94 s of the 1.13 s `HistoryJSON` in the
// after3 profile (2026-12-16 13:23 UTC, v0.163.5). A producer-keyed index turns
// that scan into a walk over one producer's answered entries.
//
// Like its five siblings it is a STORAGE layout and not a schema: [[Attention
// Item Schema]] is untouched by it, and it is derived data, rebuildable from
// the items bucket.
var attentionAnsweredByProducerIndexBucketName = libkv.NewBucketName(
	"attention-answered-by-producer",
)

// answeredByProducerIndexMarkerKey marks the answered-by-producer index as
// BUILT, with the same spelling and the same reasoning as its five siblings:
// `!` (0x21) sorts below every character a real key can begin with (a producer
// id starts with a hex digit or a letter), so it can never collide with a real
// entry.
const answeredByProducerIndexMarkerKey = "!"

// answeredByProducerIndexSeparator joins the producer id to the time-ordered
// key. A NUL cannot appear in a producer id (they are session ids), and the
// fixed-width time prefix plus the item id makes the rest of the key total.
const answeredByProducerIndexSeparator = "\x00"

// answeredByProducerIndexKey derives the producer-keyed key: the producer id,
// a NUL, then the history index's own `created_at|item_id` key, so one
// producer's entries sort newest-first under a reverse cursor exactly as the
// history index does.
func answeredByProducerIndexKey(producerID ProducerID, item Item) string {
	return producerID.String() + answeredByProducerIndexSeparator + timeOrderedIndexKey("", item)
}

// answeredByProducerIndexKeyFunc adapts answeredByProducerIndexKey to
// indexKeyFunc so `rebuildIndex` stays a single function. The items-bucket key
// is ignored because this index is not keyed by it.
func answeredByProducerIndexKeyFunc(_ string, item Item) string {
	return answeredByProducerIndexKey(item.ProducerID, item)
}

// reconcileAnsweredByProducerIndex keeps the index in line with one item: an
// answered item is added under its producer, any other state drops its own key.
//
// ⚠️ Unlike the per-ASK answered record (`reconcileAnsweredIndex`), this index
// is per ITEM: its key carries the item id, so the generic add/remove reconcile
// is correct here and a re-raise's write never erases the twin's entry.
func (a *attentionStore) reconcileAnsweredByProducerIndex(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
) error {
	return a.reconcileIndex(
		ctx,
		tx,
		a.answeredByProducerIndex,
		"answered-by-producer",
		item,
		answeredIndexWorthy(item),
		answeredByProducerIndexKeyFunc,
	)
}

// ensureAnsweredByProducerIndex builds the index if it has not been built, and
// is a no-op otherwise. Same shape and same reason as ensureAnsweredIndex: the
// steady-state path is a `View`, so only the first read (or a lost index) opens
// an `Update`.
func (a *attentionStore) ensureAnsweredByProducerIndex(ctx context.Context) error {
	built, err := a.answeredByProducerIndexBuilt(ctx)
	if err != nil || built {
		return err
	}
	return a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.ensureAnsweredByProducerIndexTx(ctx, tx)
	})
}

// ensureAnsweredByProducerIndexTx builds the index inside the CALLER'S write
// transaction, and is a no-op when the marker is present. The marker is
// re-checked inside that transaction, and written in the same transaction as
// the build so the index can never be marked built while half-populated.
func (a *attentionStore) ensureAnsweredByProducerIndexTx(ctx context.Context, tx libkv.Tx) error {
	built, err := a.answeredByProducerIndex.Exists(ctx, tx, answeredByProducerIndexMarkerKey)
	if err != nil {
		return errors.Wrap(ctx, err, "check answered-by-producer index failed")
	}
	if built {
		return nil
	}
	if err := a.rebuildIndex(
		ctx,
		tx,
		a.answeredByProducerIndex,
		answeredByProducerIndexMarkerKey,
		"answered-by-producer",
		answeredIndexWorthy,
		answeredByProducerIndexKeyFunc,
	); err != nil {
		return err
	}
	return a.answeredByProducerIndex.Add(ctx, tx, answeredByProducerIndexMarkerKey, Item{})
}

// answeredByProducerIndexBuilt reports whether the marker is present, in a
// read-only transaction.
func (a *attentionStore) answeredByProducerIndexBuilt(ctx context.Context) (bool, error) {
	var built bool
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		var err error
		built, err = a.answeredByProducerIndex.Exists(ctx, tx, answeredByProducerIndexMarkerKey)
		return err
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "check answered-by-producer index failed")
	}
	return built, nil
}

// AnsweredByProducersJSON returns every answered item of the requested producers
// as one JSON array, newest-first within each producer (producers in sorted
// order), in the same row shape HistoryJSON serves.
//
// ⚠️ It walks ONLY the producer-keyed answered index — one reverse cursor per
// producer over its own prefix — never the whole history index. libkv's reverse
// `Seek(k)` positions at the greatest key <= k, so seeking to the bare prefix
// (`producer + "\x00"`) would land BELOW the producer's range and return zero
// rows; it seeks to an upper bound (`producer + "\x00\xff"`) and iterates
// backwards while the key still carries the prefix.
//
// ⚠️ Read-only `db.View` (no writer lock, like HistoryJSON) and a ctx check per
// row (like walkHistoryPage), so a large producer's walk stays cancellable.
//
// The body carries no trailing newline; an empty result is `[]`.
func (a *attentionStore) AnsweredByProducersJSON(
	ctx context.Context,
	producers []ProducerID,
) ([]byte, error) {
	if err := a.ensureAnsweredByProducerIndex(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "ensure answered-by-producer index failed")
	}
	ids := sortedProducerIDs(producers)
	var body bytes.Buffer
	body.WriteByte('[')
	wrote := 0
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return walkAnsweredByProducers(ctx, tx, ids, &body, &wrote)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "answered-by-producer read failed")
	}
	body.WriteString("]")
	// One line per read: the producer ids it covered, so a measurement window
	// can show which parked producer sets were active (the old filtered
	// HistoryJSON logged the same set as `history page built: ... producers=`).
	glog.V(2).Infof(
		"answered-by-producer read: producers=%q rows=%d bytes=%d",
		strings.Join(ids, ","),
		wrote,
		body.Len(),
	)
	return body.Bytes(), nil
}

// sortedProducerIDs drops empty and duplicate ids and returns the rest sorted,
// so one read's producer order is deterministic.
func sortedProducerIDs(producers []ProducerID) []string {
	ids := make([]string, 0, len(producers))
	seen := make(map[string]struct{}, len(producers))
	for _, p := range producers {
		if p == "" {
			continue
		}
		id := string(p)
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// walkAnsweredByProducers appends each requested producer's answered rows, in
// sorted producer order.
func walkAnsweredByProducers(
	ctx context.Context,
	tx libkv.Tx,
	ids []string,
	body *bytes.Buffer,
	wrote *int,
) error {
	bucket, err := tx.Bucket(ctx, attentionAnsweredByProducerIndexBucketName)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return nil
		}
		return errors.Wrap(ctx, err, "get answered-by-producer index bucket failed")
	}
	it := bucket.IteratorReverse()
	defer it.Close()
	for _, producer := range ids {
		if err := appendProducerAnswered(ctx, it, producer, body, wrote); err != nil {
			return err
		}
	}
	return nil
}

// appendProducerAnswered walks one producer's answered entries newest-first and
// appends each row to body.
func appendProducerAnswered(
	ctx context.Context,
	it libkv.Iterator,
	producer string,
	body *bytes.Buffer,
	wrote *int,
) error {
	prefix := producer + answeredByProducerIndexSeparator
	it.Seek([]byte(prefix + "\xff"))
	for ; it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := string(it.Item().Key())
		if key == answeredByProducerIndexMarkerKey {
			continue
		}
		if !strings.HasPrefix(key, prefix) {
			break
		}
		// ⚠️ Append the stored value verbatim: kv.StoreTx.Add wrote it with
		// json.Marshal(Item) and HistoryJSON re-encodes the same struct, so a
		// decode+re-encode here would produce the identical row bytes at 0.11 s
		// per 30 s (decode 60 ms + marshal 50 ms in the after8 profile).
		if err := it.Item().Value(func(value []byte) error {
			if *wrote > 0 {
				body.WriteByte(',')
			}
			body.Write(value)
			return nil
		}); err != nil {
			return errors.Wrap(ctx, err, "read answered-by-producer entry failed")
		}
		*wrote++
	}
	return nil
}
