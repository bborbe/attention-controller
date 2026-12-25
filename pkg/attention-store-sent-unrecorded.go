// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the `sent_unrecorded` marker write. It lives beside
// attention-store-reopen.go rather than inside attention-store-impl.go because
// that file sits at the repository's 2000-line ceiling.

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// MarkSentUnrecorded records that an answer was typed (and may have been
// submitted) but no delivery outcome was recorded, so the answer may have
// arrived. It sets AnswerDelivery to `sent_unrecorded` and leaves the card's
// answerable state untouched: it does NOT reopen, does NOT settle, and does NOT
// clear answered_at — an ambiguous delivery is not a failure.
//
// The first mark also raises ONE operator-visible notice for the card (see
// mintSentUnrecordedNotice); a repeated mark raises none.
//
// ⚠️ It is a compare-and-set on answered_at, exactly like
// ReopenAfterFailedDelivery: a stale delivery cycle that observed an OLDER
// answer must not stamp a fresher one. A nil expectedAnsweredAt means "any" and
// is for tests only.
//
// It is idempotent and never downgrades a card already `delivered`. A card with
// no answer is a no-op. See [[Attention Item Schema]] § Delivery attempts →
// The reopen contract.
func (a *attentionStore) MarkSentUnrecorded(
	ctx context.Context,
	itemID ItemID,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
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
		marked, err := markSentUnrecordedItem(ctx, item, expectedAnsweredAt)
		if err != nil {
			return err
		}
		if marked == nil {
			// Nothing to mark: no answer, a stale observation, or a card that
			// already delivered. The caller gets the item unchanged.
			result = item
			return nil
		}
		if err := a.putItem(ctx, tx, *marked); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		if err := a.mintSentUnrecordedNotice(
			ctx, tx, *marked, a.currentDateTimeGetter.Now(),
		); err != nil {
			return errors.Wrap(ctx, err, "mint sent-unrecorded notice failed")
		}
		result = marked
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "mark sent unrecorded failed")
	}
	return result, nil
}

// markSentUnrecordedItem decides whether item may be marked `sent_unrecorded`
// and, if so, mutates it in place and returns it. It returns nil when the write
// would be a no-op, leaving the item untouched.
//
// ⚠️ It is split out of MarkSentUnrecorded so the decision reads on its own and
// the store method stays under the cognitive-complexity ceiling.
func markSentUnrecordedItem(
	ctx context.Context,
	item *Item,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	if item.AnsweredAt == nil {
		// No answer to be ambiguous about.
		return nil, nil
	}
	if expectedAnsweredAt != nil && !item.AnsweredAt.Time().Equal(expectedAnsweredAt.Time()) {
		// A second answer arrived since the caller's observation: this cycle is
		// stale and must not stamp the fresher answer.
		return nil, nil
	}
	// ⚠️ Never downgrade a delivered answer, and stay idempotent: an answer that
	// already reached its session is not "unrecorded", and a second mark of an
	// already-marked card changes nothing.
	if item.AnswerDelivery == DeliveredAnswerDelivery ||
		item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return nil, nil
	}
	item.AnswerDelivery = SentUnrecordedAnswerDelivery
	if err := item.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate sent-unrecorded item failed")
	}
	return item, nil
}
