// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file raises the ONE operator notice for a card whose delivery became
// `sent_unrecorded`: the answer was typed into the session, but the controller
// could not confirm whether it was submitted, so the operator is told once
// that the answer may or may not have arrived.

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// SentUnrecordedNoticeDedupPrefix prefixes the per-card notice raised when an
// answer's delivery could not be confirmed (`sent_unrecorded`).
const SentUnrecordedNoticeDedupPrefix = "answer-unrecorded:"

// sentUnrecordedNoticeDedupKey is the dedup key of the notice for one card.
func sentUnrecordedNoticeDedupKey(itemID ItemID) DedupKey {
	return DedupKey(SentUnrecordedNoticeDedupPrefix + itemID.String())
}

// sentUnrecordedNoticePayload renders the notice's one-line message. It never
// carries the answer text.
func sentUnrecordedNoticePayload(sessionID, question string) string {
	return "Answer may not have arrived — session " + shortID(sessionID) + ": " +
		shortNoticeQuestion(question) +
		" — the answer was typed into the session but whether it was submitted could not " +
		"be confirmed; check the session before answering again"
}

// sentUnrecordedNoticeContext names the card and the session, and says the
// notice is raised once for this card. It never carries the answer text.
func sentUnrecordedNoticeContext(sessionID string, itemID ItemID) string {
	return "The answer to item " + itemID.String() + " for session " + sessionID +
		" was typed into the session, but the controller could not confirm whether it was " +
		"submitted (delivery marked sent_unrecorded). The card stays open and the answer is " +
		"not resent; check the session before answering again. One notice per card."
}

// mintSentUnrecordedNotice raises the ONE operator-visible notice for a card
// whose delivery just became `sent_unrecorded`, inside the same transaction as
// the mark.
//
// ⚠️ It is raised once per card: MarkSentUnrecorded only marks a card that is
// not already sent_unrecorded, and a notice carrying the card's dedup key is
// never created twice.
func (a *attentionStore) mintSentUnrecordedNotice(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	now libtime.DateTime,
) error {
	key := sentUnrecordedNoticeDedupKey(item.ItemID)
	existing, err := a.dedupIndex.Get(
		ctx, tx, dedupIndexKeyOf(UndeliveredNoticeProducerID, key),
	)
	if err != nil && !isNotFound(err) {
		return errors.Wrap(ctx, err, "read sent-unrecorded notice failed")
	}
	if existing != nil {
		return nil
	}
	sessionID := itemSessionIDOf(item)
	request := PushRequest{
		ProducerID:      UndeliveredNoticeProducerID,
		ProducerKind:    CronProducerKind,
		ProvenanceClass: ExplicitProvenanceClass,
		LivenessRef:     LivenessRef("owner:" + UndeliveredNoticeProducerID.String()),
		DedupKey:        key,
		InterruptClass:  AckInterruptClass,
		Payload:         Payload(sentUnrecordedNoticePayload(sessionID, item.Payload.String())),
		Context:         ItemContext(sentUnrecordedNoticeContext(sessionID, item.ItemID)),
		AnswerMechanism: AckAnswerMechanism,
		OperatorOnly:    true,
	}
	if err := request.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate sent-unrecorded notice request failed")
	}
	notice, err := a.newItem(
		ctx, request, now, OperatorTarget, RoutingReasonOperatorOnlyRequest, nil,
	)
	if err != nil {
		return errors.Wrap(ctx, err, "create sent-unrecorded notice failed")
	}
	if err := a.putItem(ctx, tx, *notice); err != nil {
		return errors.Wrap(ctx, err, "put sent-unrecorded notice failed")
	}
	glog.V(2).Infof(
		"job=attention-store action=sent_unrecorded_notice item=%s notice=%s",
		item.ItemID,
		notice.ItemID,
	)
	return nil
}
