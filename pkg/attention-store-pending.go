// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the PENDING-DELIVERY store: the durable per-producer-session
// index written in the same transaction as the answer. It lives beside
// attention-store-impl.go rather than inside it because that file sits at the
// repository's 2000-line ceiling.

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// pendingDeliveryBucketName is the bucket the pending-delivery records live in.
// It is a STORAGE layout, not a schema: the schema names the record, this names
// where it is kept.
var pendingDeliveryBucketName = libkv.NewBucketName("attention-pending-deliveries")

// pendingDeliveryRetention is how long a terminal pending-delivery record
// (delivered, cancelled, expired_before_delivery) is kept after its last
// change. Terminal records are audit, not inbox: without a retention the bucket
// grows with every answer the store has ever taken, and the per-tick expiry
// sweep would scan that unbounded set for the life of the process.
const pendingDeliveryRetention = 7 * 24 * time.Hour

// WithPendingDeliveryWriteHook installs a test seam that fails the
// pending-delivery write inside the answer transaction. Nil in production.
func WithPendingDeliveryWriteHook(hook func() error) AttentionStoreOption {
	return pendingDeliveryWriteHookOption{hook: hook}
}

type pendingDeliveryWriteHookOption struct {
	hook func() error
}

func (o pendingDeliveryWriteHookOption) applyAttentionStoreOption(store *attentionStore) {
	store.pendingDeliveryWriteHook = o.hook
}

// writePendingDeliveryForAnswer writes (or clears) the pending-delivery entry
// inside the answer transaction.
//
// ⚠️ It runs INSIDE the caller's write transaction: the answer and its
// pending-delivery entry commit together, and a failure here aborts the whole
// transaction, so an item can never carry an answer without its pending entry.
//
// ⚠️ Only the FIRST answer write creates the entry. The delivery arm's release
// write is a second Answer on the same card and must not reset a pending entry
// back to waiting.
func (a *attentionStore) writePendingDeliveryForAnswer(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	now libtime.DateTime,
	firstWrite bool,
) error {
	if !firstWrite {
		return nil
	}
	// Nothing an arm can deliver — no answer content, a card parked for
	// evidence, a producer with no deliverable session, or a target that is not
	// a session id — writes no pending-delivery entry. A parked or label-target
	// entry would wait forever: the delivery arm never carries those cards.
	if !answerCarriesDelivery(item) ||
		item.State == AwaitingEvidenceState ||
		itemHasNoDeliverableSession(item) {
		if err := a.pendingDeliveries.Remove(ctx, tx, item.ItemID.String()); err != nil {
			return errors.Wrap(ctx, err, "remove pending delivery failed")
		}
		return nil
	}
	targetSession, ok := itemSessionID(ctx, item)
	if !ok || SessionID(targetSession).Validate(ctx) != nil {
		if err := a.pendingDeliveries.Remove(ctx, tx, item.ItemID.String()); err != nil {
			return errors.Wrap(ctx, err, "remove pending delivery failed")
		}
		return nil
	}
	if a.pendingDeliveryWriteHook != nil {
		if err := a.pendingDeliveryWriteHook(); err != nil {
			return errors.Wrap(ctx, err, "pending delivery write hook failed")
		}
	}
	pending := PendingDelivery{
		ItemID:        item.ItemID,
		TargetSession: targetSession,
		Status:        PendingWaiting,
		ReasonCode:    PendingReasonDelivering,
		NextAttemptAt: &now,
		ExpiresAt:     PendingDeliveryExpiryFor(item),
		AnsweredAt:    item.AnsweredAt,
		AnswerID:      item.AnswerID,
		UpdatedAt:     &now,
	}
	if err := pending.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate pending delivery failed")
	}
	if err := a.pendingDeliveries.Add(ctx, tx, item.ItemID.String(), pending); err != nil {
		return errors.Wrap(ctx, err, "add pending delivery failed")
	}
	return nil
}

// ListPendingBySession returns the pending-delivery entries waiting for the
// given producer session, in item-id order.
//
// ⚠️ It reads the cached pending-delivery population instead of mapping the
// whole bucket per call. See pendingDeliveriesSnapshot.
func (a *attentionStore) ListPendingBySession(
	ctx context.Context,
	targetSession string,
) (PendingDeliveries, error) {
	entries, err := a.pendingDeliveriesSnapshot(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list pending deliveries failed")
	}
	var result PendingDeliveries
	for _, pending := range entries {
		if pending.TargetSession == targetSession && pending.Status == PendingWaiting {
			result = append(result, pending)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ItemID < result[j].ItemID })
	return result, nil
}

