// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the decisions one reconciler pass takes for a HELD card whose
// session is gone: where the wait starts, which cards never get a notice, and
// which ones an upgrade closes quietly. The wait's bounds live in
// attention-store-session-ended.go.

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// endedWait is what one pass knows about a held card whose session is gone.
type endedWait struct {
	reason      CloseReason
	lastRefusal string
	// cutoff is this version's first start on the store, nil before it.
	cutoff *noticeCutoff
	// turnEnd is the session's last recorded turn end, nil when unknown. Only a
	// card recorded at the cutoff uses it.
	turnEnd *libtime.DateTime
	now     libtime.DateTime
}

// permissionPromptCard reports whether the card stands for a permission prompt.
//
// ⚠️ An AskUserQuestion park is published through the permission mechanism too,
// and it is a question: its ask tool or its publish prefix says so. The prompt's
// own text (`Bash: …`) is never what decides.
func permissionPromptCard(item Item) bool {
	return item.AnswerMechanism == PermissionAnswerMechanism &&
		item.AskTool != AskUserQuestionTool &&
		!strings.HasPrefix(item.Payload.String(), questionCardPayloadPrefix)
}

// askingSessionGone reports whether the item's asking session is POSITIVELY
// gone. Unknown (no checker, no session id, an unreadable registry, which reads
// live) is false.
func askingSessionGone(ctx context.Context, liveness SessionLivenessChecker, item Item) bool {
	sessionID := itemSessionIDOf(item)
	return liveness != nil && sessionID != "" && !liveness.IsLive(ctx, sessionID)
}

// lastTurnEnd looks up when the last recorded turn of the card's session ended.
//
// ⚠️ It opens its own read transaction, so it must run outside the store's
// write transaction. A failed lookup is an unknown end, never a failed pass.
func (a *attentionStore) lastTurnEnd(ctx context.Context, item Item) *libtime.DateTime {
	if a.lastTurnEndLookup == nil {
		return nil
	}
	sessionID := itemSessionIDOf(item)
	if sessionID == "" {
		return nil
	}
	end, err := a.lastTurnEndLookup.LastTurnEndedAt(ctx, sessionID)
	if err != nil {
		glog.Warningf(
			"job=attention-store action=last_turn_end_lookup_error item=%s error=%v",
			item.ItemID, err,
		)
		return nil
	}
	return end
}

// usableTurnEnd returns the last recorded turn end when it can date the wait of
// THIS answer, else nil: a turn that ended before the answer was given says
// nothing about how long the session lived after it.
func usableTurnEnd(
	item Item,
	turnEnd *libtime.DateTime,
	now libtime.DateTime,
) *libtime.DateTime {
	if turnEnd == nil || item.AnsweredAt == nil ||
		turnEnd.After(now) || !turnEnd.After(*item.AnsweredAt) {
		return nil
	}
	if item.SessionReturnedAt != nil && !turnEnd.After(*item.SessionReturnedAt) {
		return nil
	}
	return turnEnd
}

// endedBacklog reports whether a card recorded at the cutoff had its whole wait
// behind it by then.
//
// ⚠️ Its stored `session_ended_at` is not used: an earlier version stamped that
// at its own first sighting. The wait counts from the last recorded turn end,
// or from the answer when there is none.
func endedBacklog(item Item, turnEnd *libtime.DateTime, cutoff libtime.DateTime) bool {
	item.SessionEndedAt = turnEnd
	if turnEnd == nil {
		item.SessionEndedAt = item.AnsweredAt
	}
	return cutoff.After(sessionEndedFinalBound(item))
}

// correctWaitStart moves the wait start of a card recorded at the cutoff back to
// the last recorded turn end, and reports whether it changed.
func correctWaitStart(item *Item, turnEnd *libtime.DateTime) bool {
	if turnEnd == nil || item.SessionEndedAt == nil || !turnEnd.Before(*item.SessionEndedAt) {
		return false
	}
	item.SessionEndedAt = turnEnd
	return true
}

