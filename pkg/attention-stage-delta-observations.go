// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"strconv"
	"strings"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// This file holds the STAGE-DELTA INDEX: one small record per completed leg of a
// card's journey, written on the transition that completes the leg.
//
// ⚠️ It exists because the stage-delta histogram was recomputed by decoding every
// history row — 1.12 s of JSON decode out of a 1.30 s recompute over ~40,000
// rows, measured in attn-postfix-controller3.prof. The collector folds these
// records instead, so a scrape reads ~40,000 tiny values rather than decoding
// ~40,000 items.
//
// The bucket is DERIVED DATA, not a schema: it can be rebuilt from the items and
// attempts buckets at any time, and the one-time backfill below does exactly that
// for a store that predates it.

// StageDeltaObservation is one completed leg: which of the four deltas it is,
// and how many seconds the leg took.
//
// ⚠️ JSON-encoded like every other value in this store, so the on-disk record is
// ~30 bytes rather than the 9 a packed struct would need. That is the cost of
// keeping one codec for every bucket; the put is still one small write, and the
// fold never decodes an item.
type StageDeltaObservation struct {
	PairID  uint8   `json:"pair_id"`
	Seconds float64 `json:"seconds"`
}

// The four pair ids, in the order docs/attention-item-timeline.md states them.
//
// ⚠️ They are defined HERE, in the store, because the store writes the records
// and the collector reads them. boardmetrics assigns the same ids to its pairs
// and its own test asserts the two lists agree; a pair added to one list without
// the other would silently fold into the wrong histogram.
const (
	// StageDeltaAskedToCreated is the gate-asked → store-received leg.
	StageDeltaAskedToCreated uint8 = iota
	// StageDeltaCreatedToDisplayed is the store-received → first-render leg.
	StageDeltaCreatedToDisplayed
	// StageDeltaDisplayedToAnswered is the first-render → answer leg.
	StageDeltaDisplayedToAnswered
	// StageDeltaAnsweredToDelivered is the answer → delivered leg.
	StageDeltaAnsweredToDelivered
	// StageDeltaPairCount is how many pairs exist. It is the loop bound for the
	// prune.
	StageDeltaPairCount
)

// attentionStageDeltaObservationsBucketName is the bucket the collector folds.
var attentionStageDeltaObservationsBucketName = libkv.NewBucketName(
	"attention-stage-delta-observations",
)

// stageDeltaObservationsMarkerKey marks the backfill as DONE.
//
// ⚠️ The trigger is the marker, never "the bucket is empty". A backfill that was
// interrupted leaves the bucket non-empty, so an emptiness test would never
// re-enter and the missing rows would stay missing forever. The marker is
// written in the final transaction, so it is present only when every record is.
//
// `!` (0x21) sorts before every character an item id can contain, and the scan
// skips it by key.
const stageDeltaObservationsMarkerKey = "!"

// stageDeltaObservationKey derives one record's key: the item id, a separator,
// then the pair id.
//
// ⚠️ The item id comes FIRST so `removeStageDeltaObservations` can delete an
// item's records from the id alone, without a scan — the same reason the history
// index carries the creation time it needs to find its own row.
func stageDeltaObservationKey(itemID ItemID, pairID uint8) string {
	return itemID.String() + stageDeltaObservationSeparator + strconv.Itoa(int(pairID))
}

// stageDeltaObservationSeparator joins the item id to the pair id. It is the same
// separator the history index uses, and it sorts above every character a hex id
// can contain.
const stageDeltaObservationSeparator = "|"

// stageDeltaObservationItemID recovers the item id from a record key. The pair id
// is the trailing segment, so the id is everything before the LAST separator.
func stageDeltaObservationItemID(key string) ItemID {
	if index := strings.LastIndex(key, stageDeltaObservationSeparator); index >= 0 {
		return ItemID(key[:index])
	}
	return ItemID(key)
}

