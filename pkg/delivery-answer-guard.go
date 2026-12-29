// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"
)

// DeliveryAnswerStillWaiting re-reads the card directly before a keystroke so an
// answer that no longer waits for delivery is never pressed into the session:
// already delivered (the typed route, the Stop-hook pointer poll, or another
// arm), withdrawn (the card is closed), or superseded (a newer answer
// generation).
//
// ⚠️ Fail closed: a store read error, a missing card, or a delivery that names
// no card (a stranded answer line restored from a record written before the
// card id was stored) answers false, so the carrier refuses the Enter and the
// next tick decides. Bare wake lines (a manager wake for one item, a compact
// trio command, a gate record) skip the guard in the carrier — they are not
// answers even when they name an item id.
func (j *attentionWatcherJob) DeliveryAnswerStillWaiting(
	ctx context.Context,
	delivery *PaneDelivery,
) bool {
	if delivery == nil || delivery.StoreItemID == "" {
		return false
	}
	item, err := j.store.Get(ctx, ItemID(delivery.StoreItemID))
	if err != nil || item == nil {
		return false
	}
	if item.State != OpenState && item.State != AnsweredState {
		return false
	}
	if item.AnsweredAt == nil {
		return false
	}
	// ⚠️ The generation comparison is exact when the delivery carries an answer
	// id. A delivery with NO answer id (a legacy stranded answer line whose
	// record predates the field, or a pre-change answer) is tied to the card by
	// its answered-at stamp alone: no stamp means it cannot be tied, so it fails
	// closed; a stamp that differs from the card's answered_at is a superseded
	// answer and is refused.
	if delivery.AnswerID != "" {
		if item.AnswerID != delivery.AnswerID {
			return false
		}
	} else if delivery.AnswerStamp == "" {
		return false
	}
	if delivery.AnswerStamp != "" && item.AnsweredAt != nil &&
		item.AnsweredAt.Time().UTC().Format(time.RFC3339) != delivery.AnswerStamp {
		return false
	}
	if item.AnswerDelivery == DeliveredAnswerDelivery ||
		item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return false
	}
	// ⚠️ The pointer poll takes the answer before the store changes: the
	// transcript's poll ANSWERED result is the evidence, the same read the
	// delivery arm's own settle uses.
	if j.pointerPollAnswered(*item, delivery.SessionID) {
		return false
	}
	return true
}
