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
	noticeID  ItemID
	itemID    ItemID
	ledgerEnd *libtime.DateTime
}

// PrepareUndeliveredNotices records when this version first ran on the store and
// retires the per-item notices of an earlier version, once per process.
//
// ⚠️ It runs before the reconciler reads the board, so the cutoff is the start
// of this version rather than the first time a held card happens to need it.
func (a *attentionStore) PrepareUndeliveredNotices(ctx context.Context) (bool, error) {
	if a.undeliveredNoticesPrepared.Load() {
		return false, nil
	}
	legacy, err := a.legacyNotices(ctx)
	if err != nil {
		return false, err
	}
	defer a.historyPage.invalidate()
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		cutoff, err := a.ensureNoticeCutoff(ctx, tx)
		if err != nil {
			return err
		}
		return a.retireLegacyNotices(ctx, tx, legacy, cutoff)
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "prepare undelivered notices failed")
	}
	a.undeliveredNoticesPrepared.Store(true)
	return len(legacy) > 0, nil
}

// legacyNotices lists the open per-item notices and looks up when the session of
// each reported card ended.
func (a *attentionStore) legacyNotices(ctx context.Context) ([]legacyNotice, error) {
	open, err := a.readOpenItems(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list per-item undelivered notices failed")
	}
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
		if err == nil {
			notice.ledgerEnd = a.ledgerSessionEnd(ctx, *item)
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
	cutoff libtime.DateTime,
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
	cutoff libtime.DateTime,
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
	end := usableSessionEnd(*item, entry.ledgerEnd, now)
	// Only a wait on a gone session can be backlog; a question that ended while
	// its session was alive is a loss like any other.
	if item.SessionEndedAt != nil && endedBacklog(*item, end, cutoff) {
		return nil, nil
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
	if corrected := correctedSessionEnd(*item, end, cutoff); corrected != nil {
		item.SessionEndedAt = corrected
	}
	member := undeliveredMemberOf(
		*item, KeptUndeliveredStage, QuestionSessionEndedCloseReason,
		refusal, sessionEndedFinalBound(*item),
	)
	return &member, nil
}
