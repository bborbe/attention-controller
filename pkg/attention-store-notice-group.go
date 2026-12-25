// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the ONE undelivered-answer notice: a grouped ack card whose
// members are the answers that did not reach their sessions. Every membership
// change runs in the transaction that changes the member's card, so the notice
// and the cards never disagree.

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// groupedUndeliveredNotice reports whether the item is the grouped notice.
func groupedUndeliveredNotice(item Item) bool {
	return item.ProducerID == UndeliveredNoticeProducerID &&
		item.DedupKey == UndeliveredNoticeGroupDedupKey
}

// legacyUndeliveredNotice reports whether the item is an open per-item notice
// raised before the notice was grouped.
func legacyUndeliveredNotice(item Item) bool {
	return item.State == OpenState && item.ProducerID == UndeliveredNoticeProducerID &&
		!groupedUndeliveredNotice(item) &&
		strings.HasPrefix(item.DedupKey.String(), UndeliveredNoticeDedupPrefix)
}

// openNoticeGroup returns the open grouped notice, or nil when there is none.
func (a *attentionStore) openNoticeGroup(ctx context.Context, tx libkv.Tx) (*Item, error) {
	group, err := a.dedupIndex.Get(
		ctx, tx, dedupIndexKeyOf(UndeliveredNoticeProducerID, UndeliveredNoticeGroupDedupKey),
	)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, errors.Wrap(ctx, err, "get undelivered notice failed")
	}
	if group == nil || group.State != OpenState {
		return nil, nil
	}
	return group, nil
}

// noticeSetAside reports whether the operator took the notice off their board
// without acknowledging it.
func noticeSetAside(group Item) bool {
	return group.FlaggedAt != nil || group.HiddenAt != nil
}

// unreportedMembers returns the members that tell the operator something the
// notice does not say yet: a card it does not hold, or a kept answer now lost.
func unreportedMembers(reported, members UndeliveredMembers) UndeliveredMembers {
	var result UndeliveredMembers
	for _, member := range members {
		index := reported.Index(member.ItemID)
		if index < 0 || (reported[index].Stage == KeptUndeliveredStage &&
			member.Stage == LostUndeliveredStage) {
			result = append(result, member)
		}
	}
	return result
}

// addNoticeMembers adds the members to the open grouped notice, or moves the
// ones it already holds to their new stage. It creates the notice when none is
// open.
//
// ⚠️ A flagged or hidden notice is not on the operator's board, so news added to
// it would never be seen. It is closed like an acknowledged one, keeping its
// flag, and the news goes to a new notice.
func (a *attentionStore) addNoticeMembers(
	ctx context.Context,
	tx libkv.Tx,
	now libtime.DateTime,
	members UndeliveredMembers,
) error {
	if len(members) == 0 {
		return nil
	}
	if err := a.ensureDedupIndex(ctx, tx); err != nil {
		return err
	}
	group, err := a.openNoticeGroup(ctx, tx)
	if err != nil {
		return err
	}
	if group != nil && noticeSetAside(*group) {
		if unreported := unreportedMembers(
			group.UndeliveredMembers, members,
		); len(unreported) > 0 {
			if err := a.closeNoticeGroup(ctx, tx, group, now, NoticeGroupedCloseReason); err != nil {
				return err
			}
			group, members = nil, unreported
		}
	}
	if group == nil {
		return a.createNoticeGroup(ctx, tx, now, members)
	}
	merged := group.UndeliveredMembers
	for _, member := range members {
		merged = merged.With(member)
	}
	return a.putNoticeGroup(ctx, tx, group, merged)
}