// PendingDeliveriesFor returns the pending-delivery records for the given
// items, read from the cached pending-delivery population. Items without an
// entry are absent from the map.
//
// ⚠️ The board read uses this instead of one read transaction per row: the
// per-row form measured ~2700 read transactions a second per board read. The
// single `View` that replaced it still decoded per item (0.71 s of a 180 s
// profile on v0.180.9, 0.39 % of one core), so the read is served from the
// cached population instead — rebuilt only after a pending write commits.
func (a *attentionStore) PendingDeliveriesFor(
	ctx context.Context,
	items Items,
) (map[ItemID]*PendingDelivery, error) {
	result := make(map[ItemID]*PendingDelivery, len(items))
	if len(items) == 0 {
		return result, nil
	}
	entries, err := a.pendingDeliveriesSnapshot(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "pending deliveries read failed")
	}
	for _, item := range items {
		pending, ok := entries[item.ItemID.String()]
		if !ok {
			continue
		}
		copied := pending
		result[item.ItemID] = &copied
	}
	return result, nil
}

// PendingDeliveryFor returns the pending-delivery record for one item, or nil
// when none exists.
//
// ⚠️ Served from the cached pending-delivery population (see
// PendingDeliveriesFor); the watcher's overdue-held resolver calls it once per
// held card per cycle (0.24 s of a 180 s profile on v0.180.9).
func (a *attentionStore) PendingDeliveryFor(
	ctx context.Context,
	itemID ItemID,
) (*PendingDelivery, error) {
	entries, err := a.pendingDeliveriesSnapshot(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "pending delivery read failed")
	}
	pending, ok := entries[itemID.String()]
	if !ok {
		return nil, nil
	}
	copied := pending
	return &copied, nil
}

// SetPendingDeliveryWaiting records that the answer is still waiting on the
// named blocker, with the next attempt time.
//
// ⚠️ A missing entry or an entry that already left the waiting set is
// ErrPendingDeliveryNotWaiting, never a silent no-op: a caller resetting the
// schedule must not report success for a reset that never happened.
func (a *attentionStore) SetPendingDeliveryWaiting(
	ctx context.Context,
	itemID ItemID,
	reasonCode PendingReasonCode,
	reason string,
	nextAttemptAt *libtime.DateTime,
) error {
	now := a.currentDateTimeGetter.Now()
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		pending, err := a.pendingDeliveries.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(
					ctx, ErrPendingDeliveryNotWaiting,
					"item %s has no pending delivery", itemID,
				)
			}
			return errors.Wrap(ctx, err, "get pending delivery failed")
		}
		if pending.Status != PendingWaiting {
			return errors.Wrapf(
				ctx, ErrPendingDeliveryNotWaiting,
				"item %s pending delivery is %s", itemID, pending.Status,
			)
		}
		pending.ReasonCode = reasonCode
		pending.Reason = reason
		pending.NextAttemptAt = nextAttemptAt
		// The waiting count is the backoff exponent. A delivering reset (the
		// operator's retry) clears it; every waiting verdict escalates it.
		if reasonCode == PendingReasonDelivering {
			pending.WaitingCount = 0
		} else {
			pending.WaitingCount++
		}
		pending.UpdatedAt = &now
		if err := pending.Validate(ctx); err != nil {
			return errors.Wrap(ctx, err, "validate pending delivery failed")
		}
		return a.pendingDeliveries.Add(ctx, tx, itemID.String(), *pending)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "set pending delivery waiting failed")
	}
	return nil
}

// MarkPendingDeliveryDelivered records that the pending answer reached its
// producer session.
func (a *attentionStore) MarkPendingDeliveryDelivered(
	ctx context.Context,
	itemID ItemID,
) error {
	return a.updatePendingDelivery(
		ctx,
		itemID,
		func(pending *PendingDelivery, now libtime.DateTime) {
			pending.Status = PendingDelivered
			pending.ReasonCode = ""
			pending.Reason = ""
			pending.UpdatedAt = &now
		},
	)
}

