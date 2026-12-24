// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the duplicate-question close: when one card for a question
// is answered, every other open card standing for the same question is closed
// as a duplicate of that answer. It lives beside attention-store-impl.go rather
// than inside it because that file sits at the repository's 2000-line ceiling.

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// closeDuplicateQuestionCards closes every other open card carrying the same
// question id as the card just answered.
//
// ⚠️ One AskUserQuestion can produce two answerable cards — a park card
// (`park:<sid8>`) and the hook card — and both carry the question's stable id.
// The operator can answer both before either delivery lands, and the second
// card then reads the closed menu (`pane N shows no open menu`) and reports a
// failure after the twin already delivered the answer (measured 2026-12-23 on
// one park card and one hook card for the same question). Closing the twin when the answer is recorded
// leaves exactly one answerable card for the question and makes a second
// delivery impossible.
//
// ⚠️ No delivery attempt is recorded for the closed twin and no lost-answer
// candidate is counted. Nothing was attempted on it, and an answer it carried
// (if the operator answered both before this close) is the same answer the
// surviving card carries — the ordinary close's held attempt would make the
// twin read as a delivery failure it never had.
func (a *attentionStore) closeDuplicateQuestionCards(
	ctx context.Context,
	tx libkv.Tx,
	answered Item,
	now libtime.DateTime,
) error {
	if answered.QuestionID == "" {
		return nil
	}
	var duplicates []Item
	err := a.openIndex.Map(ctx, tx, func(
		_ context.Context,
		key string,
		item Item,
	) error {
		if key == openIndexMarkerKey {
			return nil
		}
		if item.ItemID == answered.ItemID ||
			item.State != OpenState ||
			item.QuestionID == "" ||
			item.QuestionID != answered.QuestionID {
			return nil
		}
		duplicates = append(duplicates, item)
		return nil
	})
	if err != nil {
		return errors.Wrap(ctx, err, "scan open index for duplicate question cards failed")
	}
	for i := range duplicates {
		duplicate := duplicates[i]
		duplicate.State = ClosedState
		duplicate.ClosedAt = &now
		duplicate.CloseReason = DuplicateDeliveredCloseReason
		if err := a.putItem(ctx, tx, duplicate); err != nil {
			return errors.Wrap(ctx, err, "close duplicate question card failed")
		}
		if err := a.cancelPendingDelivery(ctx, tx, duplicate.ItemID); err != nil {
			return errors.Wrap(ctx, err, "cancel duplicate pending delivery failed")
		}
	}
	return nil
}
