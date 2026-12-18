// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// pendingWakeBucketName is the bucket a deferred manager wake lives in.
//
// It is the durable half of a deferral that flushPending otherwise holds only in
// memory (wakePass.pending): when a manager's pane composer is busy the batch is
// retained with a deferredAt and re-probed after ManagerWakeBatchWindow, and a
// manager continuously busy past every pass never frees. Persisting the wake
// means a controller restart no longer forgets that a wake is owed, and a drain
// at the manager's own turn boundary can deliver it without waiting for a pass.
var pendingWakeBucketName = libkv.NewBucketName("attention-pending-wakes")

// pendingWakeKey is the bucket key for one owed wake: "<manager-session>/<item-id>".
//
// The item id is in the KEY, not a field on the value, so a second deferral of
// the same item for the same manager overwrites the first. A wake is owed once,
// however many passes find the composer busy.
func pendingWakeKey(managerSession string, itemID ItemID) string {
	return managerSession + "/" + itemID.String()
}

// pendingWakeKeyPrefix is the prefix every key of one manager session shares.
func pendingWakeKeyPrefix(managerSession string) string {
	return managerSession + "/"
}

// PutPendingWake records that a wake for itemID is owed to managerSession
// because the manager's composer was busy.
//
// ⚠️ It is written by the arm that ATTEMPTS delivery, on the deferral verdict —
// never by the arm that answers. Writing it where the answer is recorded would
// make every answer read as a deferred wake.
//
// The item must exist. A pending wake against an unknown item is
// ErrItemNotFound rather than an orphan record: DrainPendingWakes returns the
// items it drains, and a record with nothing to return could never be observed —
// a write that can never be read is a bug wearing a success.
//
// Re-queuing overwrites the stored item with the current one, so the record
// always carries the most recent deferral.
//
// ⚠️ The write is refused when the wake record already shows a delivery for this
// card and target at or after `since` — the instant the deferral is about. The
// read and the write share ONE transaction: checking first and writing after left
// a window where the turn-boundary drain delivered the card and the write then
// re-created the row it had just deleted, so the same item came back at the next
// boundary. `since` is the deferral's own start, never a fresh clock reading, so a
// delivery that predates the deferral does not suppress it.
func (a *attentionStore) PutPendingWake(
	ctx context.Context,
	managerSession string,
	itemID ItemID,
	since libtime.DateTime,
) error {
	if strings.TrimSpace(managerSession) == "" {
		return errors.Wrapf(
			ctx,
			ErrManagerSessionRequired,
			"item %s: manager session is empty",
			itemID,
		)
	}
	return a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		delivered, err := a.wakeDeliveredSinceTx(ctx, tx, itemID, managerSession, since)
		if err != nil {
			return err
		}
		if delivered {
			// The drain already delivered this wake: re-creating the row would
			// return the same card at the next turn boundary.
			return nil
		}
		return a.pendingWakes.Add(
			ctx,
			tx,
			pendingWakeKey(managerSession, itemID),
			pendingWakeRecord{Item: *item, Since: since},
		)
	})
}

// DrainPendingWakes returns the wakes owed to managerSession and deletes their
// records in ONE transaction — drain-and-mark, never drain-and-hope.
//
// ⚠️ The atomicity IS the idempotency. The `Stop` hook that drains can fire more
// than once for one turn boundary; a second call finds the bucket empty because
// the first committed the deletion, so a wake is delivered exactly once.
//
// An item that is no longer open is dropped rather than returned: the wake it
// queued for is moot, and returning it would ask the manager to handle a gate
// that is already answered. Its record is still deleted — the wake is not owed
// any more, whatever the reason.
//
// The items are returned as they stand NOW, not as they stood when queued: a
// stored snapshot would still read `open` after the gate was answered, and the
// manager would be woken to handle a card it has already handled.
func (a *attentionStore) DrainPendingWakes(
	ctx context.Context,
	managerSession string,
) (Items, error) {
	if strings.TrimSpace(managerSession) == "" {
		return nil, errors.Wrapf(
			ctx,
			ErrManagerSessionRequired,
			"manager session is empty",
		)
	}
	var (
		keys  []string
		items Items
		now   = a.currentDateTimeGetter.Now()
	)
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		prefix := pendingWakeKeyPrefix(managerSession)
		since := map[string]libtime.DateTime{}
		if err := a.pendingWakes.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, rec pendingWakeRecord) error {
				if strings.HasPrefix(key, prefix) {
					keys = append(keys, key)
					since[key] = rec.Since
				}
				return nil
			},
		); err != nil {
			return errors.Wrap(ctx, err, "map pending wakes failed")
		}
		// Re-read and remove in a SECOND pass: bbolt does not permit deleting a
		// key from inside the iterator that is walking it, and the stored
		// snapshot is stale by construction — it cannot tell a still-open gate
		// from one answered since.
		for _, key := range keys {
			item, err := a.drainPendingWake(ctx, tx, key, prefix, managerSession, since[key], now)
			if err != nil {
				return err
			}
			if item != nil {
				items = append(items, *item)
			}
		}
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "drain pending wakes failed")
	}
	return items, nil
}