// markPendingDeliveryDeliveredTx ends an item's pending-delivery entry as
// delivered inside the caller's transaction; a missing or already-terminal
// entry is a no-op.
func (a *attentionStore) markPendingDeliveryDeliveredTx(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
) error {
	pending, err := a.pendingDeliveries.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return errors.Wrap(ctx, err, "get pending delivery failed")
	}
	if pending.Status != PendingWaiting {
		return nil
	}
	now := a.currentDateTimeGetter.Now()
	pending.Status = PendingDelivered
	pending.ReasonCode = ""
	pending.Reason = ""
	pending.UpdatedAt = &now
	if err := pending.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate pending delivery failed")
	}
	if err := a.pendingDeliveries.Add(ctx, tx, itemID.String(), *pending); err != nil {
		return errors.Wrap(ctx, err, "add pending delivery failed")
	}
	return nil
}

// MarkPendingDeliveryCancelled records that the operator closed the card, so
// the pending entry no longer waits for delivery.
func (a *attentionStore) MarkPendingDeliveryCancelled(
	ctx context.Context,
	itemID ItemID,
) error {
	return a.updatePendingDelivery(
		ctx,
		itemID,
		func(pending *PendingDelivery, now libtime.DateTime) {
			pending.Status = PendingCancelled
			pending.ReasonCode = ""
			pending.Reason = ""
			pending.UpdatedAt = &now
		},
	)
}

// MarkPendingDeliveryExpired records that a time-sensitive answer's validity
// deadline passed before delivery. It is distinct from the attempt-record
// outcome `expired`.
func (a *attentionStore) MarkPendingDeliveryExpired(
	ctx context.Context,
	itemID ItemID,
) error {
	return a.updatePendingDelivery(
		ctx,
		itemID,
		func(pending *PendingDelivery, now libtime.DateTime) {
			pending.Status = PendingExpiredBeforeDelivery
			pending.ReasonCode = PendingReasonAnswerExpired
			pending.Reason = PendingReasonAnswerExpired.BoardText()
			pending.UpdatedAt = &now
		},
	)
}

// updatePendingDelivery applies mutate to the item's pending-delivery record
// inside a write transaction; a missing record is a no-op.
func (a *attentionStore) updatePendingDelivery(
	ctx context.Context,
	itemID ItemID,
	mutate func(pending *PendingDelivery, now libtime.DateTime),
) error {
	now := a.currentDateTimeGetter.Now()
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		pending, err := a.pendingDeliveries.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "get pending delivery failed")
		}
		mutate(pending, now)
		if err := pending.Validate(ctx); err != nil {
			return errors.Wrap(ctx, err, "validate pending delivery failed")
		}
		return a.pendingDeliveries.Add(ctx, tx, itemID.String(), *pending)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "update pending delivery failed")
	}
	return nil
}

// ExpirePendingDeliveries moves every waiting pending-delivery entry whose
// delivery deadline has passed to expired_before_delivery. It returns how many
// entries expired.
//
// ⚠️ Only a time-sensitive answer carries a delivery deadline (ExpiresAt); an
// ordinary message's entry has none and stays waiting past the item's own
// expires_at.
//
// ⚠️ The due check reads the cached pending-delivery population (rebuilt only
// after a pending write commits), so a no-op pass opens no transaction at all,
// and the write transaction is opened only when there is something to write or
// prune. bbolt's Update commits a meta page and fdatasyncs on every call even
// when nothing changed, so an unconditional Update per tick made a no-op expiry
// pass the largest single CPU consumer of the delivery arm (measured 2026-12-24:
// 3.10 s of a 180 s profile, 2.50 s of it in the commit).
func (a *attentionStore) ExpirePendingDeliveries(ctx context.Context) (int, error) {
	now := a.currentDateTimeGetter.Now()
	due, err := a.pendingExpiryDue(ctx, now)
	if err != nil {
		return 0, errors.Wrap(ctx, err, "plan pending delivery expiry failed")
	}
	if !due {
		return 0, nil
	}
	expired := 0
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		var applyErr error
		expired, applyErr = a.applyPendingExpiry(ctx, tx, now)
		return applyErr
	})
	if err != nil {
		return 0, errors.Wrap(ctx, err, "expire pending deliveries failed")
	}
	return expired, nil
}