// recordStageDeltaObservations brings the item's three item-derived records in
// line with this write: it writes a leg this write COMPLETES and REMOVES one it
// INVALIDATES.
//
// ⚠️ Reconciliation, not append-on-first-completion. A record is a snapshot of
// two timestamps, and the item can move them after the record is written: a
// duplicate-suppressed push rewrites `CreatedAt`, and a reopen clears
// `AnsweredAt`. Appending only on the first completion left those records stale,
// so the fold reported legs the read-time collector no longer saw — the parity
// regression AC2 exists to catch.
//
// ⚠️ It still fires only when a timestamp CHANGED (`previous` vs `item`), so a
// re-write that carries the same instants writes nothing — which is what keeps a
// redundant delivery carrier from double-counting.
func (a *attentionStore) recordStageDeltaObservations(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	previous *Item,
) error {
	createdAt := item.CreatedAt
	pairs := []struct {
		id      uint8
		from    *libtime.DateTime
		to      *libtime.DateTime
		changed bool
	}{
		{
			id:   StageDeltaAskedToCreated,
			from: item.AskedAt,
			to:   &createdAt,
			changed: previous == nil ||
				!sameDateTimeValue(previous.CreatedAt, item.CreatedAt) ||
				!sameDateTime(previous.AskedAt, item.AskedAt),
		},
		{
			id:   StageDeltaCreatedToDisplayed,
			from: &createdAt,
			to:   item.DisplayedAt,
			changed: previous == nil ||
				!sameDateTimeValue(previous.CreatedAt, item.CreatedAt) ||
				!sameDateTime(previous.DisplayedAt, item.DisplayedAt),
		},
		{
			id:   StageDeltaDisplayedToAnswered,
			from: item.DisplayedAt,
			to:   item.AnsweredAt,
			changed: previous == nil ||
				!sameDateTime(previous.DisplayedAt, item.DisplayedAt) ||
				!sameDateTime(previous.AnsweredAt, item.AnsweredAt),
		},
	}
	for _, pair := range pairs {
		if !pair.changed {
			continue
		}
		// ⚠️ A pair that is no longer complete is REMOVED, not skipped: a reopen
		// clears AnsweredAt, and a record left behind would report a leg the
		// read-time collector no longer sees.
		if pair.from == nil || pair.to == nil {
			if err := a.removeStageDeltaObservation(ctx, tx, item.ItemID, pair.id); err != nil {
				return err
			}
			continue
		}
		if err := a.putStageDeltaObservation(
			ctx, tx, item.ItemID, pair.id, pair.from, pair.to,
		); err != nil {
			return err
		}
	}
	// ⚠️ The delivered leg is measured from the ANSWER's instant, so a changed or
	// cleared AnsweredAt invalidates it; the next delivered attempt rewrites it.
	if previous != nil && !sameDateTime(previous.AnsweredAt, item.AnsweredAt) {
		return a.removeStageDeltaObservation(
			ctx, tx, item.ItemID, StageDeltaAnsweredToDelivered,
		)
	}
	return nil
}

// sameDateTime reports whether two optional instants are the same instant.
func sameDateTime(left, right *libtime.DateTime) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Time().Equal(right.Time())
}

// sameDateTimeValue is sameDateTime for two required instants.
func sameDateTimeValue(left, right libtime.DateTime) bool {
	return left.Time().Equal(right.Time())
}

// recordStageDeltaDelivered appends the answered→delivered record when this
// attempt is the item's FIRST delivered settlement.
//
// ⚠️ The transition test is `existing was not delivered`. A redundant carrier
// that lands after the gate settled does not complete the leg again, so it adds
// nothing — the same rule `carrySettlement` enforces on the attempt record.
func (a *attentionStore) recordStageDeltaDelivered(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	attempt DeliveryAttempt,
	existing *DeliveryAttempt,
) error {
	if attempt.EffectiveOutcome() != DeliveredOutcome {
		return nil
	}
	if existing != nil && existing.EffectiveOutcome() == DeliveredOutcome {
		return nil
	}
	settled := attempt.EffectiveAttemptedAt()
	return a.putStageDeltaObservation(
		ctx, tx, item.ItemID, StageDeltaAnsweredToDelivered, item.AnsweredAt, &settled,
	)
}

