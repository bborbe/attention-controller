// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/golang/glog"
)

// DeliveryTargetDescriber reports whether a session runs under dtach and which
// terminal holds its attach client, for the delivery log.
//
// ⚠️ It is a separate optional interface so the existing PaneCarrier fakes stay
// valid: a fake that does not implement it simply logs no dtach fields.
type DeliveryTargetDescriber interface {
	DeliveryTarget(ctx context.Context, sessionID string) (dtach bool, terminal string)
}

// DeliveryTarget reports whether sessionID runs under dtach and which terminal
// holds its attach client.
func (c *paneCarrier) DeliveryTarget(ctx context.Context, sessionID string) (bool, string) {
	dd := c.dtachDelivery()
	if dd == nil {
		return false, ""
	}
	socket, ok := dd.DtachSocket(ctx, sessionID)
	if !ok {
		return false, ""
	}
	return true, dd.DtachTerminal(ctx, socket)
}

// dtachDelivery returns the writer's dtach half, or nil when the writer does not
// implement it.
func (c *paneCarrier) dtachDelivery() DtachDelivery {
	dd, _ := c.writer.(DtachDelivery)
	return dd
}

// dtachFallbackSocket returns the dtach socket when a pane resolution failure
// should fall through to the socket route.
func (c *paneCarrier) dtachFallbackSocket(
	ctx context.Context,
	verdict DeliveryVerdict,
	why string,
	sessionID string,
) (string, bool) {
	noPane := verdict == DeliveryRefuse && strings.HasPrefix(why, noPaneReasonPrefix)
	if !noPane && verdict != DeliveryNoPane {
		return "", false
	}
	dd := c.dtachDelivery()
	if dd == nil {
		return "", false
	}
	return dd.DtachSocket(ctx, sessionID)
}

// typeIntoDtach carries the answer through a dtach-wrapped session's socket.
//
// ⚠️ The safety gate runs BEFORE every socket write. A busy turn or an open menu
// is refused from the session's own registry status (`busy`, `shell`, `waiting`),
// and a draft in the composer is refused from a captured repaint of the screen:
// the draft exists only in the TUI's memory, so a screen read is the only way to
// see it. If the screen cannot be classified the delivery is refused rather than
// guessed at. The gate is re-read immediately before the text and again before
// the carriage return, because the operator can start typing between any two
// reads; nothing is ever deleted from the composer.
func (c *paneCarrier) typeIntoDtach(
	ctx context.Context,
	delivery *PaneDelivery,
	socket string,
	text string,
	bare bool,
) (DeliveryVerdict, string) {
	line := c.renderLine(delivery, text, bare)
	short := shortID(delivery.SessionID)
	// At-most-once across the pane and socket routes: the transcript is the proof.
	if c.transcripts.HoldsLine(delivery.SessionID, line, delivery.since()) {
		delivery.clearPending()
		return DeliveryOK, "already delivered to dtach socket for session " + short + " (transcript)"
	}
	// A new answer wins over a stale pending marker.
	if delivery.PendingLine != "" && delivery.PendingLine != line {
		delivery.clearPending()
	}
	if verdict, why := c.dtachStateGuard(ctx, delivery.SessionID); verdict != "" {
		return verdict, why
	}
	obs, ok := c.dtachComposer(ctx, delivery.SessionID, socket)
	if !ok {
		return DeliveryRetry, "dtach session " + short + " composer is unreadable — no socket write sent"
	}
	if verdict, why := dtachComposerGuard(short, obs, delivery.PendingLine == line, line); verdict != "" {
		return verdict, why
	}
	if delivery.PendingLine == line {
		return c.dtachSubmit(ctx, delivery, socket, line, bare)
	}
	return c.dtachSend(ctx, delivery, socket, line, bare)
}

// dtachStateGuard refuses while the session is not idle.
func (c *paneCarrier) dtachStateGuard(
	ctx context.Context,
	sessionID string,
) (DeliveryVerdict, string) {
	dd := c.dtachDelivery()
	if dd == nil {
		return DeliveryRefuse, "no dtach delivery configured"
	}
	status, ok := dd.SessionStatus(ctx, sessionID)
	short := shortID(sessionID)
	if !ok || status == "" {
		return DeliveryRetry, "dtach session " + short + " state is unknown — no socket write sent"
	}
	switch status {
	case "idle":
		return "", ""
	case "busy", "shell":
		return DeliveryRetry, "dtach session " + short + " is session busy (status " + status +
			") — no socket write sent"
	case "waiting":
		return DeliveryRetry, "dtach session " + short +
			" has an open menu or prompt (status waiting) — no socket write sent"
	default:
		return DeliveryRetry, "dtach session " + short + " state " + status +
			" is not idle — no socket write sent"
	}
}