// applyPendingExpiry writes and prunes one expiry plan inside a write
// transaction and returns how many entries expired.
func (a *attentionStore) applyPendingExpiry(
	ctx context.Context,
	tx libkv.Tx,
	now libtime.DateTime,
) (int, error) {
	expireKeys, expireRecords, pruneKeys, err := a.pendingExpiryPlan(ctx, tx, now)
	if err != nil {
		return 0, err
	}
	expired := 0
	// ⚠️ Second pass: bbolt does not permit writing or removing a key from
	// inside the iterator that is walking its bucket.
	for i, key := range expireKeys {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := a.pendingDeliveries.Add(ctx, tx, key, expireRecords[i]); err != nil {
			return 0, errors.Wrap(ctx, err, "expire pending delivery failed")
		}
		expired++
	}
	for _, key := range pruneKeys {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := a.pendingDeliveries.Remove(ctx, tx, key); err != nil {
			return 0, errors.Wrap(ctx, err, "prune pending delivery failed")
		}
	}
	return expired, nil
}

// pendingExpiryDue reports whether one expiry pass has anything to write or
// prune, from the cached population, so a no-op pass opens no transaction at
// all.
//
// ⚠️ The population is served from pendingDeliveriesCache (rebuilt only after a
// pending write commits): the old form mapped and decoded the whole bucket on
// every two-second tick — 0.73 s of a 180 s profile (4.50 %) on v0.180.5.
func (a *attentionStore) pendingExpiryDue(
	ctx context.Context,
	now libtime.DateTime,
) (bool, error) {
	entries, err := a.pendingDeliveriesSnapshot(ctx)
	if err != nil {
		return false, err
	}
	// ⚠️ A plain scan, not planPendingExpiry: the two-second precheck only asks
	// whether anything is due, so it neither sorts the population nor allocates
	// a plan. The sorted plan is built inside the write transaction only when
	// this says there is something to do.
	for _, pending := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if pending.Status != PendingWaiting {
			if pending.UpdatedAt != nil &&
				now.Time().After(pending.UpdatedAt.Time().Add(pendingDeliveryRetention)) {
				return true, nil
			}
			continue
		}
		if pending.ExpiresAt != nil && !now.Time().Before(pending.ExpiresAt.Time()) {
			return true, nil
		}
	}
	return false, nil
}

// pendingDeliveriesSnapshot returns the decoded pending-delivery population,
// cached across calls and rebuilt only after a pending write commits.
func (a *attentionStore) pendingDeliveriesSnapshot(
	ctx context.Context,
) (map[string]PendingDelivery, error) {
	entries, gen := a.pendingDeliveriesCache.snapshot()
	if entries != nil {
		return entries, nil
	}
	entries = make(map[string]PendingDelivery)
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.pendingDeliveries.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, pending PendingDelivery) error {
				entries[key] = pending
				return nil
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "pending deliveries snapshot failed")
	}
	a.pendingDeliveriesCache.store(gen, entries)
	return entries, nil
}

// pendingExpiryPlan collects what one expiry pass must write and prune without
// touching the bucket it is walking: the waiting entries whose deadline passed
// (already mutated to expired_before_delivery) and the terminal entries past
// their retention.
func (a *attentionStore) pendingExpiryPlan(
	ctx context.Context,
	tx libkv.Tx,
	now libtime.DateTime,
) ([]string, []PendingDelivery, []string, error) {
	entries := make(map[string]PendingDelivery)
	err := a.pendingDeliveries.Map(
		ctx,
		tx,
		func(ctx context.Context, key string, pending PendingDelivery) error {
			entries[key] = pending
			return nil
		},
	)
	if err != nil {
		return nil, nil, nil, errors.Wrap(ctx, err, "map pending deliveries failed")
	}
	return planPendingExpiry(ctx, entries, now)
}

