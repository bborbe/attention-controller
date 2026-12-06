// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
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
// A store that predates the bucket is backfilled first, once; the cost is the
// old decode, paid on the first scrape after the upgrade rather than on every
// one.
func (a *attentionStore) StageDeltaObservationsEach(
	ctx context.Context,
	visit func(pairID uint8, seconds float64) error,
) error {
	if err := a.ensureStageDeltaObservations(ctx); err != nil {
		return errors.Wrap(ctx, err, "ensure stage-delta observations failed")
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

// ensureStageDeltaObservations backfills the bucket once per store, from the
// items and attempts buckets, and sets the marker.
//
// ⚠️ Keying on the marker rather than on an empty bucket is what makes an
// interrupted backfill resumable: a partial run leaves records behind, and the
// records are idempotent on their `<item_id>|<pair_id>` key, so a resumed run
// overwrites rather than duplicates.
func (a *attentionStore) ensureStageDeltaObservations(ctx context.Context) error {
	built, err := a.stageDeltaObservationsBuilt(ctx)
	if err != nil {
		return err
	}
	if built {
		return nil
	}
	glog.V(2).Infof("stage-delta observations backfill starting")
	// ⚠️ The history index can be absent or unbuilt on a store that predates it.
	// Walking it raw would return nothing, and the marker written below would then
	// pin an empty series forever. `ensureHistoryIndex` builds it once, exactly as
	// HistoryEach does before its own walk.
	if err := a.ensureHistoryIndex(ctx); err != nil {
		return errors.Wrap(ctx, err, "ensure history index failed")
	}
	// The fold needs the settlement of each delivered attempt, so the attempts
	// are read first — the same two walks the collector used to perform.
	deliveries, err := a.deliveredAttempts(ctx)
	if err != nil {
		return err
	}
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.backfillStageDeltaObservations(ctx, tx, deliveries)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "backfill stage-delta observations failed")
	}
	return nil
}

// backfillStageDeltaObservations is the fill's write half, inside the caller's
// transaction.
//
// ⚠️ The marker is re-checked HERE rather than only in the caller: two readers
// arriving together would otherwise both fill, and bbolt admits one writer at a
// time, so the second would run after the first committed.
func (a *attentionStore) backfillStageDeltaObservations(
	ctx context.Context,
	tx libkv.Tx,
	deliveries map[ItemID]libtime.DateTime,
) error {
	built, err := a.stageDeltaObservationsBuiltTx(ctx, tx)
	if err != nil {
		return err
	}
	if built {
		return nil
	}
	written := 0
	// ⚠️ `walkHistoryPage`, never the raw index: it applies the SAME narrowing
	// HistoryEach does — an expired OPEN item contributes nothing to the history
	// population, so counting it here would make the filled series differ from the
	// one the collector reports. It also skips the built-marker by name.
	if _, err := a.walkHistoryPage(
		ctx,
		tx,
		0,
		0,
		newHistoryMatcher(nil),
		func(item Item) error {
			delivered, hasDelivery := deliveries[item.ItemID]
			var deliveredAt *libtime.DateTime
			if hasDelivery {
				deliveredAt = &delivered
			}
			if err := a.backfillStageDeltaItem(ctx, tx, item, deliveredAt); err != nil {
				return err
			}
			written++
			return nil
		},
	); err != nil {
		// ⚠️ Bare: the caller wraps this closure's return once with the backfill
		// context, and a second wrap here would repeat that prefix.
		return err
	}
	if err := a.stageDeltaObservations.Add(
		ctx, tx, stageDeltaObservationsMarkerKey, StageDeltaObservation{},
	); err != nil {
		return err
	}
	glog.V(2).Infof("stage-delta observations backfilled from %d history rows", written)
	return nil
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