// pendingWakeRecord is what a pending-wake row stores: the card snapshot as it
// was when the record was written, plus the instant it was written.
//
// ⚠️ The instant is the `since` the drain checks deliveries against. A delivery
// that predates this record must not suppress it — a card delivered once and
// then re-opened is owed a fresh wake, and the card's own CreatedAt would
// suppress that forever.
type pendingWakeRecord struct {
	Item  Item             `json:"item"`
	Since libtime.DateTime `json:"since"`
}

// reservePendingWake takes the drain's allowance for one pending card, unless the
// card already has a delivery since this record was written.
//
// ⚠️ A pending record written at card creation can outlive a typed-line delivery
// for the same card: the drain must skip it, or the card is delivered twice.
func (a *attentionStore) reservePendingWake(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	managerSession string,
	item Item,
	since libtime.DateTime,
	now libtime.DateTime,
) (bool, error) {
	delivered, err := a.wakeDeliveredSinceTx(ctx, tx, itemID, managerSession, since)
	if err != nil {
		return false, err
	}
	if delivered {
		return false, nil
	}
	return a.reserveDrainedWake(ctx, tx, itemID, managerSession, item, now)
}

// drainPendingWake returns the item one pending record should deliver, or nil
// when the wake is moot, and always deletes the record.
//
// ⚠️ The item is re-read from the item bucket, never taken from the stored
// snapshot: the snapshot cannot tell a still-open gate from one answered or
// closed since the wake was queued.
func (a *attentionStore) drainPendingWake(
	ctx context.Context,
	tx libkv.Tx,
	key string,
	prefix string,
	managerSession string,
	since libtime.DateTime,
	now libtime.DateTime,
) (*Item, error) {
	itemID := ItemID(strings.TrimPrefix(key, prefix))
	item, err := a.loadPendingItem(ctx, tx, itemID)
	if err != nil {
		return nil, err
	}
	returned := false
	if item != nil && item.State == OpenState && !heldCard(*item) {
		returned, err = a.reservePendingWake(ctx, tx, itemID, managerSession, *item, since, now)
		if err != nil {
			return nil, err
		}
	}
	// The wake is moot — the item is gone, answered, held, closed, or the budget
	// is spent — and the record is deleted either way.
	if err := a.pendingWakes.Remove(ctx, tx, key); err != nil {
		return nil, errors.Wrapf(ctx, err, "remove pending wake %s failed", key)
	}
	if !returned {
		return nil, nil
	}
	return item, nil
}

// loadPendingItem returns the item a pending record points at, or nil when it is
// gone.
func (a *attentionStore) loadPendingItem(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
) (*Item, error) {
	item, err := a.store.Get(ctx, tx, itemID.String())
	if err == nil {
		return item, nil
	}
	if isNotFound(err) {
		return nil, nil
	}
	return nil, errors.Wrapf(ctx, err, "get item %s failed", itemID)
}

