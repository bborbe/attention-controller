// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the controller half of the Stop-hook pointer route: the
// `pointer_ready` capability flag a held answer carries, and the delivery arm's
// skip for an answer the pointer route has already claimed or consumed.
//
// The Stop hook (bborbe/claude-supervisor `claude-wrapper answer-pointer`) runs
// at the turn boundary and only points at an item whose JSON carries
// `pointer_ready: true`. An old controller leaves it absent, so the hook stays
// inert until this half is live — the install-order guard.

import (
	"context"

	"github.com/golang/glog"
)

// PointerReady reports whether the Stop-hook pointer route may deliver this
// item's answer: a held answer (open, answered, with an answer generation id)
// that is not owned by another route.
//
// ⚠️ Permission cards are released by their own hook, command-approval cards are
// consumed by the approve-run helper, approved compact cards are executed by the
// compact trio, hidden answers carry nothing to read, a headless worker has no
// Stop hook, and a `sent_unrecorded` answer may already be in the session — all
// excluded here (the hook re-checks the first four in its own pointable()).
func PointerReady(item Item) bool {
	if item.State != OpenState || item.AnsweredAt == nil || item.AnswerID == "" {
		return false
	}
	// ⚠️ A `sent_unrecorded` answer may already be inside the session: the pane
	// arm never resends it, and the pointer route must not advertise it either —
	// the session may already hold the answer and a second pointer would deliver
	// it twice.
	if item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return false
	}
	if item.AnswerMechanism == PermissionAnswerMechanism {
		return false
	}
	if IsCommandApprovalCard(item) {
		return false
	}
	// ⚠️ An approved compact card's answer is the compact trio's to execute as a
	// command sequence, not prose for the pointer route to advertise — the same
	// exclusion the pane arm's deliverable() applies.
	if compactTrioOwns(item) {
		return false
	}
	if item.WorkerMode == HeadlessWorkerMode {
		return false
	}
	if item.Answer != nil && item.Answer.Kind == HiddenAnswerKind {
		return false
	}
	return true
}

// MarkPointerReady sets the capability flag on every item of a read response.
// It returns the same slice for chaining.
func MarkPointerReady(items Items) Items {
	for i := range items {
		items[i].PointerReady = PointerReady(items[i])
	}
	return items
}

// answerClaimReader is the optional store read the delivery arm needs to see a
// live answer claim. The store implements it; a fake that does not leaves the
// claim check off (the consumption receipt check still runs).
type answerClaimReader interface {
	AnswerClaimFor(ctx context.Context, itemID ItemID) (*AnswerClaim, error)
}

// pointerRouteOwns reports whether the Stop-hook pointer route has already
// claimed or consumed this item's current answer generation, so the pane/dtach
// arm must not type it as well (at most once across routes).
//
// ⚠️ A failed read answers TRUE (owned): the arm skips one cycle rather than
// type an answer the pointer route may already have delivered.
func (j *attentionWatcherJob) pointerRouteOwns(ctx context.Context, item Item) bool {
	if item.AnswerID == "" {
		return false
	}
	receipt, err := j.store.AnswerConsumptionFor(ctx, item.ItemID)
	if err != nil {
		glog.V(2).Infof(
			"job=attention-watcher action=answer_consumption_read_error item=%s error=%v",
			item.ItemID, err,
		)
		return true
	}
	if receipt != nil && receipt.AnswerID == item.AnswerID {
		return true
	}
	reader, ok := j.store.(answerClaimReader)
	if !ok {
		return false
	}
	claim, err := reader.AnswerClaimFor(ctx, item.ItemID)
	if err != nil {
		glog.V(2).Infof(
			"job=attention-watcher action=answer_claim_read_error item=%s error=%v",
			item.ItemID, err,
		)
		return true
	}
	if claim == nil || claim.AnswerID != item.AnswerID {
		return false
	}
	return claim.Live(j.currentDateTimeGetter.Now())
}
