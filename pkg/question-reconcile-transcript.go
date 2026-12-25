// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/golang/glog"
)

// reconcileSessionEndedHeld applies the session-ended wait to one held card:
// the card stays open and deliverable, the kept-answer notice is raised past
// HeldAnswerNoticeDelay, and the card closes `failed_closed` at the final bound.
// It reports whether the card was a candidate and whether it actually closed.
func (j *questionReconcileJob) reconcileSessionEndedHeld(
	ctx context.Context,
	item Item,
	reason CloseReason,
) (bool, bool) {
	updated, err := j.store.ReconcileSessionEndedHeld(
		ctx, item.ItemID, reason, item.AnsweredAt,
	)
	if err != nil {
		glog.Errorf(
			"job=%s action=reconcile_session_ended_error item=%s reason=%s error=%v",
			questionReconcileJobName,
			item.ItemID,
			reason,
			err,
		)
		return true, false
	}
	if updated != nil && updated.State == ClosedState {
		glog.V(2).Infof(
			"job=%s action=close_undelivered item=%s reason=%s evidence=session_ended bound=final",
			questionReconcileJobName,
			item.ItemID,
			reason,
		)
		return true, true
	}
	return true, false
}

// reconcileTranscriptPointer runs the pointer-ready branch of the transcript
// arm: a moved-on record falls through to reconcile() so it closes with
// MovedOnCloseReason (never as question_closed from the 2 h fallback), every
// other pointer-ready held card runs the 2 h pointer fallback.
func (j *questionReconcileJob) reconcileTranscriptPointer(
	ctx context.Context,
	item Item,
) (bool, bool) {
	if j.recordSaysMovedOn(ctx, item) {
		return false, false
	}
	return j.reconcilePointerFallback(ctx, item)
}

// reconcileTranscriptEnded closes an open question card whose question is
// provably over by the transcript evidence: the session's transcript holds a
// tool_result for the card's AskUserQuestion call, or the session is
// positively gone. It runs before the grace guard because the result belongs
// to the same tool_use_id the card names — it cannot predate the card — so no
// record lag exists to wait out.
//
// A held card (answered, not yet delivered) whose question ended is closed as
// failed_closed with its answer preserved; a delivered card is left untouched
// by CloseUndeliveredQuestionEnded. A held card whose SESSION is gone is kept
// open and deliverable until the final bound (see reconcileSessionEndedHeld).
// An open card with no answer is closed with the reason the evidence names.
func (j *questionReconcileJob) reconcileTranscriptEnded(
	ctx context.Context,
	item Item,
) (bool, bool) {
	reason, ended := j.questionEnded.QuestionEnded(ctx, item)
	if !ended {
		return false, false
	}
	if heldCard(item) && reason == QuestionSessionEndedCloseReason {
		// ⚠️ The session ENDING is not the question being answered: a session
		// can be started again and its SessionStart drain takes the open answer
		// once. So the held card stays open with its answer while the session
		// is gone, the operator is told at HeldAnswerNoticeDelay that the answer
		// is still kept, and the card closes `failed_closed` only at the final
		// bound (see ReconcileSessionEndedHeld).
		return j.reconcileSessionEndedHeld(ctx, item, reason)
	}
	if heldCard(item) {
		// ⚠️ A pointer-ready held answer is delivered by the Stop-hook pointer at
		// the turn boundary — the transcript evidence that the question ended IS
		// that boundary — so it stays open here instead of closing failed_closed.
		// The 2 h pointer fallback closes it when no hook ever claims it.
		if PointerReady(item) {
			return j.reconcileTranscriptPointer(ctx, item)
		}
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
