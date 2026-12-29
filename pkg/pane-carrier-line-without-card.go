// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// unrecordedLineMarker is the part of a refusal reason that says the store could
// not take the record a keystroke needs. Such a line is not waiting for anything:
// trying it again only helps when the store recovers.
const unrecordedLineMarker = "could not be recorded"

// recordBeforeTyping stores the durable evidence of a line before its first
// keystroke. An error means nothing may be typed.
//
// ⚠️ A line that belongs to one card is recorded as that card's submit intent. A
// line that belongs to none — a gate transition, a wake for several cards — has
// no key there; the store refuses an empty one, and since 2026-12-24 no such line
// was typed at all. Its evidence is the typed-line record of the pane or session,
// which must be stored first in the same way.
func (c *paneCarrier) recordBeforeTyping(ctx context.Context, key int, typed typedLine) error {
	if typed.storeItemID == "" {
		return c.rememberTypedStrict(ctx, key, typed)
	}
	if err := c.recordSubmitIntent(
		ctx,
		&PaneDelivery{
			StoreItemID:        typed.storeItemID,
			PendingAtSessionID: typed.atSessionID,
			PendingAtTime:      typed.atTime,
		},
		typed.line, typed.at, typed.hasAt, typed.atSessionID,
	); err != nil {
		return err
	}
	c.rememberTyped(ctx, key, typed)
	return nil
}

// rememberTypedStrict is rememberTyped for a line whose record is its only
// evidence: when the store refuses it, the previous record stays and the caller
// types nothing.
//
// ⚠️ One write with the earlier lines in it. A first write without them would lose
// the lines a joined composer is recognised by if the process ended right after.
func (c *paneCarrier) rememberTypedStrict(ctx context.Context, key int, typed typedLine) error {
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	typed.earlier = earlierTypedLines(c.typed[key], typed.line)
	if err := c.storeTyped(ctx, key, typed); err != nil {
		glog.V(2).Infof("carrier=record-line-without-card key=%d error=%v", key, err)
		return errors.Wrap(ctx, err, "record typed line failed")
	}
	if c.typed == nil {
		c.typed = map[int]typedLine{}
	}
	c.typed[key] = typed
	return nil
}

// restoreTypedMarker gives a fresh delivery of a line without a card the marker
// of the attempt that already typed it, taken from the typed-line record. It is
// what restoreSubmitIntent does for a line with a card, so the line is proven or
// submitted instead of typed a second time, also after a restart.
//
// ⚠️ A slash command is left alone: sending one again is legitimate, and the
// compact sequence owns its own order.
func (c *paneCarrier) restoreTypedMarker(delivery *PaneDelivery, key int, line string) {
	if delivery.StoreItemID != "" || delivery.PendingLine != "" || strings.HasPrefix(line, "/") {
		return
	}
	c.typedMu.Lock()
	typed, ok := c.typed[key]
	c.typedMu.Unlock()
	if !ok || typed.sessionID != delivery.SessionID || typed.line != line {
		return
	}
	delivery.PendingLine = line
	delivery.PendingAt = typed.at
	delivery.HasPendingAt = typed.hasAt
	delivery.PendingAtSessionID = typed.atSessionID
	delivery.PendingAtTime = typed.atTime
	delivery.PendingEnterSent = typed.enterSent
	delivery.PendingEnterCount = typed.enterCount
	delivery.PendingEnterAt = typed.enterAt.Time()
}
