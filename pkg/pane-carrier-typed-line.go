// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"regexp"
	"strconv"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// cardMarkerPattern matches the trailing marker renderBoardAnswerLine appends:
// `[<item-id>]` or `[<item-id> @ <answered-at>]`.
var cardMarkerPattern = regexp.MustCompile(`\[([^\[\]\s]+)(?: @ ([^\]]+))?\]$`)

// cardFromRenderedLine recovers the card id and answered-at stamp from a
// rendered board-answer line, so a stranded line restored from a record written
// before the card id was stored can still be re-read against its own card.
func cardFromRenderedLine(line string) (string, string) {
	m := cardMarkerPattern.FindStringSubmatch(line)
	if m == nil {
		return "", ""
	}
	return m[1], m[2]
}

// typedLine is the last line the carrier typed into one pane.
//
// ⚠️ The pending marker lives on the delivery, and a manager wake builds a fresh
// delivery every pass. A wake line whose Enter never went out therefore had no
// owner on the next pass: the next send carried a different line, dropped the
// marker, and refused the leftover as text it did not type. The record is keyed
// by pane so any later delivery to that pane can recognise the leftover.
//
// It is persisted per pane (PaneTypedLine), so a restart restores it instead of
// refusing the leftover as foreign text.
type typedLine struct {
	sessionID   string
	line        string
	bare        bool
	at          int64
	hasAt       bool
	atSessionID string
	atTime      time.Time
	// storeItemID and answerID name the card the line was typed for, so a
	// stranded line is re-read against its OWN card before its Enter — an
	// empty id means the line names no card (a wake line).
	storeItemID string
	answerID    AnswerID
	// enterSent, enterCount and enterAt carry the Enter state of the recorded
	// line, so the fixed Enter limit holds across retries of a stranded line.
	enterSent  bool
	enterCount int
	enterAt    libtime.DateTime
	// earlier holds the lines typed before this one and not proven submitted,
	// newest first; joinEntered reports that the one Enter for the composer that
	// holds them joined was sent.
	earlier     []typedLine
	joinEntered bool
}

// record returns the durable form of the line.
func (t typedLine) record() PaneTypedLine {
	record := PaneTypedLine{
		SessionID:   t.sessionID,
		Line:        t.line,
		Bare:        t.bare,
		At:          t.at,
		HasAt:       t.hasAt,
		AtSessionID: t.atSessionID,
		StoreItemID: t.storeItemID,
		AnswerID:    t.answerID,
		EnterSent:   t.enterSent,
		EntersSent:  t.enterCount,
		JoinEntered: t.joinEntered,
	}
	if !t.atTime.IsZero() {
		at := libtime.DateTime(t.atTime)
		record.AtTime = &at
	}
	if !t.enterAt.Time().IsZero() {
		at := t.enterAt
		record.LastEnterAt = &at
	}
	for _, earlier := range t.earlier {
		record.Earlier = append(record.Earlier, earlier.record())
	}
	return record
}

// typedLineOf returns the in-process form of a durable record.
func typedLineOf(record PaneTypedLine) typedLine {
	typed := typedLine{
		sessionID:   record.SessionID,
		line:        record.Line,
		bare:        record.Bare,
		at:          record.At,
		hasAt:       record.HasAt,
		atSessionID: record.AtSessionID,
		storeItemID: record.StoreItemID,
		answerID:    record.AnswerID,
		enterSent:   record.EnterSent,
		enterCount:  record.EntersSent,
		joinEntered: record.JoinEntered,
	}
	if record.AtTime != nil {
		typed.atTime = record.AtTime.Time()
	}
	if record.LastEnterAt != nil {
		typed.enterAt = *record.LastEnterAt
	}
	for _, earlier := range record.Earlier {
		typed.earlier = append(typed.earlier, typedLineOf(earlier))
	}
	return typed
}

// rememberTyped records the line about to be typed into the pane, and persists
// it so a restart can restore it.
func (c *paneCarrier) rememberTyped(ctx context.Context, pane int, typed typedLine) {
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	if c.typed == nil {
		c.typed = map[int]typedLine{}
	}
	typed.earlier = earlierTypedLines(c.typed[pane], typed.line)
	c.typed[pane] = typed
	// ⚠️ Persist while still holding the lock: a stale snapshot written after an
	// unlock could overwrite a newer line's durable record under concurrent
	// same-pane deliveries.
	c.persistTyped(ctx, pane, typed)
}

// persistTyped writes the record to the durable store. A failure is logged, not
// fatal: the delivery proceeds and only loses crash protection.
func (c *paneCarrier) persistTyped(ctx context.Context, pane int, typed typedLine) {
	if err := c.storeTyped(ctx, pane, typed); err != nil {
		glog.V(2).Infof("carrier=record-typed pane=%d error=%v", pane, err)
	}
}

// storeTyped writes the record to the durable store; a carrier without a store
// has nothing to write.
func (c *paneCarrier) storeTyped(ctx context.Context, pane int, typed typedLine) error {
	if c.typedLines == nil {
		return nil
	}
	return c.typedLines.RecordTypedLine(ctx, pane, typed.record())
}

// forgetTyped drops the record once that line is proven submitted, in memory
// and in the durable store.
func (c *paneCarrier) forgetTyped(ctx context.Context, pane int, line string) {
	c.typedMu.Lock()
	matched := c.typed[pane].line == line
	if matched {
		delete(c.typed, pane)
	}
	c.typedMu.Unlock()
	if !matched || c.typedLines == nil {
		return
	}
	if err := c.typedLines.ClearTypedLine(ctx, pane); err != nil {
		glog.V(2).Infof("carrier=clear-typed pane=%d error=%v", pane, err)
	}
}