// dtachComposer captures and classifies the session's screen.
func (c *paneCarrier) dtachComposer(
	ctx context.Context,
	sessionID string,
	socket string,
) (ComposerObservation, bool) {
	dd := c.dtachDelivery()
	if dd == nil {
		return ComposerObservation{State: ComposerUnknown}, false
	}
	screen, ok := dd.DtachScreen(ctx, sessionID, socket)
	if !ok {
		return ComposerObservation{State: ComposerUnknown}, false
	}
	return observeComposerText(screen), true
}

// dtachComposerGuard decides whether the observed screen allows a socket write.
// ownPending is true when the pending line is this delivery's own rendered line.
func dtachComposerGuard(
	short string,
	obs ComposerObservation,
	ownPending bool,
	line string,
) (DeliveryVerdict, string) {
	switch obs.State {
	case ComposerDialog:
		return DeliveryRetry, "dtach session " + short + " shows a dialog — no socket write sent"
	case ComposerUnknown:
		return DeliveryRetry, "dtach session " + short + " composer is unreadable — no socket write sent"
	}
	if !obs.Live {
		return DeliveryRetry, "dtach session " + short +
			" composer is not drawn at the bottom of the screen — no socket write sent"
	}
	switch obs.State {
	case ComposerEmpty:
		return "", ""
	case ComposerBusy:
		if ownPending && composerHoldsLine(obs, line) {
			return "", ""
		}
		if composerHoldsLine(obs, line) {
			return DeliveryRetry, "dtach session " + short +
				" holds this answer unsubmitted — delivery uncertain, no socket write sent"
		}
		return DeliveryRetry, "dtach session " + short +
			" composer holds text this delivery did not type — no socket write sent"
	}
	return DeliveryRetry, "dtach session " + short + " composer is " + string(obs.State) +
		" — no socket write sent"
}

// dtachSend types the line through the socket and waits for it to be drawn.
func (c *paneCarrier) dtachSend(
	ctx context.Context,
	delivery *PaneDelivery,
	socket string,
	line string,
	bare bool,
) (DeliveryVerdict, string) {
	short := shortID(delivery.SessionID)
	// ⚠️ Re-check both gates immediately before the text: the operator can start
	// typing between the classification read and this write.
	if verdict, why := c.dtachStateGuard(ctx, delivery.SessionID); verdict != "" {
		return verdict, why
	}
	obs, ok := c.dtachComposer(ctx, delivery.SessionID, socket)
	if !ok || obs.State != ComposerEmpty || !obs.Live {
		glog.V(2).Infof(
			"carrier=dtach-race item=%s session=%s state=%s live=%t — text not sent",
			delivery.StoreItemID, short, obs.State, obs.Live,
		)
		if !ok {
			return DeliveryRetry, "dtach session " + short +
				" composer is unreadable — no socket write sent"
		}
		if verdict, why := dtachComposerGuard(short, obs, false, line); verdict != "" {
			return verdict, why
		}
		return DeliveryRetry, "dtach session " + short +
			" changed before the text — no socket write sent"
	}
	markAt, markOK := c.transcripts.Offset(delivery.SessionID)
	delivery.PendingLine = line
	delivery.PendingAt = markAt
	delivery.HasPendingAt = markOK
	c.recordSubmitIntent(ctx, delivery, line, markAt, markOK)
	dd := c.dtachDelivery()
	if dd == nil {
		return DeliveryRefuse, "no dtach delivery configured"
	}
	if err := dd.DtachSendText(ctx, socket, line); err != nil {
		glog.V(2).Infof(
			"carrier=dtach-send item=%s session=%s error=%v", delivery.StoreItemID, short, err,
		)
		return DeliveryRetry, "send-text through dtach socket failed — delivery uncertain"
	}
	if !c.dtachWaitForDrawn(ctx, delivery.SessionID, socket, line) {
		return DeliveryRetry, "typed through dtach socket, but the text never showed in the composer — " +
			"submit not sent, delivery uncertain"
	}
	return c.dtachSubmit(ctx, delivery, socket, line, bare)
}