// putStageDeltaObservation writes one record when both timestamps exist.
func (a *attentionStore) putStageDeltaObservation(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	pairID uint8,
	from *libtime.DateTime,
	to *libtime.DateTime,
) error {
	seconds, ok := stageDeltaSecondsBetween(from, to)
	if !ok {
		return nil
	}
	observation := StageDeltaObservation{PairID: pairID, Seconds: seconds}
	if err := a.stageDeltaObservations.Add(
		ctx, tx, stageDeltaObservationKey(itemID, pairID), observation,
	); err != nil {
		return errors.Wrapf(ctx, err, "add stage-delta observation %d failed", pairID)
	}
	return nil
}

// removeStageDeltaObservations drops one item's records, treating absence as
// success so callers stay idempotent.
//
// ⚠️ It runs in the same transaction as the item's deletion, so the bucket's
// population stays exactly the history index's. An append-only bucket would
// outlive the rows the previous fold counted, diverge from the series it
// replaced, and grow without bound.
func (a *attentionStore) removeStageDeltaObservations(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
) error {
	for pairID := uint8(0); pairID < StageDeltaPairCount; pairID++ {
		if err := a.removeStageDeltaObservation(ctx, tx, itemID, pairID); err != nil {
			return err
		}
	}
	return nil
}

// removeStageDeltaObservation drops one record, tolerating its absence so callers
// stay idempotent.
func (a *attentionStore) removeStageDeltaObservation(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	pairID uint8,
) error {
	key := stageDeltaObservationKey(itemID, pairID)
	exists, err := a.stageDeltaObservations.Exists(ctx, tx, key)
	if err != nil {
		return errors.Wrapf(ctx, err, "check stage-delta observation %s failed", key)
	}
	if !exists {
		return nil
	}
	if err := a.stageDeltaObservations.Remove(ctx, tx, key); err != nil {
		return errors.Wrapf(ctx, err, "remove stage-delta observation %s failed", key)
	}
	return nil
}

// StageDeltaObservationsEach walks every completed leg once, handing the pair id
// and its seconds to visit.
//
// ⚠️ It reproduces the history read's ONE narrowing: an expired OPEN item
// contributes nothing. The old collector got that from `walkHistoryPage`; the
// record fold has to ask for it explicitly, because a record outlives the
// transition that wrote it and an OPEN item can pass its deadline before a Read
// prunes it. Without this, the fold would count legs the replaced collector
// excluded — a parity regression on the very comparison SC2 uses.
//
// ⚠️ The set comes from the OPEN index — open cards only, a bounded population —
// never from the history index, so the ~40,000-row decode this redesign removes
// stays removed. That is the only item decode left on the scrape path.
//
// ⚠️ It NEVER fills the bucket. A store whose backfill has not finished returns
// ErrStageDeltaObservationsNotBuilt without visiting anything — the check is one
// read-only transaction, so a scrape never waits on (or becomes) the writer.
// The fill is BackfillStageDeltaObservations, run by its own boot job. Measured
// 2026-12-06: the fill, run from here as one write transaction over 194,221
// history rows, held the store's only write lock for 22 minutes and stalled
// every delivery arm.
func (a *attentionStore) StageDeltaObservationsEach(
	ctx context.Context,
	visit func(pairID uint8, seconds float64) error,
) error {
	built, err := a.stageDeltaObservationsBuilt(ctx)
	if err != nil {
		return err
	}
	if !built {
		return ErrStageDeltaObservationsNotBuilt
	}
	expired, err := a.expiredOpenItemIDs(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "read expired open items failed")
	}
	err = a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.stageDeltaObservations.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, observation StageDeltaObservation) error {
				// ⚠️ The marker shares the bucket and is skipped by key, exactly as
				// the index markers are. It decodes as a zero observation, which
				// would otherwise be folded in as a real 0 s sample of pair 0.
				if key == stageDeltaObservationsMarkerKey {
					return nil
				}
				if _, skip := expired[stageDeltaObservationItemID(key)]; skip {
					return nil
				}
				return visit(observation.PairID, observation.Seconds)
			},
		)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "stage-delta observations each failed")
	}
	return nil
}