// reserveDrainedWake takes the drain's allowance and records the delivery, in
// the caller's transaction. It reports whether the wake may be returned.
//
// ⚠️ A drain is a counted emission, and the reservation is taken BEFORE the item
// is returned: of a typed send and a drain racing at the last allowance exactly
// one wins.
func (a *attentionStore) reserveDrainedWake(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	managerSession string,
	item Item,
	now libtime.DateTime,
) (bool, error) {
	used, err := a.wakeAllowanceUsed(ctx, tx, itemID, managerSession, now)
	if err != nil {
		return false, err
	}
	if used >= WakeBudgetCap {
		return false, nil
	}
	reserved := WakeEvent{
		ItemID:          itemID,
		ManagerSession:  managerSession,
		Carrier:         WakeCarrierStoreDrain,
		Kind:            WakeReserved,
		StateAtEmission: wakeStateAtEmission(item),
		At:              now,
	}
	if err := a.wakeEvents.Add(ctx, tx, wakeEventKey(reserved), reserved); err != nil {
		return false, errors.Wrapf(ctx, err, "record wake reservation %s failed", itemID)
	}
	delivered := reserved
	delivered.Kind = WakeDelivered
	if err := a.wakeEvents.Add(ctx, tx, wakeEventKey(delivered), delivered); err != nil {
		return false, errors.Wrapf(ctx, err, "record wake delivery %s failed", itemID)
	}
	return true, nil
}

// clearItemPendingWakes deletes every pending wake for one item, whatever target
// it was queued for, inside the caller's transaction.
//
// ⚠️ It is what makes an escalation mean something to the DRAIN. The row names
// its manager in its key, so a card that climbs a tier leaves the old manager's
// row behind; the drain re-reads the live item (open, unheld) and would hand the
// card to a manager the routing had already moved it off — with budget to spare,
// or once the old reservation aged out. The target write and the invalidation are
// one transaction, so a drain can never observe the new target with the old row.
func (a *attentionStore) clearItemPendingWakes(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
) error {
	suffix := "/" + itemID.String()
	var keys []string
	if err := a.pendingWakes.Map(
		ctx,
		tx,
		func(ctx context.Context, key string, _ pendingWakeRecord) error {
			if strings.HasSuffix(key, suffix) {
				keys = append(keys, key)
			}
			return nil
		},
	); err != nil {
		return errors.Wrap(ctx, err, "map pending wakes failed")
	}
	// bbolt does not permit deleting a key from inside the iterator walking it.
	for _, key := range keys {
		if err := a.pendingWakes.Remove(ctx, tx, key); err != nil {
			return errors.Wrapf(ctx, err, "remove pending wake %s failed", key)
		}
	}
	return nil
}

// PendingWakes returns the wakes owed to managerSession without draining them.
//
// It is the read half the drain's tests and the no-double-delivery check use;
// the drain itself never calls it.
func (a *attentionStore) PendingWakes(
	ctx context.Context,
	managerSession string,
) (Items, error) {
	if strings.TrimSpace(managerSession) == "" {
		return nil, errors.Wrapf(
			ctx,
			ErrManagerSessionRequired,
			"manager session is empty",
		)
	}
	var items Items
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		prefix := pendingWakeKeyPrefix(managerSession)
		return a.pendingWakes.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, rec pendingWakeRecord) error {
				if strings.HasPrefix(key, prefix) {
					items = append(items, rec.Item)
				}
				return nil
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read pending wakes failed")
	}
	return items, nil
}

// ClearPendingWakes deletes the records for the given items without returning
// them, for a wake that was delivered by a pass rather than by the drain.
//
// ⚠️ It exists because DrainPendingWakes is not the only delivery path. A wake
// persisted on a busy-composer deferral is delivered by a LATER PASS once the
// composer frees; without this call the record outlives that delivery, and the
// turn-boundary drain returns a still-open item a second time — so exactly-once
// fails across the two paths even though it holds within either one.
//
// An unknown key is not an error: the record may never have been written (the
// batch was never deferred) or may already have been drained.
func (a *attentionStore) ClearPendingWakes(
	ctx context.Context,
	managerSession string,
	itemIDs []ItemID,
) error {
	if strings.TrimSpace(managerSession) == "" {
		return errors.Wrapf(
			ctx,
			ErrManagerSessionRequired,
			"manager session is empty",
		)
	}
	if len(itemIDs) == 0 {
		return nil
	}
	return a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		for _, itemID := range itemIDs {
			if err := a.pendingWakes.Remove(
				ctx, tx, pendingWakeKey(managerSession, itemID),
			); err != nil {
				return errors.Wrapf(
					ctx, err, "remove pending wake %s failed", itemID,
				)
			}
		}
		return nil
	})
}