// dtachWaitForDrawn polls the screen until the composer holds the whole line.
func (c *paneCarrier) dtachWaitForDrawn(
	ctx context.Context,
	sessionID string,
	socket string,
	line string,
) bool {
	busy := false
	for i := 0; i < c.submitWaitPolls; i++ {
		if ctx.Err() != nil {
			break
		}
		obs, ok := c.dtachComposer(ctx, sessionID, socket)
		busy = ok && obs.State == ComposerBusy
		if busy && composerHoldsLine(obs, line) {
			return true
		}
		time.Sleep(c.submitPollInterval)
	}
	return busy
}

// dtachSubmit presses Enter through the socket until the transcript proves the
// line landed, re-reading the screen before every Enter.
func (c *paneCarrier) dtachSubmit(
	ctx context.Context,
	delivery *PaneDelivery,
	socket string,
	line string,
	bare bool,
) (DeliveryVerdict, string) {
	short := shortID(delivery.SessionID)
	dd := c.dtachDelivery()
	if dd == nil {
		return DeliveryRefuse, "no dtach delivery configured"
	}
	for attempt := 1; attempt <= c.submitAttempts; attempt++ {
		// ⚠️ Re-read the state and the composer immediately before the Enter: the
		// operator can start typing or open a menu after the text was typed. The
		// composer must hold EXACTLY this line — never a draft plus our text —
		// and nothing is deleted when it does not.
		if verdict, why := c.dtachStateGuard(ctx, delivery.SessionID); verdict != "" {
			return verdict, why
		}
		obs, ok := c.dtachComposer(ctx, delivery.SessionID, socket)
		if !ok || obs.State != ComposerBusy || !obs.Live || !composerHoldsLine(obs, line) {
			glog.V(2).Infof(
				"carrier=dtach-race item=%s session=%s attempt=%d state=%s live=%t — Enter not sent",
				delivery.StoreItemID, short, attempt, obs.State, obs.Live,
			)
			return DeliveryRetry, "dtach session " + short + " changed before Enter " +
				strconv.Itoa(attempt) + " (" + describeComposer(obs) +
				") — no Enter sent, delivery uncertain"
		}
		if attempt > 1 && c.dtachDelivered(ctx, delivery, socket, line, bare) {
			delivery.clearPending()
			return DeliveryOK, "typed through dtach socket and submitted (Enter attempt " +
				strconv.Itoa(attempt-1) + ")"
		}
		if err := dd.DtachSendText(ctx, socket, "\r"); err != nil {
			glog.V(2).Infof(
				"carrier=dtach-enter item=%s session=%s error=%v", delivery.StoreItemID, short, err,
			)
		}
		time.Sleep(c.submitPollInterval * 2)
		if c.dtachDelivered(ctx, delivery, socket, line, bare) {
			delivery.clearPending()
			return DeliveryOK, "typed through dtach socket and submitted (Enter attempt " +
				strconv.Itoa(attempt) + ")"
		}
		if attempt < c.submitAttempts {
			time.Sleep(c.enterSettle)
		}
	}
	obs, _ := c.dtachComposer(ctx, delivery.SessionID, socket)
	if obs.State == ComposerBusy && obs.Live && composerHoldsLine(obs, line) {
		return DeliveryRetry, "typed through dtach socket, but the answer did not submit after " +
			strconv.Itoa(c.submitAttempts) + " Enters — delivery uncertain"
	}
	return DeliveryRetry, "typed through dtach socket, but the composer changed after " +
		strconv.Itoa(c.submitAttempts) + " Enters (" + describeComposer(obs) +
		") — delivery uncertain"
}

// dtachDelivered is the submit proof: the transcript for an answer, the cleared
// composer for a bare command (whose lines are not recorded as ordinary turns).
func (c *paneCarrier) dtachDelivered(
	ctx context.Context,
	delivery *PaneDelivery,
	socket string,
	line string,
	bare bool,
) bool {
	if bare {
		obs, ok := c.dtachComposer(ctx, delivery.SessionID, socket)
		return ok && obs.State == ComposerEmpty
	}
	return c.transcripts.HoldsLine(delivery.SessionID, line, delivery.since())
}