// expiredOpenItemIDs returns the ids of OPEN items past their deadline — the one
// population the history read excludes.
//
// ⚠️ It walks the OPEN index, not the history index. The open population is the
// board's live cards, bounded by what is actually open; the history index is
// every card ever written, which is the decode this redesign exists to remove.
func (a *attentionStore) expiredOpenItemIDs(
	ctx context.Context,
) (map[ItemID]struct{}, error) {
	expired := make(map[ItemID]struct{})
	now := a.currentDateTimeGetter.Now()
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.openIndex.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, item Item) error {
				if historyPageRowExpired(&item, now) {
					expired[item.ItemID] = struct{}{}
				}
				return nil
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "walk open index failed")
	}
	return expired, nil
}

// ErrStageDeltaObservationsNotBuilt is returned by StageDeltaObservationsEach
// while the one-time backfill has not finished. A reader treats it as "no
// reading yet", never as a population of zero.
var ErrStageDeltaObservationsNotBuilt = stderrors.New("stage-delta observations not built yet")

// StageDeltaBackfillBatchSize is the most history rows one backfill write
// transaction visits.
//
// ⚠️ It bounds how long the store's ONLY write lock is held. bbolt admits one
// writer, so every other store write — delivery, ingest, the session ledger —
// waits for the batch to commit. The unbatched fill held it for 22 minutes on
// the live board (2026-12-06, 194,221 rows); 200 rows is a few milliseconds of
// decode per batch, and each commit hands the lock back.
const StageDeltaBackfillBatchSize = 200

// attentionStageDeltaBackfillBucketName holds the backfill's resume cursor: the
// last history-index key a committed batch visited.
//
// ⚠️ A separate raw bucket, not a key in the observations bucket: that bucket is
// typed as StageDeltaObservation, and a cursor stored there would also be folded
// as a sample. It is deleted in the batch that writes the marker.
var attentionStageDeltaBackfillBucketName = libkv.NewBucketName(
	"attention-stage-delta-backfill",
)

// stageDeltaBackfillCursorKey is the cursor's key inside its bucket.
const stageDeltaBackfillCursorKey = "cursor"

// StageDeltaBackfillResult reports what a backfill run did.
type StageDeltaBackfillResult struct {
	// AlreadyBuilt is true when the marker was present before the run started;
	// nothing was read or written.
	AlreadyBuilt bool
	// Rows is the number of history rows folded into records, across every
	// batch of THIS run. A resumed run counts only what it folded itself.
	Rows int
	// Batches is the number of write transactions this run committed.
	Batches int
}

