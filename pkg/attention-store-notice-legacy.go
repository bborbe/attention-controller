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
)

// PrepareUndeliveredNotices runs the notice's upgrade step, once per process: on
// the first start on a store it decides the backlog, and on every start it retires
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
	var cutoff *noticeCutoff
	if err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		var err error
		cutoff, err = a.storedNoticeCutoff(ctx, tx)
		return err
	}); err != nil {
		return false, errors.Wrap(ctx, err, "read notice cutoff failed")
	}
	var gone []goneCard
	if cutoff == nil {
		gone = a.goneHeldCards(ctx, open)
	}
	retired := 0
	defer a.historyPage.invalidate()
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		if cutoff == nil {
			var err error
			if cutoff, err = a.decideNoticeCutoff(ctx, tx, gone); err != nil {
				return err
			}
		}
		var err error
		retired, err = a.retireLegacyNotices(ctx, tx, open, cutoff)
		return err
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "prepare undelivered notices failed")
	}
	a.undeliveredNoticesPrepared.Store(true)
	return retired > 0, nil
}

// retireLegacyNotices closes every open per-item notice, puts the answers that
// are still worth reporting on the grouped one, and returns how many it closed.
func (a *attentionStore) retireLegacyNotices(
	ctx context.Context,
	tx libkv.Tx,
	open []storedItem,
	cutoff *noticeCutoff,
) (int, error) {
	now := a.currentDateTimeGetter.Now()
	retired := 0
	var members UndeliveredMembers
	for _, stored := range open {
		if !legacyUndeliveredNotice(stored.item) {
			continue
		}
		notice, err := a.storedItem(ctx, tx, stored.key)
		if err != nil {
			return 0, err
		}
		if notice == nil || notice.State != OpenState {
			continue
		}
		member, err := a.legacyNoticeMember(ctx, tx, *notice, cutoff, now)
		if err != nil {
			return 0, err
		}
		if member != nil {
			members = append(members, *member)
		}
		if err := a.closeNoticeGroup(ctx, tx, notice, now, NoticeGroupedCloseReason); err != nil {
			return 0, err
		}
		retired++
	}
	return retired, a.addNoticeMembers(ctx, tx, now, members)
}

// legacyNoticeMember returns the grouped notice's entry for the card a per-item
// notice reported, or nil when there is nothing left to report about it.
func (a *attentionStore) legacyNoticeMember(
	ctx context.Context,
	tx libkv.Tx,
	notice Item,
	cutoff *noticeCutoff,
	now libtime.DateTime,
) (*UndeliveredMember, error) {
	// The operator already took this one off their board. A later loss of its
	// card is news and joins on its own.
	if noticeSetAside(notice) {
		return nil, nil
	}
	item, err := a.storedItem(ctx, tx, strings.TrimPrefix(
		notice.DedupKey.String(), UndeliveredNoticeDedupPrefix,
	))
	if err != nil {
		return nil, err
	}
	if item == nil || !undeliveredNoticeEligible(*item) || cutoff.backlog(*item) {
		return nil, nil
	}
	lost := item.State == ClosedState && item.AnswerDelivery == FailedClosedAnswerDelivery
	if !lost && !heldCard(*item) {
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
	member := undeliveredMemberOf(
		*item, KeptUndeliveredStage, QuestionSessionEndedCloseReason,
		refusal, sessionEndedFinalBound(*item),
	)
	return &member, nil
}
