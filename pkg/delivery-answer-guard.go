// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
)

// DeliveryAnswerStillWaiting re-reads the card directly before a keystroke so an
// answer that no longer waits for delivery is never pressed into the session:
// already delivered (the typed route, the Stop-hook pointer poll, or another
// arm), withdrawn (the card is closed), or superseded (a newer answer
// generation).
//
// ⚠️ Fail closed: a store read error or a missing card answers false, so the
// carrier refuses the Enter and the next tick decides.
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
	if delivery.AnswerID != "" && item.AnswerID != delivery.AnswerID {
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
