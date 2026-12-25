// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the instant this version first ran on a store. Held cards
// answered before it are the backlog an upgrade finds; see endedBacklog.

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// storeMarkerBucketName holds one-time facts about the store itself.
var storeMarkerBucketName = libkv.NewBucketName("attention-store-marker")

// undeliveredNoticeCutoffKey marks when the grouped notice first ran.
const undeliveredNoticeCutoffKey = "undelivered-notice-cutoff"

// storeMarker is one one-time fact: when it was written.
type storeMarker struct {
	At libtime.DateTime `json:"at"`
}

// ensureNoticeCutoff returns the instant this version first ran on this store,
// writing it on the first call.
//
// ⚠️ It is written once and never moved: a cutoff that moved on a restart would
// make every held card older than the restart look like upgrade backlog, and
// backlog closes without telling the operator.
func (a *attentionStore) ensureNoticeCutoff(
	ctx context.Context,
	tx libkv.Tx,
) (libtime.DateTime, error) {
	marker, err := a.storeMarkers.Get(ctx, tx, undeliveredNoticeCutoffKey)
	if err == nil {
		return marker.At, nil
	}
	if !isNotFound(err) {
		return libtime.DateTime{}, errors.Wrap(ctx, err, "get notice cutoff failed")
	}
	now := a.currentDateTimeGetter.Now()
	if err := a.storeMarkers.Add(
		ctx, tx, undeliveredNoticeCutoffKey, storeMarker{At: now},
	); err != nil {
		return libtime.DateTime{}, errors.Wrap(ctx, err, "add notice cutoff failed")
	}
	return now, nil
}
