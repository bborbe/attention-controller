// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"hash/fnv"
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
	DeliveryTarget(
		ctx context.Context,
		sessionID string,
		verdict DeliveryVerdict,
	) (dtach bool, terminal string)
}

// DeliveryTarget reports whether sessionID runs under dtach and which terminal
// holds its attach client, for the delivery log.
//
// ⚠️ The terminal needs a full `ps` snapshot (3 s bound), and this runs inside
// the delivery loop on every attempt. Only a refused attempt (`refuse` /
// `no-pane`) pays for it; every other verdict logs `skipped`, so a waiting
// retry or a delivered answer never delays the next attempt with the snapshot.
func (c *paneCarrier) DeliveryTarget(
	ctx context.Context,
	sessionID string,
	verdict DeliveryVerdict,
) (bool, string) {
	dd := c.dtachDelivery()
	if dd == nil {
		return false, ""
	}
	socket, ok := dd.DtachSocket(ctx, sessionID)
	if !ok {
		return false, ""
	}
	if verdict != DeliveryRefuse && verdict != DeliveryNoPane {
		return true, "skipped"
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
//
// ⚠️ A failed process snapshot is NOT "not under dtach": when the lookup itself
// could not run, failed is true and the caller retries instead of refusing the
// answer with the pane resolution's verdict.
func (c *paneCarrier) dtachFallbackSocket(
	ctx context.Context,
	verdict DeliveryVerdict,
	why string,
	sessionID string,
) (socket string, ok bool, failed bool) {
	noPane := verdict == DeliveryRefuse && strings.HasPrefix(why, noPaneReasonPrefix)
	if !noPane && verdict != DeliveryNoPane {
		return "", false, false
	}
	dd := c.dtachDelivery()
	if dd == nil {
		return "", false, false
	}
	if resolver, isResolver := dd.(DtachSocketResolver); isResolver {
		s, state := resolver.DtachSocketLookup(ctx, sessionID)
		switch state {
		case DtachSocketFound:
			return s, true, false
		case DtachSocketLookupFailed:
			return "", false, true
		default:
			return "", false, false
		}
	}
	s, found := dd.DtachSocket(ctx, sessionID)
	return s, found, false
}

// DtachFallbackSocket exposes the dtach fallback decision to the menu arm: it
// returns a socket only when the pane refusal is the "tty present but no pane"
// shape a dtach socket can carry (found), reports a failed lookup so the caller
// retries, and leaves every other refusal (a malformed target, a tty-less
// session) as not-wrapped.
func (c *paneCarrier) DtachFallbackSocket(
	ctx context.Context,
	verdict DeliveryVerdict,
	why string,
	sessionID string,
) (socket string, ok bool, failed bool) {
	return c.dtachFallbackSocket(ctx, verdict, why, sessionID)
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
//
// ⚠️ The at-most-once and recovery rules mirror the pane route: the wide-tail
// transcript search when a prior attempt may have landed, submitting an earlier
// delivery's stranded line, and retyping a bare pending line once the transcript
// is past the lag window.
func (c *paneCarrier) typeIntoDtach(
	ctx context.Context,
	delivery *PaneDelivery,
	socket string,
	text string,
	bare bool,
) (DeliveryVerdict, string) {
	line := c.renderLine(delivery, text, bare)
	short := shortID(delivery.SessionID)
	key := dtachTypedKey(delivery.SessionID)
	if verdict, why := c.dtachTranscriptGuard(delivery, line, bare, short); verdict != "" {
		return verdict, why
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
	var verdict DeliveryVerdict
	var why string
	if obs, verdict, why = c.dtachRecoverStranded(
		ctx, key, delivery.SessionID, socket, line, obs,
	); verdict != "" {
		return verdict, why
	}
	if obs, verdict, why = c.dtachRecoverJoined(
		ctx, key, delivery, socket, line, obs,
	); verdict != "" {
		return verdict, why
	}
	if verdict, why = c.dtachSubmitOwnLine(
		ctx, key, delivery, socket, line, bare, obs,
	); verdict != "" {
		return verdict, why
	}
	if verdict, why = c.dtachPendingLineVerdict(ctx, delivery, line, bare, short, obs); verdict != "" {
		return verdict, why
	}
	if verdict, why = dtachComposerGuard(short, obs, false, line); verdict != "" {
		return verdict, why
	}
	return c.dtachSend(ctx, delivery, socket, line, bare)
}

// dtachTranscriptGuard is the at-most-once check across the pane and socket
// routes: the transcript is the proof. A non-bare line with a prior attempt and
// no in-process marker (a restart dropped it) widens the search to the wide
// tail, the same check the pane route makes.
func (c *paneCarrier) dtachTranscriptGuard(
	delivery *PaneDelivery,
	line string,
	bare bool,
	short string,
) (DeliveryVerdict, string) {
	since := delivery.since()
	if !bare {
		since = dtachTranscriptSince(delivery)
	}
	if c.holdsLine(delivery, line, since) {
		delivery.clearPending()
		return DeliveryOK, "already delivered to dtach socket for session " + short + " (transcript)"
	}
	return "", ""
}

// dtachRecoverStranded submits a line an EARLIER delivery typed and never
// submitted, exactly as the pane route does, and returns the screen re-read
// after it.
func (c *paneCarrier) dtachRecoverStranded(
	ctx context.Context,
	key int,
	sessionID string,
	socket string,
	line string,
	obs ComposerObservation,
) (ComposerObservation, DeliveryVerdict, string) {
	stranded, found := c.strandedLine(key, sessionID, line, obs)
	if !found {
		return obs, "", ""
	}
	if verdict, why := c.dtachSubmitStranded(ctx, socket, stranded, obs); verdict != DeliveryOK {
		return obs, DeliveryRetry, "earlier carrier line in dtach session " + shortID(sessionID) +
			" not submitted (" + why + ")"
	}
	fresh, ok := c.dtachComposer(ctx, sessionID, socket)
	if !ok {
		return obs, DeliveryRetry, "dtach session " + shortID(sessionID) +
			" composer is unreadable — no socket write sent"
	}
	return fresh, "", ""
}

// dtachSubmitOwnLine submits the composer when it already holds this delivery's
// line — never retypes it. It returns an empty verdict when the composer does
// not hold the line.
func (c *paneCarrier) dtachSubmitOwnLine(
	ctx context.Context,
	key int,
	delivery *PaneDelivery,
	socket string,
	line string,
	bare bool,
	obs ComposerObservation,
) (DeliveryVerdict, string) {
	if obs.State != ComposerBusy || !obs.Live || !composerHoldsLine(obs, line) {
		return "", ""
	}
	// ⚠️ An Enter already sent for this exact line: within the bounded wait the
	// answer may already have landed and the transcript is only lagging — a
	// retry waits for the proof instead of pressing Enter again. Past the wait,
	// with the line still in the composer and the transcript still lacking it,
	// the Enter was swallowed: one more Enter is allowed, up to the fixed limit.
	// Past the limit the carrier waits for the transcript.
	if delivery.PendingLine == line && delivery.PendingEnterSent {
		if delivery.PendingEnterCount >= maxStrandedEnters {
			return DeliveryRetry, "dtach session " + shortID(delivery.SessionID) +
				" holds this answer after " + strconv.Itoa(delivery.PendingEnterCount) +
				" Enters — waiting for the transcript"
		}
		if c.currentTime().Sub(delivery.PendingEnterAt) < c.strandedEnterWait() {
			return DeliveryRetry, "dtach session " + shortID(delivery.SessionID) +
				" holds this answer and an Enter was already sent — waiting for the transcript"
		}
	}
	byMarker := delivery.PendingLine == line
	if !byMarker && bare && !c.typedHere(key, delivery.SessionID, line) {
		return "", ""
	}
	delivery.PendingLine = line
	if !delivery.HasPendingAt {
		mark := c.transcriptMark(delivery.SessionID)
		delivery.PendingAt = 0
		delivery.HasPendingAt = true
		delivery.PendingAtSessionID = mark.SessionID
		delivery.PendingAtTime = c.currentTime()
	}
	verdict, why := c.dtachSubmit(ctx, delivery, socket, line, bare)
	if verdict != DeliveryOK {
		c.rememberTypedEnter(ctx, dtachTypedKey(delivery.SessionID), line, delivery)
	}
	return verdict, why
}

// dtachPendingLineVerdict handles a pending marker whose line is no longer in
// the composer: a non-bare line stays uncertain, while a bare line is retypeable
// once the transcript is past the lag window (otherwise a bare marker would
// dead-end every later attempt).
func (c *paneCarrier) dtachPendingLineVerdict(
	ctx context.Context,
	delivery *PaneDelivery,
	line string,
	bare bool,
	short string,
	obs ComposerObservation,
) (DeliveryVerdict, string) {
	if delivery.PendingLine != line {
		return "", ""
	}
	if !bare {
		// ⚠️ A late-drawing draft that holds a prefix of the line is NOT proof
		// the line is gone: never clear the marker over it — fall through to
		// dtachComposerGuard, which refuses without a socket write.
		if _, prefix := composerPrefixLen(obs, line); prefix {
			return "", ""
		}
		// ⚠️ A line this process typed and never sent an Enter for was never
		// submitted: its absence from the composer and the transcript proves
		// non-delivery, so the marker is cleared and the next attempt types it
		// again instead of the answer ending as sent_unrecorded.
		if delivery.PendingEnterProven && !delivery.PendingEnterSent {
			delivery.clearPending()
			// ⚠️ The line was typed once: before typing it again, the next
			// attempt must search the WHOLE transcript (PriorAttempt → wide tail),
			// not only the narrow tail, because a lagging transcript could still
			// reveal the line and a retype would duplicate it.
			delivery.PriorAttempt = true
			c.clearSubmitIntent(ctx, delivery)
			c.forgetTyped(ctx, dtachTypedKey(delivery.SessionID), line)
			return DeliveryRetry, "dtach session " + short +
				" no longer holds the typed line and the transcript does not show it — " +
				"no Enter sent"
		}
		return DeliveryRetry, "dtach session " + short +
			" no longer holds the typed line and the transcript does not show it — " +
			"delivery uncertain"
	}
	if c.transcriptBehind(delivery) {
		return DeliveryRetry, "dtach session " + short +
			" composer empty; transcript still behind — waiting"
	}
	if c.markMoved(delivery) {
		// Past the bound: the session continued after the typed line and the
		// continued transcript does not show it. Drop the per-pane record so the
		// next answer goes through; the marker stays, so this line is never typed
		// again.
		c.forgetTyped(ctx, dtachTypedKey(delivery.SessionID), line)
		return DeliveryRetry, "dtach session " + short +
			" the session continued after the typed line and the continued transcript " +
			"does not show it — delivery uncertain"
	}
	delivery.clearPending()
	return "", ""
}

// dtachTranscriptSince is the byte mark the transcript search starts from: the
// pending marker's own mark, else the wide tail when a prior attempt may have
// landed (a restart dropped the in-process marker), else the narrow tail.
func dtachTranscriptSince(delivery *PaneDelivery) *int64 {
	if delivery.HasPendingAt {
		at := delivery.PendingAt
		return &at
	}
	if delivery.PriorAttempt {
		zero := int64(0)
		return &zero
	}
	return nil
}

// dtachTypedKey is the synthetic key the per-pane typed-line store uses for a
// dtach session. It is negative so it can never collide with a real WezTerm pane
// id (never negative); the stored record's session id disambiguates a hash
// collision between two sessions.
func dtachTypedKey(sessionID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sessionID))
	return -int(h.Sum32()&0x7fffffff) - 1
}

// dtachStateGuard refuses while the session is not at its prompt.
//
// ⚠️ `shell` is Claude Code's registry word for a session sitting at its
// prompt with a background shell running, not a running turn — refusing it
// like `busy` held an answer indefinitely while the session sat idle at its
// prompt. The registry word alone cannot prove a turn is not open (a turn that
// started before the status flipped would still read `shell`), so the
// transcript's own turn state decides: only a transcript whose last
// turn-boundary record is a turn end is at the prompt. A draft or an open menu
// is caught by the composer screen read that follows.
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
	case "shell":
		if !c.transcripts.AtPrompt(sessionID) {
			return DeliveryRetry, "dtach session " + short +
				" is mid-turn (the transcript has no turn end after its last activity) — " +
				"no socket write sent"
		}
		return "", ""
	case "busy":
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

// dtachVerifyBeforeWrite re-proves the socket still belongs to the session's
// current process identity, immediately before a socket write.
//
// ⚠️ It runs LAST, after every gate and after the submit intent is recorded: a
// process replaced after the resolve (a reused pid, a re-created socket) must
// lead to a retry with zero bytes written. A delivery that is not a
// DtachSocketVerifier keeps the old behaviour.
func (c *paneCarrier) dtachVerifyBeforeWrite(
	ctx context.Context,
	sessionID string,
	socket string,
) (DeliveryVerdict, string) {
	dd := c.dtachDelivery()
	if dd == nil {
		return DeliveryRefuse, "no dtach delivery configured"
	}
	verifier, ok := dd.(DtachSocketVerifier)
	if !ok {
		return "", ""
	}
	if verifier.DtachSocketVerify(ctx, sessionID, socket) {
		return "", ""
	}
	return DeliveryRetry, "dtach session " + shortID(sessionID) +
		" socket identity changed before the write — no socket write sent"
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
	mark := c.transcriptMark(delivery.SessionID)
	markAt, markOK := mark.Offset, mark.HasOffset
	delivery.PendingLine = line
	delivery.PendingAt = markAt
	delivery.HasPendingAt = markOK
	delivery.PendingAtSessionID = mark.SessionID
	delivery.PendingAtTime = c.currentTime()
	delivery.PendingEnterSent = false
	delivery.PendingEnterCount = 0
	delivery.PendingEnterAt = time.Time{}
	delivery.PendingEnterProven = false
	// ⚠️ FAIL CLOSED: no durable intent means no keystroke — a typed line with
	// no intent loses the evidence of whether Enter was sent if the process dies.
	if err := c.recordSubmitIntent(ctx, delivery, line, markAt, markOK, mark.SessionID); err != nil {
		delivery.clearPending()
		return DeliveryRetry, "dtach session " + short +
			" submit intent could not be recorded — no keystroke sent"
	}
	c.rememberTyped(ctx, dtachTypedKey(delivery.SessionID), typedLine{
		sessionID: delivery.SessionID, line: line, bare: bare, at: markAt, hasAt: markOK,
		atSessionID: mark.SessionID, atTime: c.currentTime(),
		storeItemID: delivery.StoreItemID, answerID: delivery.AnswerID,
	})
	dd := c.dtachDelivery()
	if dd == nil {
		return DeliveryRefuse, "no dtach delivery configured"
	}
	if verdict, why := c.dtachVerifyBeforeWrite(ctx, delivery.SessionID, socket); verdict != "" {
		delivery.clearPending()
		c.clearSubmitIntent(ctx, delivery)
		c.forgetTyped(ctx, dtachTypedKey(delivery.SessionID), line)
		return verdict, why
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
	verdict, why := c.dtachSubmit(ctx, delivery, socket, line, bare)
	if verdict != DeliveryOK {
		c.rememberTypedEnter(ctx, dtachTypedKey(delivery.SessionID), line, delivery)
	}
	return verdict, why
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

// dtachEnterGuard re-reads the state and the composer immediately before an
// Enter: the operator can start typing or open a menu after the text was typed.
// The composer must hold EXACTLY this line — never a draft plus our text — and
// nothing is deleted when it does not.
func (c *paneCarrier) dtachEnterGuard(
	ctx context.Context,
	delivery *PaneDelivery,
	socket string,
	line string,
	bare bool,
	attempt int,
) (DeliveryVerdict, string) {
	short := shortID(delivery.SessionID)
	// ⚠️ The fixed Enter limit holds before every Enter inside the submit loop,
	// not only before the call: a retry that may press up to submitAttempts
	// Enters must not push the total past it.
	if delivery.PendingEnterCount >= maxStrandedEnters {
		return DeliveryRetry, "dtach session " + short + " holds this answer after " +
			strconv.Itoa(delivery.PendingEnterCount) + " Enters — waiting for the transcript"
	}
	if verdict, why := c.dtachStateGuard(ctx, delivery.SessionID); verdict != "" {
		return verdict, why
	}
	obs, ok := c.dtachComposer(ctx, delivery.SessionID, socket)
	if !ok || obs.State != ComposerBusy || !obs.Live || !composerHoldsLine(obs, line) {
		glog.V(2).Infof(
			"carrier=dtach-race item=%s session=%s attempt=%d state=%s live=%t — Enter not sent",
			delivery.StoreItemID, short, attempt, obs.State, obs.Live,
		)
		// ⚠️ Only a live, readable composer that holds NOT EVEN A PREFIX of the
		// line on the FIRST attempt proves the line was never submitted (no Enter
		// was sent yet; a short draft is the line still drawing). After an Enter
		// was sent (attempt 2+) the answer may already be in the session: leave
		// PendingEnterProven false. An unreadable or stale composer proves
		// nothing either.
		_, prefix := composerPrefixLen(obs, line)
		delivery.PendingEnterProven = attempt == 1 && !delivery.PendingEnterSent && ok &&
			obs.State != ComposerUnknown && obs.Live && !prefix &&
			!composerHoldsLine(obs, line)
		if attempt == 1 && !delivery.PendingEnterSent {
			return DeliveryRetry, "dtach session " + short + " changed before Enter " +
				strconv.Itoa(attempt) + " (" + describeComposer(obs) +
				") — no Enter sent, delivery uncertain"
		}
		// ⚠️ An Enter was already sent: the answer may have been submitted, so the
		// reason must NOT carry a safe-non-delivery marker.
		return DeliveryRetry, "dtach session " + short + " changed before Enter " +
			strconv.Itoa(attempt) + " (" + describeComposer(obs) +
			") — delivery uncertain"
	}
	// ⚠️ Re-read the card directly before the Enter: the Stop-hook pointer poll
	// (or another arm) can take the answer between the start of the attempt and
	// this keystroke, and the store settles it only on a later tick. An answer
	// that no longer waits for delivery must never be pressed into the session.
	//
	// ⚠️ A BARE line is not an answer (a manager wake for one item, a
	// compact-trio command, a gate record): it may name an item id, but its card
	// has no answer waiting to be re-read, so the answer guard does not apply.
	if !bare && !c.deliveryAnswerStillWaiting(ctx, delivery) {
		return DeliveryRetry, "dtach session " + short +
			" answer no longer waits for delivery — " + guardRefusalSuffix(delivery)
	}
	return "", ""
}

// dtachSubmitted clears the pending state and reports the delivered verdict.
func (c *paneCarrier) dtachSubmitted(
	ctx context.Context,
	delivery *PaneDelivery,
	line string,
	attempt int,
) (DeliveryVerdict, string) {
	delivery.clearPending()
	c.forgetTyped(ctx, dtachTypedKey(delivery.SessionID), line)
	return DeliveryOK, "typed through dtach socket and submitted (Enter attempt " +
		strconv.Itoa(attempt) + ")"
}

// dtachBeforeEnter runs the checks and the durable record a dtach Enter needs:
// the socket identity, the submit intent marked as having sent an Enter, and
// the in-process Enter count/time. Fail closed — no record, no Enter.
func (c *paneCarrier) dtachBeforeEnter(
	ctx context.Context,
	delivery *PaneDelivery,
	socket string,
	line string,
) (DeliveryVerdict, string) {
	if verdict, why := c.dtachVerifyBeforeWrite(ctx, delivery.SessionID, socket); verdict != "" {
		return verdict, why
	}
	if err := c.recordSubmitIntentEnter(ctx, delivery, line); err != nil {
		return DeliveryRetry, "dtach session " + shortID(delivery.SessionID) +
			" submit intent could not be recorded — " + unrecordedEnterSuffix(delivery)
	}
	delivery.PendingEnterSent = true
	delivery.PendingEnterCount++
	delivery.PendingEnterAt = c.currentTime()
	delivery.PendingEnterProven = false
	return "", ""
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
		if ctx.Err() != nil {
			return DeliveryRetry, "dtach session " + short +
				" delivery cancelled — delivery uncertain"
		}
		if verdict, why := c.dtachEnterGuard(ctx, delivery, socket, line, bare, attempt); verdict != "" {
			return verdict, why
		}
		if attempt > 1 && c.dtachDelivered(ctx, delivery, socket, line, bare) {
			return c.dtachSubmitted(ctx, delivery, line, attempt-1)
		}
		if verdict, why := c.dtachBeforeEnter(ctx, delivery, socket, line); verdict != "" {
			return verdict, why
		}
		if err := dd.DtachSendText(ctx, socket, "\r"); err != nil {
			glog.V(2).Infof(
				"carrier=dtach-enter item=%s session=%s error=%v", delivery.StoreItemID, short, err,
			)
		}
		time.Sleep(c.submitPollInterval * 2)
		if c.dtachDelivered(ctx, delivery, socket, line, bare) {
			return c.dtachSubmitted(ctx, delivery, line, attempt)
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

// dtachSubmitStranded presses Enter on an earlier delivery's leftover line in a
// dtach session. A short draft is COMPLETED, never submitted as-is, exactly as
// the pane route's submitStranded does.
func (c *paneCarrier) dtachSubmitStranded(
	ctx context.Context,
	socket string,
	typed typedLine,
	obs ComposerObservation,
) (DeliveryVerdict, string) {
	dd := c.dtachDelivery()
	if dd == nil {
		return DeliveryRefuse, "no dtach delivery configured"
	}
	short := shortID(typed.sessionID)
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
		c.forgetTyped(ctx, dtachTypedKey(typed.sessionID), typed.line)
		return DeliveryRetry, "dtach session " + short +
			" composer holds text this delivery did not type — no socket write sent"
	}
	if typed.enterSent {
		if typed.enterCount >= maxStrandedEnters {
			return DeliveryRetry, "dtach session " + short + " holds this answer after " +
				strconv.Itoa(typed.enterCount) + " Enters — waiting for the transcript"
		}
		if c.currentTime().Sub(typed.enterAt.Time()) < c.strandedEnterWait() {
			return DeliveryRetry, "dtach session " + short +
				" holds this answer and an Enter was already sent — waiting for the transcript"
		}
	}
	leftover := &PaneDelivery{
		SessionID:          typed.sessionID,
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
		if verdict, why := c.dtachVerifyBeforeWrite(ctx, typed.sessionID, socket); verdict != "" {
			return verdict, why
		}
		if err := dd.DtachSendText(ctx, socket, rest); err != nil {
			return DeliveryRetry, "send-text through dtach socket failed completing a " +
				"short draft — delivery uncertain"
		}
		if !c.dtachWaitForDrawn(ctx, typed.sessionID, socket, typed.line) {
			return DeliveryRetry, "completed a short draft in dtach session but the " +
				"whole line never showed — submit not sent, delivery uncertain"
		}
	}
	verdict, why := c.dtachSubmit(ctx, leftover, socket, typed.line, typed.bare)
	// Keep the Enter count on the typed record so the fixed limit holds across
	// retries of a stranded line. A delivered line was already forgotten.
	if verdict != DeliveryOK {
		c.rememberTypedEnter(ctx, dtachTypedKey(typed.sessionID), typed.line, leftover)
	}
	return verdict, why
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
	return c.holdsLine(delivery, line, delivery.since())
}
