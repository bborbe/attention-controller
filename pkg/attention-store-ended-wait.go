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

// askingSessionGone reports whether the item's asking session is PROVABLY
// gone, by the same rule as the question-ended check (sessionGone): a live
// newest session on a clear continuation chain is not gone, an unclear chain is
// not provable and not gone, a dead session with no continuation is gone.
func askingSessionGone(
	ctx context.Context,
	liveness SessionLivenessChecker,
	transcripts TranscriptReader,
	item Item,
) bool {
	return sessionGone(ctx, liveness, transcripts, itemSessionIDOf(item))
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
	if wait.cutoff.backlog(*item) {
		return a.closeEndedQuietly(ctx, tx, item, wait, "upgrade_backlog")
	}
	if item.SessionEndedAt == nil {
		item.SessionEndedAt = &wait.now
		item.KeptAnswerNoticeAt = nil
		if err := a.putItem(ctx, tx, *item); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		return nil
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
