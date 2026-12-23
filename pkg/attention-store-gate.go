// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	"github.com/bborbe/validation"
)

// BindGate stamps the wrapper's pending-request id on a HELD permission card
// once its own park registers, clearing GateHeld so the card becomes
// answerable.
//
// ⚠️ First-write-wins and narrow on purpose: only an open, unanswered, held
// permission card with no request id is touched. A card that already carries an
// id, has been answered, or is closed is a no-op that returns (nil, nil) — a
// late or duplicate bind can never re-point a card at another gate, and the nil
// result tells the caller the write changed nothing.
func (a *attentionStore) BindGate(
	ctx context.Context,
	itemID ItemID,
	requestID string,
) (*Item, error) {
	if requestID == "" {
		return nil, errors.Wrapf(ctx, validation.Error, "request id is required")
	}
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
		if !item.GateWaiting() {
			return nil
		}
		item.RequestID = requestID
		item.GateHeld = false
		if err := a.putItem(ctx, tx, *item); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		result = item
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "bind gate failed")
	}
	return result, nil
}
