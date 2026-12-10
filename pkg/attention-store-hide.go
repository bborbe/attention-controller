// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
)

// Hide records that the operator took this card off their board, as a field
// write on an open item.
//
// It is deliberately NOT a transition and NOT an answer: ValidateTransition is
// never called, and State, AnsweredAt, AnsweredBy, Decision, Answer, Answers and
// the flag pair are all left exactly as they were. The card is the operator's
// only pointer to a gate it cannot answer — a manager park card reports a prompt
// parked in another session's pane — so hiding it must not remove the item.
//
// ⚠️ It is also NOT a flag, and the two must not be merged. A flag asserts "this
// should never have reached me" and is the weekly per-producer misroute count's
// input; a live park card is correctly routed, so flagging it would count a
// routing defect that did not occur. See docs/attention-item-flagging.md.
//
// Only an open item is a card the operator is being asked, so the write is
// refused on any other state rather than applied to a record nothing renders.
// A re-hide is a valid hide and the later stamp wins, exactly as Flag does.
func (a *attentionStore) Hide(ctx context.Context, itemID ItemID) (*Item, error) {
	// Every write drops the cached history page: the answer it would
	// otherwise serve predates this change.
	defer a.historyPage.invalidate()
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		if item.State != OpenState {
			return errors.Wrapf(
				ctx,
				ErrItemNotOpen,
				"item %s is %s, not open",
				itemID,
				item.State,
			)
		}
		now := a.currentDateTimeGetter.Now()
		item.HiddenAt = &now
		if err := a.putItem(ctx, tx, *item); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		result = item
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "hide failed")
	}
	return result, nil
}

// Unhide clears HiddenAt and returns the item.
//
// ⚠️ Like Unflag it is deliberately NOT state-gated. A hidden item that is then
// answered still carries the stamp, and gating on `open` would make it
// impossible to clear, which is the opposite of "a hide is not terminal". The
// state gate belongs to Hide only.
//
// No presence gate either: unhiding is reversible and idempotent — an item
// carrying no stamp is already in the requested state, so the call succeeds and
// the item reads back unchanged.
func (a *attentionStore) Unhide(ctx context.Context, itemID ItemID) (*Item, error) {
	// Every write drops the cached history page: the answer it would
	// otherwise serve predates this change.
	defer a.historyPage.invalidate()
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		item.HiddenAt = nil
		if err := a.putItem(ctx, tx, *item); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		result = item
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "unhide failed")
	}
	return result, nil
}