// rememberTypedEnter stores the Enter state of the recorded line on the per-pane
// typed record, so the fixed Enter limit holds across retries of a stranded
// line. It touches the record only when it still names this line.
func (c *paneCarrier) rememberTypedEnter(
	ctx context.Context,
	pane int,
	line string,
	delivery *PaneDelivery,
) {
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	typed, ok := c.typed[pane]
	if !ok || typed.line != line {
		return
	}
	typed.enterSent = delivery.PendingEnterSent
	typed.enterCount = delivery.PendingEnterCount
	typed.enterAt = libtime.DateTime(delivery.PendingEnterAt)
	c.typed[pane] = typed
	// ⚠️ Persist while still holding the lock: a stale snapshot written after an
	// unlock could overwrite or resurrect the durable record under concurrent
	// same-pane deliveries.
	c.persistTyped(ctx, pane, typed)
}

// ensureTypedRestored loads the durable per-pane records once, so a restart
// recognises a stranded draft as its own. An entry already in memory wins: a
// record written by this process is newer than the store's.
func (c *paneCarrier) ensureTypedRestored(ctx context.Context) {
	c.typedMu.Lock()
	if c.typedRestored || c.typedLines == nil {
		c.typedMu.Unlock()
		return
	}
	c.typedRestored = true
	c.typedMu.Unlock()
	lines, err := c.typedLines.TypedLines(ctx)
	if err != nil {
		glog.V(2).Infof("carrier=restore-typed error=%v", err)
		c.typedMu.Lock()
		c.typedRestored = false
		c.typedMu.Unlock()
		return
	}
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	if c.typed == nil {
		c.typed = map[int]typedLine{}
	}
	for pane, line := range lines {
		if ctx.Err() != nil {
			return
		}
		if _, exists := c.typed[pane]; exists {
			continue
		}
		c.typed[pane] = typedLineOf(line)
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
	// A strict prefix counts: the TUI can draw a long line short, and that
	// truncated draft is still this carrier's own. submitStranded sends the
	// remainder before pressing Enter, so a prefix never submits a truncated line.
	if _, prefix := composerPrefixLen(obs, typed.line); !prefix {
		return typedLine{}, false
	}
	return typed, true
}

// submitStranded presses Enter on an earlier delivery's leftover line. It goes
// through submit, so every Enter is still preceded by its own read.
//
// ⚠️ A short draft — the rows are a strict prefix of the recorded line — is
// COMPLETED, never submitted as-is: the remainder is typed first, then the line
// is submitted. Submitting the prefix would deliver a truncated wake line, and
// retyping the whole line would duplicate what the composer already holds.
func (c *paneCarrier) submitStranded(
	ctx context.Context,
	pane int,
	typed typedLine,
	obs ComposerObservation,
) (DeliveryVerdict, string) {
	markerID, markerStamp := cardFromRenderedLine(typed.line)
	storeItemID, answerStamp := typed.storeItemID, ""
	if storeItemID == "" {
		storeItemID = markerID
	}
	// ⚠️ A pre-change answer has an empty AnswerID even when its typed record
	// carries the card id; the line's answered-at stamp is what ties it to the
	// card's current answer — never drop it.
	if typed.answerID == "" {
		answerStamp = markerStamp
	}
	if storeItemID == "" && !typed.bare {
		// ⚠️ Answer text we cannot tie to a card is never Entered: drop our claim
		// on it so it is treated as foreign composer text instead of wedging
		// every later delivery to this session. A bare line (a wake line) names
		// no card and is not an answer; the answer guard skips it.
		c.forgetTyped(ctx, pane, typed.line)
		return DeliveryRetry, "pane " + strconv.Itoa(pane) +
			" composer holds text this delivery did not type — no keystroke sent"
	}
	leftover := &PaneDelivery{
		SessionID:          typed.sessionID,
		Pane:               pane,
		StoreItemID:        storeItemID,
		AnswerID:           typed.answerID,
		AnswerStamp:        answerStamp,
		PendingLine:        typed.line,
		PendingAt:          typed.at,
		HasPendingAt:       typed.hasAt,
		PendingAtSessionID: typed.atSessionID,
		PendingAtTime:      typed.atTime,
		PendingEnterSent:   typed.enterSent,
		PendingEnterCount:  typed.enterCount,
		PendingEnterAt:     typed.enterAt.Time(),
	}
	if consumed, prefix := composerPrefixLen(obs, typed.line); prefix &&
		consumed < len(typed.line) {
		rest := typed.line[consumed:]
		if err := c.writer.SendText(ctx, pane, rest); err != nil {
			return DeliveryRetry, "send-text into pane " + strconv.Itoa(pane) +
				" failed completing a short draft — delivery uncertain"
		}
		if !c.waitForDrawn(ctx, pane, typed.line) {
			return DeliveryRetry, "completed a short draft in pane " + strconv.Itoa(pane) +
				" but the whole line never showed — submit not sent, delivery uncertain"
		}
	}
	verdict, why := c.submit(ctx, leftover, pane, typed.line, typed.bare)
	// Keep the Enter count on the typed record so the fixed limit holds across
	// retries of a stranded line. A delivered line was already forgotten.
	if verdict != DeliveryOK {
		c.rememberTypedEnter(ctx, pane, typed.line, leftover)
	}
	return verdict, why
}
