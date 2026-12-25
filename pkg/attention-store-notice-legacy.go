// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file retires the per-item notices an earlier version raised into the one
// grouped notice.

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// legacyNotice is one per-item notice with the facts read before the write.
type legacyNotice struct {
	noticeID ItemID
	itemID   ItemID
	turnEnd  *libtime.DateTime
}

// PrepareUndeliveredNotices runs the notice's upgrade step, once per process: on
// the first start on a store it records the cutoff, and on every start it retires
// the open per-item notices of an earlier version.
//
// ⚠️ It runs before the reconciler reads the board, so the cutoff is the start
// of this version rather than the first time a held card happens to need it.
func (a *attentionStore) PrepareUndeliveredNotices(ctx context.Context) (bool, error) {
	if a.undeliveredNoticesPrepared.Load() {
		return false, nil
	}
	open, err := a.readOpenItems(ctx)
	if err != nil {
		return false, errors.Wrap(ctx, err, "read open items failed")
	}
	cutoff, err := a.readNoticeCutoff(ctx)
	if err != nil {
		return false, err
	}
	firstStart := cutoff == nil
	if firstStart {
		cutoff = a.snapshotNoticeCutoff(ctx, open)
	}
	legacy, err := a.legacyNotices(ctx, open, cutoff)
	if err != nil {
		return false, err
	}
	defer a.historyPage.invalidate()
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		if firstStart {
			if err := a.addNoticeCutoff(ctx, tx, *cutoff); err != nil {
				return err
			}
		}
		return a.retireLegacyNotices(ctx, tx, legacy, cutoff)
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "prepare undelivered notices failed")
	}
	a.undeliveredNoticesPrepared.Store(true)
	return len(legacy) > 0, nil
}

// legacyNotices picks the open per-item notices and looks up the last recorded
// turn end for each reported card the cutoff recorded.
func (a *attentionStore) legacyNotices(
	ctx context.Context,
	open []storedItem,
	cutoff *noticeCutoff,
) ([]legacyNotice, error) {
	var result []legacyNotice
	for _, stored := range open {
		if !legacyUndeliveredNotice(stored.item) {
			continue
		}
		notice := legacyNotice{
			noticeID: stored.item.ItemID,
			itemID: ItemID(strings.TrimPrefix(
				stored.item.DedupKey.String(), UndeliveredNoticeDedupPrefix,
			)),
		}
		item, err := a.Get(ctx, notice.itemID)
		if err != nil && !errors.Is(err, ErrItemNotFound) {
			return nil, errors.Wrap(ctx, err, "get item of undelivered notice failed")
		}
		if err == nil && cutoff.recordedGone(*item) {
			notice.turnEnd = a.lastTurnEnd(ctx, *item)
		}
		result = append(result, notice)
	}
	return result, nil
}

// retireLegacyNotices closes every per-item notice and puts the answers that are
// still worth reporting on the grouped one.
func (a *attentionStore) retireLegacyNotices(
	ctx context.Context,
	tx libkv.Tx,
	legacy []legacyNotice,
	cutoff *noticeCutoff,
) error {
	now := a.currentDateTimeGetter.Now()
	var members UndeliveredMembers
	for _, entry := range legacy {
		notice, err := a.storedItem(ctx, tx, entry.noticeID.String())
		if err != nil {
			return err
		}
		if notice == nil || notice.State != OpenState {
			continue
		}
		member, err := a.legacyNoticeMember(ctx, tx, entry, cutoff, now)
		if err != nil {
			return err
		}
		if member != nil {
			members = append(members, *member)
		}
		notice.State = ClosedState
		notice.ClosedAt = &now
		notice.CloseReason = NoticeGroupedCloseReason
		if err := a.putItem(ctx, tx, *notice); err != nil {
			return errors.Wrap(ctx, err, "retire per-item undelivered notice failed")
		}
	}
	if len(legacy) > 0 {
		glog.V(2).Infof(
			"job=attention-store action=undelivered_notices_grouped retired=%d members=%d",
			len(legacy), len(members),
		)
	}
	return a.addNoticeMembers(ctx, tx, now, members)
}

// legacyNoticeMember returns the grouped notice's entry for the card a per-item
// notice reported, or nil when there is nothing left to report about it.
func (a *attentionStore) legacyNoticeMember(
	ctx context.Context,
	tx libkv.Tx,
	entry legacyNotice,
	cutoff *noticeCutoff,
	now libtime.DateTime,
) (*UndeliveredMember, error) {
	item, err := a.storedItem(ctx, tx, entry.itemID.String())
	if err != nil {
		return nil, err
	}
	if item == nil || !undeliveredNoticeEligible(*item) {
		return nil, nil
	}
	lost := item.State == ClosedState && item.AnswerDelivery == FailedClosedAnswerDelivery
	if !lost && !heldCard(*item) {
		return nil, nil
	}
	if cutoff.recordedGone(*item) {
		end := usableTurnEnd(*item, entry.turnEnd, now)
		if endedBacklog(*item, end, cutoff.At) {
			return nil, nil
		}
		correctWaitStart(item, end)
	}
	attempt, attemptErr := a.attempts.Get(ctx, tx, item.ItemID.String())
	if attemptErr != nil && !isNotFound(attemptErr) {
		return nil, errors.Wrap(ctx, attemptErr, "get delivery attempt failed")
	}
	refusal := lastRefusalReason(ctx, tx, a, item.ItemID, attempt, attemptErr)
	if lost {
		closedAt := now
		if item.ClosedAt != nil {
			closedAt = *item.ClosedAt
		}
		member := undeliveredMemberOf(
			*item, LostUndeliveredStage, item.CloseReason,
			refusalOfAttemptReason(refusal), closedAt,
		)
		return &member, nil
	}
	member := undeliveredMemberOf(
		*item, KeptUndeliveredStage, QuestionSessionEndedCloseReason,
		refusal, sessionEndedFinalBound(*item),
	)
	return &member, nil
}
