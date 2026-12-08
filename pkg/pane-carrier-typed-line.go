// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// typedLine is the last line the carrier typed into one pane.
//
// ⚠️ The pending marker lives on the delivery, and a manager wake builds a fresh
// delivery every pass. A wake line whose Enter never went out therefore had no
// owner on the next pass: the next send carried a different line, dropped the
// marker, and refused the leftover as text it did not type. The record is keyed
// by pane so any later delivery to that pane can recognise the leftover.
//
// It is in-process only. A restart loses it, and the leftover is then refused as
// foreign text exactly as before.
type typedLine struct {
	sessionID string
	line      string
	bare      bool
	at        int64
	hasAt     bool
}

// rememberTyped records the line about to be typed into the pane.
func (c *paneCarrier) rememberTyped(pane int, typed typedLine) {
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	if c.typed == nil {
		c.typed = map[int]typedLine{}
	}
	c.typed[pane] = typed
}

// forgetTyped drops the record once that line is proven submitted.
func (c *paneCarrier) forgetTyped(pane int, line string) {
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	if c.typed[pane].line == line {
		delete(c.typed, pane)
	}
}

// typedHere reports whether the carrier typed exactly this line into this pane
// for this session.
func (c *paneCarrier) typedHere(pane int, sessionID string, line string) bool {
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	typed, ok := c.typed[pane]
	return ok && typed.sessionID == sessionID && typed.line == line
}

// strandedLine returns the earlier line the composer still holds, when the
// carrier typed it into this pane for this session and it is not the line this
// delivery is about to send.
//
// ⚠️ The match is the same byte-exact, live-composer test the Enter guard uses.
// A draft a human edited no longer matches and stays foreign text.
func (c *paneCarrier) strandedLine(
	pane int,
	sessionID string,
	line string,
	obs ComposerObservation,
) (typedLine, bool) {
	if obs.State != ComposerBusy || !obs.Live {
		return typedLine{}, false
	}
	c.typedMu.Lock()
	typed, ok := c.typed[pane]
	c.typedMu.Unlock()
	if !ok || typed.sessionID != sessionID || typed.line == line {
		return typedLine{}, false
	}
	if !composerHoldsLine(obs, typed.line) {
		return typedLine{}, false
	}
	return typed, true
}

// submitStranded presses Enter on an earlier delivery's leftover line. It goes
// through submit, so every Enter is still preceded by its own read.
func (c *paneCarrier) submitStranded(
	ctx context.Context,
	pane int,
	typed typedLine,
) (DeliveryVerdict, string) {
	leftover := &PaneDelivery{
		SessionID:    typed.sessionID,
		Pane:         pane,
		PendingLine:  typed.line,
		PendingAt:    typed.at,
		HasPendingAt: typed.hasAt,
	}
	return c.submit(ctx, leftover, pane, typed.line, typed.bare)
}
