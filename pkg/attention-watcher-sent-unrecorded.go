// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the watcher half of SC2: mapping the carrier's ambiguous
// "delivery uncertain" verdict to `answer_delivery: sent_unrecorded` instead of
// reopening the card as failed. It lives in its own file so the retry branch of
// deliver() stays readable and attention-watcher-job.go stays off its ceiling.

import (
	"context"
	"strings"

	"github.com/golang/glog"
)

// uncertainDeliveryMarker is the phrase the pane carrier uses for an attempt
// that typed and may have submitted but whose outcome it cannot prove. See
// [[Attention Item Schema]] § Delivery attempts → The reopen contract and the
// shared contract with [[A Typed-but-Unsubmitted Board Answer Is Left in the
// Pane's Composer]].
const uncertainDeliveryMarker = "delivery uncertain"

// safeNonDeliveryMarkers are the phrases the carrier appends when it provably
// sent NO keystroke for this answer. A reason carrying one of these is a genuine
// non-delivery — reopenable — even though it also says "delivery uncertain",
// because the uncertainty is about the composer, not about a submitted line.
var safeNonDeliveryMarkers = []string{
	"no keystroke sent",
	"submit not sent",
	"no Enter sent",
	"unsubmitted",
}

// isUncertainDelivery reports whether a retry reason describes an attempt that
// typed (and may have submitted) but whose outcome is unrecorded — the
// ambiguous case that must NOT be reopened as failed.
//
// ⚠️ The carrier reports this in prose, and the safe cases always say so
// explicitly ("no keystroke sent", "submit not sent", "no Enter sent",
// "unsubmitted"). The prose is the contract today; a distinct DeliveryVerdict
// would be sturdier and is the follow-up recorded on the task page. Until then
// this helper is the one place that reads the prose, so a wording change breaks
// exactly one function and one spec.
func isUncertainDelivery(reason string) bool {
	if !strings.Contains(reason, uncertainDeliveryMarker) {
		return false
	}
	for _, safe := range safeNonDeliveryMarkers {
		if strings.Contains(reason, safe) {
			return false
		}
	}
	return true
}

// markSentUnrecorded records the ambiguous delivery on the item so the board
// shows "may have arrived" and nothing resends it before reconciliation.
//
// ⚠️ It does NOT reopen and does NOT settle: an answer that may have reached its
// session is neither a failure nor a success. The compare-and-set on the
// snapshot's answered_at keeps a stale cycle from stamping a fresher answer.
func (j *attentionWatcherJob) markSentUnrecorded(
	ctx context.Context,
	item Item,
	reason string,
) {
	if _, err := j.store.MarkSentUnrecorded(ctx, item.ItemID, item.AnsweredAt); err != nil {
		glog.Warningf(
			"job=attention-watcher action=sent_unrecorded_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return
	}
	glog.V(2).Infof(
		"job=attention-watcher action=sent_unrecorded item=%s reason=%q",
		item.ItemID,
		reason,
	)
}