// planPendingExpiry computes the expiry plan from a decoded population: the
// waiting entries whose deadline passed, and the terminal entries past their
// retention. It is pure so the cached precheck and the in-transaction plan
// share one decision.
func planPendingExpiry(
	ctx context.Context,
	entries map[string]PendingDelivery,
	now libtime.DateTime,
) ([]string, []PendingDelivery, []string, error) {
	var (
		expireKeys    []string
		expireRecords []PendingDelivery
		pruneKeys     []string
	)
	// ⚠️ Sorted keys: the old bbolt Map walked the bucket in key order, and a
	// map iteration is random — sort so the plan (and any log/test order) stays
	// deterministic.
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		pending := entries[key]
		if pending.Status != PendingWaiting {
			// A terminal record is audit: kept for its retention, then
			// pruned so the bucket stays bounded by the waiting set.
			if pending.UpdatedAt != nil &&
				now.Time().After(pending.UpdatedAt.Time().Add(pendingDeliveryRetention)) {
				pruneKeys = append(pruneKeys, key)
			}
			continue
		}
		if pending.ExpiresAt == nil || now.Time().Before(pending.ExpiresAt.Time()) {
			continue
		}
		pending.Status = PendingExpiredBeforeDelivery
		pending.ReasonCode = PendingReasonAnswerExpired
		pending.Reason = PendingReasonAnswerExpired.BoardText()
		pending.UpdatedAt = &now
		if err := pending.Validate(ctx); err != nil {
			return nil, nil, nil, errors.Wrap(ctx, err, "validate pending delivery failed")
		}
		expireKeys = append(expireKeys, key)
		expireRecords = append(expireRecords, pending)
	}
	return expireKeys, expireRecords, pruneKeys, nil
}

// ReconcileBacklog walks the existing failed-delivery backlog and reports one
// line per item: `item=<id> disposition=<redeliver|skip>`.
//
// A backlog item is CONSUMED when the store holds evidence the answer reached
// its producer — the attempt record's outcome is `delivered`, the item's
// answer_delivery is `delivered`, a consumption receipt exists for the item's
// CURRENT answer id, or the item was closed — and is UNCONSUMED otherwise. An
// unconsumed item's pending-delivery entry is re-armed (waiting, next attempt
// now) and a consumed one is skipped.
//
// ⚠️ The receipt is matched on answer_id: a receipt for a superseded answer
// generation (a revised answer has a new id) does NOT mark the revised answer
// consumed.
func (a *attentionStore) ReconcileBacklog(
	ctx context.Context,
	w io.Writer,
) (int, error) {
	items, err := a.allStoredItems(ctx)
	if err != nil {
		return 0, errors.Wrap(ctx, err, "read items failed")
	}
	now := a.currentDateTimeGetter.Now()
	reconciled := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return reconciled, err
		}
		counted, err := a.reconcileBacklogItem(ctx, item, now, w)
		if err != nil {
			return reconciled, err
		}
		if counted {
			reconciled++
		}
	}
	return reconciled, nil
}

// ReportBacklog walks the existing failed-delivery backlog and reports one
// line per item: `item=<id> disposition=<redeliver|skip>`. It is READ-ONLY:
// it re-arms no pending-delivery entry and writes nothing to the store, so the
// operator can read every backlog item's disposition before any bulk
// redelivery. ReconcileBacklog is the write path that re-arms the unconsumed
// items.
func (a *attentionStore) ReportBacklog(
	ctx context.Context,
	w io.Writer,
) (int, error) {
	items, err := a.allStoredItems(ctx)
	if err != nil {
		return 0, errors.Wrap(ctx, err, "read items failed")
	}
	reported := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return reported, err
		}
		disposition, inBacklog, err := a.backlogDisposition(ctx, item)
		if err != nil {
			return reported, err
		}
		if !inBacklog {
			continue
		}
		if _, err := fmt.Fprintf(w, "item=%s disposition=%s\n", item.ItemID, disposition); err != nil {
			return reported, errors.Wrap(ctx, err, "write reconciliation line failed")
		}
		reported++
	}
	return reported, nil
}