// BackfillStageDeltaObservations fills the observations bucket from the history
// index in batches of at most StageDeltaBackfillBatchSize rows, one write
// transaction each, and sets the marker in the last one.
//
// ⚠️ Resumable for real: each batch persists the cursor in the SAME transaction
// as its records, so a run killed between batches resumes after the last
// committed row, and a run killed inside a batch rolls back both the records and
// the cursor together. The records are idempotent on `<item_id>|<pair_id>`, so a
// re-visited row overwrites rather than duplicates.
//
// ⚠️ Each batch reads its rows INSIDE its own write transaction, so a record is
// computed from the item as it stands at that commit. Reading in a View and
// writing later would let a stale snapshot overwrite a record the live write
// path updated in between.
//
// onBatch, when non-nil, is called after every committed batch with the running
// totals; returning an error stops the run (the committed batches stay).
func (a *attentionStore) BackfillStageDeltaObservations(
	ctx context.Context,
	onBatch func(StageDeltaBackfillResult) error,
) (StageDeltaBackfillResult, error) {
	var result StageDeltaBackfillResult
	built, err := a.stageDeltaObservationsBuilt(ctx)
	if err != nil {
		return result, err
	}
	if built {
		result.AlreadyBuilt = true
		return result, nil
	}
	glog.V(2).Infof("stage-delta observations backfill starting")
	// ⚠️ The history index can be absent or unbuilt on a store that predates it.
	// Walking it raw would return nothing, and the marker written below would then
	// pin an empty series forever. `ensureHistoryIndex` builds it once, exactly as
	// HistoryEach does before its own walk.
	if err := a.ensureHistoryIndex(ctx); err != nil {
		return result, errors.Wrap(ctx, err, "ensure history index failed")
	}
	// The fold needs the settlement of each delivered attempt, so the attempts
	// are read first. A delivery settled after this read is written by the live
	// path (recordStageDeltaDelivered); the batch below only ever ADDS the
	// delivered leg, so it cannot erase one the live path wrote.
	deliveries, err := a.deliveredAttempts(ctx)
	if err != nil {
		return result, err
	}
	for {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}
		rows, done, err := a.backfillStageDeltaBatch(ctx, deliveries)
		if err != nil {
			return result, errors.Wrapf(
				ctx, err, "backfill stage-delta batch %d failed", result.Batches+1,
			)
		}
		result.Rows += rows
		result.Batches++
		if onBatch != nil {
			if err := onBatch(result); err != nil {
				return result, errors.Wrap(ctx, err, "backfill batch callback failed")
			}
		}
		if done {
			glog.V(2).Infof(
				"stage-delta observations backfilled from %d history rows in %d batches",
				result.Rows, result.Batches,
			)
			return result, nil
		}
	}
}

// backfillStageDeltaBatch runs ONE write transaction: it visits up to
// StageDeltaBackfillBatchSize history rows after the cursor, writes their
// records, and either advances the cursor or — when the index is exhausted —
// writes the marker and drops the cursor.
//
// It returns the rows folded and whether the backfill is complete.
func (a *attentionStore) backfillStageDeltaBatch(
	ctx context.Context,
	deliveries map[ItemID]libtime.DateTime,
) (int, bool, error) {
	rows := 0
	done := false
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		rows = 0
		done = false
		// ⚠️ Re-checked inside the write transaction: a second run started
		// concurrently would otherwise re-fill after the first committed.
		built, err := a.stageDeltaObservationsBuiltTx(ctx, tx)
		if err != nil {
			return err
		}
		if built {
			done = true
			return nil
		}
		cursorBucket, err := tx.CreateBucketIfNotExists(ctx, attentionStageDeltaBackfillBucketName)
		if err != nil {
			return errors.Wrap(ctx, err, "open backfill cursor bucket failed")
		}
		cursor, err := readBackfillCursor(ctx, cursorBucket)
		if err != nil {
			return err
		}
		lastKey, visited, err := a.foldHistoryBatch(ctx, tx, cursor, deliveries, &rows)
		if err != nil {
			return err
		}
		done = visited < StageDeltaBackfillBatchSize
		return a.closeBackfillBatch(ctx, tx, cursorBucket, lastKey, done)
	})
	if err != nil {
		return 0, false, err
	}
	return rows, done, nil
}

