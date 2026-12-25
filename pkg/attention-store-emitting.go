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
// A `raised_at → woken_at` measurement read that log and so measured a selected
// population: the cards whose composer happened to be free. The deferred
// majority, delivered on the manager's own turn cadence, counted as absent.
//
// It is a decorator, like NewNotifyingAttentionStore: the store's interface, its
// read path and the item schema are untouched, and only one method gains a side
// effect. Every other method is promoted from the embedded interface unchanged.
//
// ⚠️ The emission is written AFTER the drain transaction commits, from a clock
// this decorator holds — so its EmittedAt is a second read and can differ from
// the `WakeDelivered` stamp the store wrote inside that transaction by a few
// milliseconds. It is also written BEFORE the handler encodes the response, so
// an encode failure leaves a record of a delivery the manager never received.
// Both are acceptable for a latency measurement and neither is silent: the cards
// are deleted either way, so the store, not the log, is the authority on whether
// a drain happened.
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

// AnswerClaimFor delegates: a read-only lookup, the pointer route's at-most-once
// guard. ⚠️ The embedded AttentionStore interface does not carry this optional
// method (answerClaimReader), so it is forwarded explicitly — otherwise a type
// assertion on the production decorator chain fails and the live-claim check
// never runs.
func (e *emittingAttentionStore) AnswerClaimFor(
	ctx context.Context,
	itemID ItemID,
) (*AnswerClaim, error) {
	reader, ok := e.AttentionStore.(answerClaimReader)
	if !ok {
		return nil, nil
	}
	return reader.AnswerClaimFor(ctx, itemID)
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
// The emission itself is built by newBatchEmission, the one place the
// ids/created-at parallel invariant lives.
//
// ⚠️ A nil sink is tolerated and the getter is not guarded: the sink is optional
// (a host with no emission log still drains), while a nil clock would be a
// wiring defect that should fail loudly rather than silently stamp zero.
func (e *emittingAttentionStore) recordDrain(
	ctx context.Context,
	managerSession string,
	items Items,
) {
	if e.sink == nil || len(items) == 0 {
		return
	}
	emission := newBatchEmission(
		managerSession, WakeCarrierStoreDrain, e.currentDateTimeGetter.Now(), items,
	)
	if err := e.sink.Append(ctx, emission); err != nil {
		glog.Warningf(
			"job=manager-wake action=drain_emission_error items=%d manager=%s error=%v",
			len(emission.ItemIDs),
			managerSession,
			err,
		)
	}
}
