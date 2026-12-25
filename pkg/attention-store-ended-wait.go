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
	// ledgerEnd is the session's recorded end, nil when unknown.
	ledgerEnd *libtime.DateTime
	// cutoff is when this version first ran on the store.
	cutoff libtime.DateTime
	now    libtime.DateTime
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

// ledgerSessionEnd looks up when the card's session really ended.
//
// ⚠️ It opens its own read transaction, so it must run outside the store's
// write transaction. A failed lookup is an unknown end, never a failed pass.
func (a *attentionStore) ledgerSessionEnd(ctx context.Context, item Item) *libtime.DateTime {
	if a.sessionEndLookup == nil {
		return nil
	}
	sessionID := itemSessionIDOf(item)
	if sessionID == "" {
		return nil
	}
	end, err := a.sessionEndLookup.SessionEndedAt(ctx, sessionID)
	if err != nil {
		glog.Warningf(
			"job=attention-store action=session_end_lookup_error item=%s error=%v",
			item.ItemID, err,
		)
		return nil
	}
	return end
}

// usableSessionEnd returns the ledger end when it can be the end THIS answer
// waits on, else nil.
//
// ⚠️ An end before the answer, or not later than the last known return, belongs
// to an earlier run of the session: it was alive again afterwards.
func usableSessionEnd(
	item Item,
	ledgerEnd *libtime.DateTime,
	now libtime.DateTime,
) *libtime.DateTime {
	if ledgerEnd == nil || item.AnsweredAt == nil ||
		ledgerEnd.After(now) || !ledgerEnd.After(*item.AnsweredAt) {
		return nil
	}
	if item.SessionReturnedAt != nil && !ledgerEnd.After(*item.SessionReturnedAt) {
		return nil
	}
	return ledgerEnd
}

// endedBacklog reports whether the card was held before this version first ran
// and its wait was already over by then.
//
// ⚠️ The stored `session_ended_at` is not trusted here: an earlier version
// stamped it at its first sighting, which for a backlog is its own start. With
// no recorded end the wait counts from the answer — unless the item shows the
// session was around after the cutoff.
func endedBacklog(item Item, ledgerEnd *libtime.DateTime, cutoff libtime.DateTime) bool {
	if item.AnsweredAt == nil || item.AnsweredAt.After(cutoff) {
		return false
	}
	start := ledgerEnd
	if start == nil {
		if afterCutoff(item.SessionEndedAt, cutoff) || afterCutoff(item.SessionReturnedAt, cutoff) {
			return false
		}
		start = item.AnsweredAt
	}
	item.SessionEndedAt = start
	return cutoff.After(sessionEndedFinalBound(item))
}

func afterCutoff(at *libtime.DateTime, cutoff libtime.DateTime) bool {
	return at != nil && at.After(cutoff)
}

// correctedSessionEnd returns the real end a pre-upgrade stamp has to be
// replaced with, or nil when the stored wait start stands.
func correctedSessionEnd(
	item Item,
	ledgerEnd *libtime.DateTime,
	cutoff libtime.DateTime,
) *libtime.DateTime {
	if ledgerEnd == nil || item.SessionEndedAt == nil ||
		item.SessionEndedAt.After(cutoff) || !ledgerEnd.Before(*item.SessionEndedAt) {
		return nil
	}
	return ledgerEnd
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
	end := usableSessionEnd(*item, wait.ledgerEnd, wait.now)
	if endedBacklog(*item, end, wait.cutoff) {
		return a.closeEndedQuietly(ctx, tx, item, wait, "upgrade_backlog")
	}
	if item.SessionEndedAt == nil {
		item.SessionEndedAt = &wait.now
		if end != nil {
			item.SessionEndedAt = end
		}
		item.KeptAnswerNoticeAt = nil
		return a.putEndedWait(ctx, tx, item)
	}
	if corrected := correctedSessionEnd(*item, end, wait.cutoff); corrected != nil {
		item.SessionEndedAt = corrected
		if err := a.putEndedWait(ctx, tx, item); err != nil {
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
