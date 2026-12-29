// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the one decision this version's first start takes about the
// held cards it finds on a store: which of them are upgrade BACKLOG — their
// session was gone and their wait already over — and close without a notice. The
// decision is stored and never taken again, so nothing read later can turn an
// answer the operator is waiting on into backlog.

import (
	"context"
	"slices"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// storeMarkerBucketName holds one-time facts about the store itself.
var storeMarkerBucketName = libkv.NewBucketName("attention-store-marker")

// undeliveredNoticeCutoffKey marks when the grouped notice first ran.
const undeliveredNoticeCutoffKey = "undelivered-notice-cutoff"

// noticeCutoff is the record of this version's first start on a store.
type noticeCutoff struct {
	// At is when it first ran.
	At libtime.DateTime `json:"at"`
	// BacklogItems are the held cards whose wait was already over then.
	BacklogItems []ItemID `json:"backlog_items,omitempty"`
}

// backlog reports whether the item is one the first start listed, still holding
// the answer it held then, and whose session has not returned since.
//
// ⚠️ Both guards keep an answer from being lost silently: a card answered again
// after the cutoff, and one whose session returned after it, wait for a session
// that was alive under this version. A nil cutoff (no first start yet) lists
// nothing.
func (c *noticeCutoff) backlog(item Item) bool {
	if c == nil || !slices.Contains(c.BacklogItems, item.ItemID) {
		return false
	}
	if item.AnsweredAt == nil || item.AnsweredAt.After(c.At) {
		return false
	}
	return item.SessionReturnedAt == nil || item.SessionReturnedAt.Before(c.At)
}

// storedNoticeCutoff returns the first-start record, or nil before the first
// start has written it.
func (a *attentionStore) storedNoticeCutoff(
	ctx context.Context,
	tx libkv.Tx,
) (*noticeCutoff, error) {
	cutoff, err := a.noticeCutoffs.Get(ctx, tx, undeliveredNoticeCutoffKey)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, errors.Wrap(ctx, err, "get notice cutoff failed")
	}
	return cutoff, nil
}

// goneCard is a held card whose session was gone at the first start, with what
// the ledger said about the session.
type goneCard struct {
	item Item
	// turnEnd is the last recorded turn end, nil when there is none.
	turnEnd *libtime.DateTime
	// known is false when the ledger could not answer: the lookup failed, or a
	// turn was running.
	known bool
}

// goneHeldCards lists the held cards whose session is positively gone.
//
// ⚠️ It reads the session registry and the ledger, so it runs before the write
// transaction. An unknown liveness answer reads live and lists nothing.
func (a *attentionStore) goneHeldCards(ctx context.Context, open []storedItem) []goneCard {
	var result []goneCard
	for _, stored := range open {
		if !heldCard(stored.item) ||
			!askingSessionGone(ctx, a.sessionLivenessChecker, a.transcriptLineReader, stored.item) {
			continue
		}
		card := goneCard{item: stored.item}
		if a.lastTurnEndLookup != nil {
			end, found, err := a.lastTurnEndLookup.LastTurnEndedAt(
				ctx, itemSessionIDOf(stored.item),
			)
			if err != nil {
				glog.Warningf(
					"job=attention-store action=last_turn_end_lookup_error item=%s error=%v",
					stored.item.ItemID, err,
				)
			}
			card.turnEnd = end
			card.known = err == nil && (end != nil || !found)
		}
		result = append(result, card)
	}
	return result
}

// date decides from proof of age whether the card's wait was already over at the
// cutoff, and returns the wait start to store with it.
//
// ⚠️ Without proof the card is never backlog. The stored `session_ended_at` is no
// proof: an earlier version stamped it at its own first sighting. The proof is
// the last recorded turn end, or, when the session recorded no turn after them,
// the later of the answer and the last return.
func (c goneCard) date(cutoff libtime.DateTime) (*libtime.DateTime, bool) {
	stamp := c.item.SessionEndedAt
	// ⚠️ A card that cannot be dated keeps the wait it is already in. Its stamp is
	// the SessionEnd record's time or the first sighting of the gone session, so
	// the wait is never shorter than HeldAnswerSessionReturnBound from the real
	// end. Starting it over would report the same kept answer a second time.
	if !c.known || (c.turnEnd != nil && c.turnEnd.After(cutoff)) {
		return stamp, false
	}
	lastSeen := *c.item.AnsweredAt
	if returned := c.item.SessionReturnedAt; returned != nil && returned.After(lastSeen) {
		lastSeen = *returned
	}
	if c.turnEnd != nil && c.turnEnd.After(lastSeen) {
		if stamp == nil || c.turnEnd.Before(*stamp) {
			stamp = c.turnEnd
		}
		return stamp, waitOver(c.item, *c.turnEnd, cutoff)
	}
	backlog := waitOver(c.item, lastSeen, cutoff)
	if backlog && stamp == nil {
		// ⚠️ Only a card that waits gets `session_returned_at` when its session is
		// seen again, and that return is what takes it off the backlog.
		stamp = &cutoff
	}
	return stamp, backlog
}

// waitOver reports whether a wait that started at start was over at the cutoff.
func waitOver(item Item, start libtime.DateTime, cutoff libtime.DateTime) bool {
	item.SessionEndedAt = &start
	return cutoff.After(sessionEndedFinalBound(item))
}

// decideNoticeCutoff takes and stores the first start's decision, together with
// the wait starts it corrects.
//
// ⚠️ It runs once per store. A decision taken again on a restart would turn
// answers given since into backlog.
func (a *attentionStore) decideNoticeCutoff(
	ctx context.Context,
	tx libkv.Tx,
	gone []goneCard,
) (*noticeCutoff, error) {
	cutoff := &noticeCutoff{At: a.currentDateTimeGetter.Now()}
	for _, card := range gone {
		item, err := a.storedItem(ctx, tx, card.item.ItemID.String())
		if err != nil {
			return nil, err
		}
		// A card that moved since it was read is not the one the ledger was asked
		// about; it is ordinary.
		if item == nil || !heldCard(*item) ||
			!item.AnsweredAt.EqualPtr(card.item.AnsweredAt) ||
			!item.SessionReturnedAt.EqualPtr(card.item.SessionReturnedAt) {
			continue
		}
		card.item = *item
		start, backlog := card.date(cutoff.At)
		if backlog {
			cutoff.BacklogItems = append(cutoff.BacklogItems, item.ItemID)
		}
		if start.EqualPtr(item.SessionEndedAt) {
			continue
		}
		item.SessionEndedAt = start
		if err := a.putItem(ctx, tx, *item); err != nil {
			return nil, errors.Wrap(ctx, err, "correct wait start failed")
		}
	}
	if err := a.noticeCutoffs.Add(ctx, tx, undeliveredNoticeCutoffKey, *cutoff); err != nil {
		return nil, errors.Wrap(ctx, err, "add notice cutoff failed")
	}
	return cutoff, nil
}
