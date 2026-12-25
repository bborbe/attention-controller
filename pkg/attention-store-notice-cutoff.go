// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds what this version found on a store when it first ran there:
// the instant, and the held cards whose session was already gone. Only those
// cards can be upgrade backlog; see endedBacklog.

import (
	"context"
	"slices"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// storeMarkerBucketName holds one-time facts about the store itself.
var storeMarkerBucketName = libkv.NewBucketName("attention-store-marker")

// undeliveredNoticeCutoffKey marks when the grouped notice first ran.
const undeliveredNoticeCutoffKey = "undelivered-notice-cutoff"

// noticeCutoff is the record of this version's first start on a store.
type noticeCutoff struct {
	// At is when it first ran.
	At libtime.DateTime `json:"at"`
	// GoneItems are the held cards whose session was positively gone then.
	GoneItems []ItemID `json:"gone_items,omitempty"`
}

// recordedGone reports whether the item is a held answer whose session was
// already gone at the first start and has not been back since.
//
// ⚠️ Both guards keep an answer from being lost silently: a card answered again
// after the cutoff, and one whose session returned after it, wait for a session
// that was alive under this version. A nil cutoff (no first start yet) records
// nothing.
func (c *noticeCutoff) recordedGone(item Item) bool {
	if c == nil || !slices.Contains(c.GoneItems, item.ItemID) {
		return false
	}
	if item.AnsweredAt == nil || item.AnsweredAt.After(c.At) {
		return false
	}
	return item.SessionReturnedAt == nil || item.SessionReturnedAt.Before(c.At)
}

// readNoticeCutoff returns the stored first-start record, or nil before the
// first start has written it.
func (a *attentionStore) readNoticeCutoff(ctx context.Context) (*noticeCutoff, error) {
	var cutoff *noticeCutoff
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		stored, err := a.noticeCutoffs.Get(ctx, tx, undeliveredNoticeCutoffKey)
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "get notice cutoff failed")
		}
		cutoff = stored
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read notice cutoff failed")
	}
	return cutoff, nil
}

// snapshotNoticeCutoff builds the first-start record from the open items.
//
// ⚠️ It reads the session registry, so it runs before the write transaction. An
// unknown liveness answer reads live and records nothing.
func (a *attentionStore) snapshotNoticeCutoff(
	ctx context.Context,
	open []storedItem,
) *noticeCutoff {
	var gone []ItemID
	for _, stored := range open {
		if heldCard(stored.item) &&
			askingSessionGone(ctx, a.sessionLivenessChecker, stored.item) {
			gone = append(gone, stored.item.ItemID)
		}
	}
	return &noticeCutoff{At: a.currentDateTimeGetter.Now(), GoneItems: gone}
}

// addNoticeCutoff writes the first-start record and starts the wait of every
// recorded card that is old enough to be backlog and has none.
//
// ⚠️ Only PrepareUndeliveredNotices calls it, once per store. A record that moved
// on a restart would turn answers given since into backlog.
//
// ⚠️ The wait start is what makes a return visible: only a card that waits gets
// `session_returned_at` when its session is seen again.
func (a *attentionStore) addNoticeCutoff(
	ctx context.Context,
	tx libkv.Tx,
	cutoff noticeCutoff,
) error {
	if err := a.noticeCutoffs.Add(ctx, tx, undeliveredNoticeCutoffKey, cutoff); err != nil {
		return errors.Wrap(ctx, err, "add notice cutoff failed")
	}
	for _, itemID := range cutoff.GoneItems {
		item, err := a.storedItem(ctx, tx, itemID.String())
		if err != nil {
			return err
		}
		if item == nil || !heldCard(*item) || item.SessionEndedAt != nil ||
			!endedBacklog(*item, nil, cutoff.At) {
			continue
		}
		item.SessionEndedAt = &cutoff.At
		if err := a.putEndedWait(ctx, tx, item); err != nil {
			return err
		}
	}
	return nil
}
