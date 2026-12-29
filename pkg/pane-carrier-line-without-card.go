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
	if typed.storeItemID != "" {
		if err := c.recordSubmitIntent(
			ctx, &PaneDelivery{StoreItemID: typed.storeItemID}, typed.line, typed.at, typed.hasAt,
		); err != nil {
			return err
		}
	} else if c.typedLines != nil {
		if err := c.typedLines.RecordTypedLine(ctx, key, PaneTypedLine{
			SessionID: typed.sessionID,
			Line:      typed.line,
			Bare:      typed.bare,
			At:        typed.at,
			HasAt:     typed.hasAt,
		}); err != nil {
			glog.V(2).Infof("carrier=record-line-without-card key=%d error=%v", key, err)
			return errors.Wrap(ctx, err, "record typed line failed")
		}
	}
	c.rememberTyped(ctx, key, typed)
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
	delivery.PendingEnterSent = typed.enterSent
	delivery.PendingEnterCount = typed.enterCount
	delivery.PendingEnterAt = typed.enterAt.Time()
}
