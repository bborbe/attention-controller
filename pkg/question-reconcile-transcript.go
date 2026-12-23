// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/golang/glog"
)

// reconcileTranscriptEnded closes an open question card whose question is
// provably over by the transcript evidence: the session's transcript holds a
// tool_result for the card's AskUserQuestion call, or the session is
// positively gone. It runs before the grace guard because the result belongs
// to the same tool_use_id the card names — it cannot predate the card — so no
// record lag exists to wait out.
//
// A held card (answered, not yet delivered) is closed as failed_closed with
// its answer preserved; a delivered card is left untouched by
// CloseUndeliveredQuestionEnded. An open card with no answer is closed with
// the reason the evidence names.
func (j *questionReconcileJob) reconcileTranscriptEnded(
	ctx context.Context,
	item Item,
) (bool, bool) {
	reason, ended := j.questionEnded.QuestionEnded(ctx, item)
	if !ended {
		return false, false
	}
	if heldCard(item) {
		closedItem, err := j.store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, reason, item.AnsweredAt,
		)
		if err != nil {
			glog.Errorf(
				"job=%s action=close_undelivered_error item=%s reason=%s evidence=transcript error=%v",
				questionReconcileJobName,
				item.ItemID,
				reason,
				err,
			)
			return true, false
		}
		if closedItem == nil || closedItem.State != ClosedState {
			glog.V(2).Infof(
				"job=%s action=close_undelivered_skip item=%s reason=%s evidence=transcript",
				questionReconcileJobName,
				item.ItemID,
				reason,
			)
			return true, false
		}
		glog.V(2).Infof(
			"job=%s action=close_undelivered item=%s reason=%s evidence=transcript",
			questionReconcileJobName,
			item.ItemID,
			reason,
		)
		return true, true
	}
	closedItem, err := j.store.CloseWithReason(ctx, item.ItemID, reason)
	if err != nil {
		glog.Errorf(
			"job=%s action=close_error item=%s reason=%s evidence=transcript error=%v",
			questionReconcileJobName,
			item.ItemID,
			reason,
			err,
		)
		return true, false
	}
	if closedItem == nil || closedItem.State != ClosedState {
		glog.V(2).Infof(
			"job=%s action=close_skip item=%s reason=%s evidence=transcript",
			questionReconcileJobName,
			item.ItemID,
			reason,
		)
		return true, false
	}
	glog.V(2).Infof(
		"job=%s action=close item=%s reason=%s evidence=transcript",
		questionReconcileJobName,
		item.ItemID,
		reason,
	)
	return true, true
}