// advanceEndedWait moves one held card of a gone session along its wait: close
// quietly, start the wait, tell the operator, or close at the final bound.
func (a *attentionStore) advanceEndedWait(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	wait endedWait,
) error {
	// ⚠️ A permission prompt dies with the process that asked, so there is
	// nothing to wait for and nothing the operator could still do.
	if permissionPromptCard(*item) {
		return a.closeEndedQuietly(ctx, tx, item, wait, "permission_prompt")
	}
	if item.SessionEndedAt == nil {
		item.SessionEndedAt = &wait.now
		item.KeptAnswerNoticeAt = nil
		return a.putEndedWait(ctx, tx, item)
	}
	if wait.cutoff.recordedGone(*item) {
		closed, err := a.dateRecordedCard(ctx, tx, item, wait)
		if err != nil || closed {
			return err
		}
	}
	if !wait.now.Before(sessionEndedFinalBound(*item)) {
		return a.applyQuestionEndedClose(
			ctx, tx, item, wait.reason, QuestionEndedCarrier, wait.lastRefusal,
		)
	}
	if !wait.now.Before(item.SessionEndedAt.Add(libtime.Duration(HeldAnswerNoticeDelay))) {
		return a.raiseKeptAnswerNotice(ctx, tx, item, wait)
	}
	return nil
}

// dateRecordedCard applies the upgrade rules to a card recorded at the cutoff:
// it closes a backlog card quietly, reporting true, and otherwise corrects the
// start of the wait.
func (a *attentionStore) dateRecordedCard(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	wait endedWait,
) (bool, error) {
	turnEnd := usableTurnEnd(*item, wait.turnEnd, wait.now)
	if endedBacklog(*item, turnEnd, wait.cutoff.At) {
		return true, a.closeEndedQuietly(ctx, tx, item, wait, "upgrade_backlog")
	}
	if !correctWaitStart(item, turnEnd) {
		return false, nil
	}
	return false, a.putEndedWait(ctx, tx, item)
}

// putEndedWait stores a changed wait start.
func (a *attentionStore) putEndedWait(ctx context.Context, tx libkv.Tx, item *Item) error {
	if err := a.putItem(ctx, tx, *item); err != nil {
		return errors.Wrap(ctx, err, "update item failed")
	}
	return nil
}

// closeEndedQuietly closes the card `failed_closed` without telling the
// operator. The loss is still counted and recorded on the delivery trail.
func (a *attentionStore) closeEndedQuietly(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	wait endedWait,
	why string,
) error {
	if err := a.closeQuestionEndedItem(
		ctx, tx, item, wait.reason, wait.now, QuestionEndedCarrier, wait.lastRefusal,
	); err != nil {
		return err
	}
	glog.V(2).Infof(
		"job=attention-store action=close_held_without_notice item=%s reason=%s",
		item.ItemID, why,
	)
	return a.removeNoticeMember(ctx, tx, item.ItemID, wait.now, wait.reason)
}

// raiseKeptAnswerNotice puts a held answer whose session has not come back
// within HeldAnswerNoticeDelay on the grouped notice, leaving the card OPEN and
// the answer deliverable.
func (a *attentionStore) raiseKeptAnswerNotice(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	wait endedWait,
) error {
	// ⚠️ The notice is an ack card: once the operator acknowledges it no open
	// notice remembers this card, so the item's own kept-notice time is what
	// keeps this wait from raising it again on every pass. One kept stage per
	// wait; cleared with session_ended_at so a second end may raise a new one.
	if item.KeptAnswerNoticeAt != nil || !undeliveredNoticeEligible(*item) {
		return nil
	}
	if err := a.addNoticeMembers(ctx, tx, wait.now, UndeliveredMembers{undeliveredMemberOf(
		*item, KeptUndeliveredStage, wait.reason, wait.lastRefusal, sessionEndedFinalBound(*item),
	)}); err != nil {
		return err
	}
	item.KeptAnswerNoticeAt = &wait.now
	if err := a.putItem(ctx, tx, *item); err != nil {
		return errors.Wrap(ctx, err, "record kept-answer notice time failed")
	}
	glog.V(2).Infof(
		"job=attention-watcher action=kept_answer_notice item=%s", item.ItemID,
	)
	return nil
}
