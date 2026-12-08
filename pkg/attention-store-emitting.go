// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// NewEmittingAttentionStore wraps an AttentionStore so the turn-boundary wake
// drain records the same emission the typed-line path records.
//
// ⚠️ It exists because the drain was invisible. `DrainPendingWakes` delivers a
// deferred card and writes `WakeReserved`/`WakeDelivered` with
// `WakeCarrierStoreDrain`, but it wrote no `ManagerWakeEmission` — so
// `ManagerWakeEmissionLogPath` recorded only the typed-line half of delivery.
// Measured 2026-12-08: of 252 cards queued in a 17.4 h log, **208 (83%) never
// appeared in the emission log at all**. A `raised_at → woken_at` measurement
// read that log and so measured a selected population — the cards whose
// composer happened to be free — while the deferred majority, delivered on the
// manager's own turn cadence, counted as absent.
//
// It is a decorator, like NewNotifyingAttentionStore: the store's interface, its
// read path and the item schema are untouched, and only one method gains a side
// effect. Every other method is promoted from the embedded interface unchanged.
func NewEmittingAttentionStore(
	store AttentionStore,
	sink ManagerWakeEmissionSink,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
) AttentionStore {
	return &emittingAttentionStore{
		AttentionStore:        store,
		sink:                  sink,
		currentDateTimeGetter: currentDateTimeGetter,
	}
}

type emittingAttentionStore struct {
	AttentionStore
	sink                  ManagerWakeEmissionSink
	currentDateTimeGetter libtime.CurrentDateTimeGetter
}

// DrainPendingWakes delegates, then records one emission naming every card the
// drain delivered.
//
// ⚠️ A failed emission write never fails the drain: the cards have already been
// deleted from the store and returned to the manager, so the delivery is a fact
// whatever the log says. Losing the record costs one unmeasured wake; failing
// the drain would cost the wake itself.
func (e *emittingAttentionStore) DrainPendingWakes(
	ctx context.Context,
	managerSession string,
) (Items, error) {
	items, err := e.AttentionStore.DrainPendingWakes(ctx, managerSession)
	if err != nil {
		return nil, err
	}
	e.recordDrain(ctx, managerSession, items)
	return items, nil
}

// recordDrain appends one emission for a drain that delivered at least one card.
//
// It names no single ItemID: a drain can carry several cards, and the single-id
// field means "the wake named exactly one". ItemIDs and ItemCreatedAt carry the
// batch, in the same order.
func (e *emittingAttentionStore) recordDrain(
	ctx context.Context,
	managerSession string,
	items Items,
) {
	if e.sink == nil || len(items) == 0 {
		return
	}
	ids := make([]ItemID, 0, len(items))
	createdAt := make([]libtime.DateTime, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ItemID)
		createdAt = append(createdAt, item.CreatedAt)
	}
	emission := ManagerWakeEmission{
		ManagerSession: managerSession,
		EmittedAt:      e.currentDateTimeGetter.Now(),
		ItemIDs:        ids,
		ItemCreatedAt:  createdAt,
	}
	if len(ids) == 1 {
		emission.ItemID = ids[0]
	}
	if err := e.sink.Append(ctx, emission); err != nil {
		glog.Warningf(
			"job=manager-wake action=drain_emission_error items=%d manager=%s error=%v",
			len(ids),
			managerSession,
			err,
		)
	}
}