// backlogDisposition reports whether an item belongs to the failed-delivery
// backlog and, when it does, its disposition: `redeliver` when the item is
// unconsumed, `skip` when the store already holds evidence the answer reached
// its producer. It reads only — it writes nothing and re-arms nothing.
func (a *attentionStore) backlogDisposition(
	ctx context.Context,
	item Item,
) (string, bool, error) {
	report, err := a.Delivery(ctx, item.ItemID)
	if err != nil {
		if errors.Is(err, ErrItemNotFound) {
			return "", false, nil
		}
		return "", false, errors.Wrapf(ctx, err, "read delivery for %s failed", item.ItemID)
	}
	if report == nil || report.Status != FailedStatus {
		return "", false, nil
	}
	// A card with no current answer, or one no arm can deliver to, is not
	// re-armed: a waiting entry for it could never be delivered or expired.
	// A decision-only permission/approve answer carries its verdict in Decision,
	// so answerCarriesDelivery (not an Answer-presence check) is what decides
	// whether the item has an answer to deliver. A parked, hidden, sent_unrecorded
	// or undeliverable answer is never re-armed.
	consumed := report.Outcome == DeliveredOutcome ||
		item.AnswerDelivery == DeliveredAnswerDelivery ||
		item.AnswerDelivery == SentUnrecordedAnswerDelivery ||
		item.State == ClosedState ||
		item.AnsweredAt == nil ||
		item.State == AwaitingEvidenceState ||
		!answerCarriesDelivery(item) ||
		itemHasNoDeliverableSession(item)
	if !consumed {
		receipt, receiptErr := a.AnswerConsumptionFor(ctx, item.ItemID)
		if receiptErr != nil {
			return "", false, errors.Wrapf(
				ctx, receiptErr, "read answer consumption for %s failed", item.ItemID,
			)
		}
		if receipt != nil && item.AnswerID != "" && receipt.AnswerID == item.AnswerID {
			consumed = true
		}
	}
	pending, pendingErr := a.PendingDeliveryFor(ctx, item.ItemID)
	if pendingErr != nil {
		return "", false, errors.Wrapf(
			ctx,
			pendingErr,
			"read pending delivery for %s failed",
			item.ItemID,
		)
	}
	if pending != nil && pending.Status != PendingWaiting {
		// A delivered, cancelled or expired pending entry is not re-armed: the
		// backlog report never resurrects an entry that already left the waiting
		// set.
		consumed = true
	}
	if consumed {
		return "skip", true, nil
	}
	return "redeliver", true, nil
}

// reconcileBacklogItem reconciles one failed-backlog item: it reports the
// item's disposition and re-arms the pending-delivery entry of an unconsumed
// item. It reports whether the item belonged to the backlog.
func (a *attentionStore) reconcileBacklogItem(
	ctx context.Context,
	item Item,
	now libtime.DateTime,
	w io.Writer,
) (bool, error) {
	disposition, inBacklog, err := a.backlogDisposition(ctx, item)
	if err != nil {
		return false, err
	}
	if !inBacklog {
		return false, nil
	}
	if _, err := fmt.Fprintf(w, "item=%s disposition=%s\n", item.ItemID, disposition); err != nil {
		return false, errors.Wrap(ctx, err, "write reconciliation line failed")
	}
	if disposition == "skip" {
		return true, nil
	}
	if err := a.rearmPendingDelivery(ctx, item, now); err != nil {
		return false, err
	}
	return true, nil
}

// rearmPendingDelivery re-arms an unconsumed backlog item's pending-delivery
// entry (waiting, next attempt now), creating the entry if absent.
func (a *attentionStore) rearmPendingDelivery(
	ctx context.Context,
	item Item,
	now libtime.DateTime,
) error {
	targetSession, ok := itemSessionID(ctx, item)
	if !ok || SessionID(targetSession).Validate(ctx) != nil {
		// Nothing deliverable to arm: never write a phantom waiting entry.
		return nil
	}
	pending := PendingDelivery{
		ItemID:        item.ItemID,
		TargetSession: targetSession,
		Status:        PendingWaiting,
		ReasonCode:    PendingReasonDelivering,
		NextAttemptAt: &now,
		ExpiresAt:     PendingDeliveryExpiryFor(item),
		AnsweredAt:    item.AnsweredAt,
		AnswerID:      item.AnswerID,
		UpdatedAt:     &now,
	}
	if err := pending.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate pending delivery failed")
	}
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		existing, getErr := a.pendingDeliveries.Get(ctx, tx, item.ItemID.String())
		if getErr != nil && !isNotFound(getErr) {
			return errors.Wrap(ctx, getErr, "get pending delivery failed")
		}
		if getErr == nil && existing != nil && existing.Status != PendingWaiting {
			return nil
		}
		return a.pendingDeliveries.Add(ctx, tx, item.ItemID.String(), pending)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "rearm pending delivery failed")
	}
	return nil
}

// allStoredItems reads every item in the store bucket, including closed ones —
// the reconciliation report must name a closed backlog item's disposition.
func (a *attentionStore) allStoredItems(ctx context.Context) ([]Item, error) {
	var items []Item
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.store.Map(ctx, tx, func(ctx context.Context, _ string, item Item) error {
			items = append(items, item)
			return nil
		})
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read all items failed")
	}
	return items, nil
}