// createNoticeGroup writes a new grouped notice. It is the controller's own
// report to the operator, so it is attributed to no asking session.
func (a *attentionStore) createNoticeGroup(
	ctx context.Context,
	tx libkv.Tx,
	now libtime.DateTime,
	members UndeliveredMembers,
) error {
	request := PushRequest{
		ProducerID:      UndeliveredNoticeProducerID,
		ProducerKind:    CronProducerKind,
		ProvenanceClass: ExplicitProvenanceClass,
		LivenessRef:     LivenessRef("owner:" + UndeliveredNoticeProducerID.String()),
		DedupKey:        UndeliveredNoticeGroupDedupKey,
		InterruptClass:  AckInterruptClass,
		Payload:         undeliveredGroupPayload(members),
		Context:         undeliveredGroupContext(members),
		AnswerMechanism: AckAnswerMechanism,
		OperatorOnly:    true,
	}
	if err := request.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate undelivered notice request failed")
	}
	group, err := a.newItem(
		ctx, request, now, OperatorTarget, RoutingReasonOperatorOnlyRequest, nil,
	)
	if err != nil {
		return errors.Wrap(ctx, err, "create undelivered notice failed")
	}
	return a.putNoticeGroup(ctx, tx, group, members)
}

// putNoticeGroup stores the notice with the given members and the text they
// render to.
func (a *attentionStore) putNoticeGroup(
	ctx context.Context,
	tx libkv.Tx,
	group *Item,
	members UndeliveredMembers,
) error {
	group.UndeliveredMembers = members
	group.Payload = undeliveredGroupPayload(members)
	group.Context = undeliveredGroupContext(members)
	if err := a.putItem(ctx, tx, *group); err != nil {
		return errors.Wrap(ctx, err, "put undelivered notice failed")
	}
	glog.V(2).Infof(
		"job=attention-store action=undelivered_notice notice=%s kept=%d lost=%d",
		group.ItemID,
		members.Count(KeptUndeliveredStage),
		members.Count(LostUndeliveredStage),
	)
	return nil
}

// removeNoticeMember takes one card off the open grouped notice; the last member
// leaving closes the notice with reason. A card the notice does not hold is a
// no-op.
func (a *attentionStore) removeNoticeMember(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	now libtime.DateTime,
	reason CloseReason,
) error {
	group, err := a.openNoticeGroup(ctx, tx)
	if err != nil {
		return err
	}
	if group == nil || group.UndeliveredMembers.Index(itemID) < 0 {
		return nil
	}
	members := group.UndeliveredMembers.Without(itemID)
	if len(members) > 0 {
		return a.putNoticeGroup(ctx, tx, group, members)
	}
	group.UndeliveredMembers = nil
	return a.closeNoticeGroup(ctx, tx, group, now, reason)
}

// closeNoticeGroup closes an undelivered-answer notice.
func (a *attentionStore) closeNoticeGroup(
	ctx context.Context,
	tx libkv.Tx,
	group *Item,
	now libtime.DateTime,
	reason CloseReason,
) error {
	group.State = ClosedState
	group.ClosedAt = &now
	group.CloseReason = reason
	if err := a.putItem(ctx, tx, *group); err != nil {
		return errors.Wrap(ctx, err, "close undelivered notice failed")
	}
	glog.V(2).Infof(
		"job=attention-store action=undelivered_notice_closed notice=%s reason=%s",
		group.ItemID, reason,
	)
	return nil
}

// moveNoticeMemberToLost records on the grouped notice that a card closed
// without its answer arriving.
//
// ⚠️ An ineligible card is no news, but one the open notice already holds is
// still updated in place: a card hidden during its wait must not leave "your
// answer is kept" standing.
func (a *attentionStore) moveNoticeMemberToLost(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	reason CloseReason,
	lastRefusal string,
	now libtime.DateTime,
) error {
	member := undeliveredMemberOf(*item, LostUndeliveredStage, reason, lastRefusal, now)
	if undeliveredNoticeEligible(*item) {
		return a.addNoticeMembers(ctx, tx, now, UndeliveredMembers{member})
	}
	group, err := a.openNoticeGroup(ctx, tx)
	if err != nil {
		return err
	}
	if group == nil || group.UndeliveredMembers.Index(item.ItemID) < 0 {
		return nil
	}
	return a.putNoticeGroup(ctx, tx, group, group.UndeliveredMembers.With(member))
}