// closeBackfillBatch is a batch's last write, inside its transaction: on the
// final batch it writes the marker and drops the cursor, otherwise it advances
// the cursor to the last key the batch visited.
//
// ⚠️ Either way it commits WITH the batch's records — that is what makes the
// cursor trustworthy: a cursor can never point past records that did not land.
func (a *attentionStore) closeBackfillBatch(
	ctx context.Context,
	tx libkv.Tx,
	cursorBucket libkv.Bucket,
	lastKey []byte,
	final bool,
) error {
	if !final {
		if err := cursorBucket.Put(ctx, []byte(stageDeltaBackfillCursorKey), lastKey); err != nil {
			return errors.Wrap(ctx, err, "write backfill cursor failed")
		}
		return nil
	}
	if err := a.stageDeltaObservations.Add(
		ctx, tx, stageDeltaObservationsMarkerKey, StageDeltaObservation{},
	); err != nil {
		return errors.Wrap(ctx, err, "write stage-delta marker failed")
	}
	if err := tx.DeleteBucket(ctx, attentionStageDeltaBackfillBucketName); err != nil {
		return errors.Wrap(ctx, err, "drop backfill cursor bucket failed")
	}
	return nil
}

// foldHistoryBatch walks the history index forward from just after cursor,
// visiting at most StageDeltaBackfillBatchSize keys, and writes the records of
// every row History would show. It returns the last key visited and how many
// keys it visited (the marker included), so the caller can tell a full batch
// from an exhausted index.
//
// ⚠️ It applies the SAME narrowing walkHistoryPage does — the built-marker is
// skipped by name, and an expired OPEN item contributes nothing — so the filled
// series is the one the history read would have produced.
func (a *attentionStore) foldHistoryBatch(
	ctx context.Context,
	tx libkv.Tx,
	cursor []byte,
	deliveries map[ItemID]libtime.DateTime,
	rows *int,
) ([]byte, int, error) {
	bucket, err := tx.Bucket(ctx, attentionHistoryIndexBucketName)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return nil, 0, nil
		}
		return nil, 0, errors.Wrap(ctx, err, "get history index bucket failed")
	}
	it := bucket.Iterator()
	defer it.Close()
	matcher := newHistoryMatcher(nil)
	now := a.currentDateTimeGetter.Now()
	var lastKey []byte
	visited := 0
	if cursor == nil {
		it.Rewind()
	} else {
		it.Seek(cursor)
	}
	for ; it.Valid() && visited < StageDeltaBackfillBatchSize; it.Next() {
		key := it.Item().Key()
		// Seek lands ON the cursor when it still exists; that row was folded by
		// the previous batch.
		if cursor != nil && string(key) == string(cursor) {
			continue
		}
		visited++
		lastKey = append(lastKey[:0], key...)
		folded, err := a.foldHistoryRow(ctx, tx, it.Item(), matcher, now, deliveries)
		if err != nil {
			return nil, 0, err
		}
		if folded {
			*rows++
		}
	}
	return lastKey, visited, nil
}

// foldHistoryRow writes one history row's records and reports whether the row
// counted. It skips exactly what walkHistoryPage skips: the index's own
// built-marker (by name) and an expired OPEN item.
func (a *attentionStore) foldHistoryRow(
	ctx context.Context,
	tx libkv.Tx,
	row libkv.Item,
	matcher historyMatcher,
	now libtime.DateTime,
	deliveries map[ItemID]libtime.DateTime,
) (bool, error) {
	if string(row.Key()) == historyIndexMarkerKey {
		return false, nil
	}
	item, keep, err := matcher.decode(ctx, row)
	if err != nil {
		return false, err
	}
	if !keep || historyPageRowExpired(&item, now) {
		return false, nil
	}
	var deliveredAt *libtime.DateTime
	if delivered, ok := deliveries[item.ItemID]; ok {
		deliveredAt = &delivered
	}
	if err := a.backfillStageDeltaItem(ctx, tx, item, deliveredAt); err != nil {
		return false, err
	}
	return true, nil
}

// readBackfillCursor returns the persisted cursor, or nil when the fill has not
// committed a batch yet.
func readBackfillCursor(ctx context.Context, bucket libkv.Bucket) ([]byte, error) {
	item, err := bucket.Get(ctx, []byte(stageDeltaBackfillCursorKey))
	if err != nil {
		if errors.Is(err, libkv.ErrKeyNotFound) {
			return nil, nil
		}
		return nil, errors.Wrap(ctx, err, "read backfill cursor failed")
	}
	if item == nil || !item.Exists() {
		return nil, nil
	}
	var cursor []byte
	if err := item.Value(func(val []byte) error {
		cursor = append([]byte(nil), val...)
		return nil
	}); err != nil {
		return nil, errors.Wrap(ctx, err, "decode backfill cursor failed")
	}
	return cursor, nil
}

// backfillStageDeltaItem writes every leg the item's own timestamps complete.
//
// ⚠️ It does NOT reuse recordStageDeltaObservations: the backfill has no
// `previous`, so every present stage is a completion, not just the newest one.
func (a *attentionStore) backfillStageDeltaItem(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	delivered *libtime.DateTime,
) error {
	createdAt := item.CreatedAt
	pairs := []struct {
		id   uint8
		from *libtime.DateTime
		to   *libtime.DateTime
	}{
		{StageDeltaAskedToCreated, item.AskedAt, &createdAt},
		{StageDeltaCreatedToDisplayed, &createdAt, item.DisplayedAt},
		{StageDeltaDisplayedToAnswered, item.DisplayedAt, item.AnsweredAt},
		{StageDeltaAnsweredToDelivered, item.AnsweredAt, delivered},
	}
	for _, pair := range pairs {
		if err := a.putStageDeltaObservation(
			ctx, tx, item.ItemID, pair.id, pair.from, pair.to,
		); err != nil {
			return err
		}
	}
	return nil
}

// deliveredAttempts returns the settlement time of every delivered attempt,
// keyed by item id.
func (a *attentionStore) deliveredAttempts(
	ctx context.Context,
) (map[ItemID]libtime.DateTime, error) {
	deliveries := make(map[ItemID]libtime.DateTime)
	err := a.DeliveryAttemptsEach(
		ctx,
		func(itemID ItemID, attempt DeliveryAttempt) error {
			if attempt.EffectiveOutcome() != DeliveredOutcome {
				return nil
			}
			deliveries[itemID] = attempt.EffectiveAttemptedAt()
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	return deliveries, nil
}

// stageDeltaObservationsBuilt reports whether the backfill marker is present.
func (a *attentionStore) stageDeltaObservationsBuilt(ctx context.Context) (bool, error) {
	built := false
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		var err error
		built, err = a.stageDeltaObservationsBuiltTx(ctx, tx)
		return err
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "check stage-delta observations marker failed")
	}
	return built, nil
}

// stageDeltaObservationsBuiltTx is stageDeltaObservationsBuilt inside the
// caller's transaction.
func (a *attentionStore) stageDeltaObservationsBuiltTx(
	ctx context.Context,
	tx libkv.Tx,
) (bool, error) {
	exists, err := a.stageDeltaObservations.Exists(
		ctx, tx, stageDeltaObservationsMarkerKey,
	)
	if err != nil {
		return false, errors.Wrap(ctx, err, "check stage-delta observations marker failed")
	}
	return exists, nil
}

// stageDeltaSecondsBetween returns the signed seconds from one stage to the next,
// and whether both stages carry a timestamp.
//
// ⚠️ Signed and unfloored, for the same reason the collector's own helper is: a
// producer clock running ahead of the store's makes a delta negative, and the
// honest reading of skew is the signed value.
func stageDeltaSecondsBetween(
	from *libtime.DateTime,
	to *libtime.DateTime,
) (float64, bool) {
	if from == nil || to == nil {
		return 0, false
	}
	return to.Sub(*from).Duration().Seconds(), true
}
