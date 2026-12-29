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

// maxEarlierTypedLines bounds how many lines before the last one a typed-line
// record keeps.
const maxEarlierTypedLines = 3

// joinedLines is two or more of the carrier's own lines standing in one composer
// with nothing between them, in the order they were typed.
type joinedLines struct {
	parts []typedLine
	text  string
	// entered reports that the one Enter for this text was already sent.
	entered bool
}

// joinedTarget is one route to a composer: a WezTerm pane or a dtach socket.
type joinedTarget struct {
	// key is the typed-line record's key.
	key int
	// sessionID, when set, limits the parts to lines typed for that session. The
	// dtach key is a hash, so it needs the check; a pane may hold lines typed for
	// two ids of one continued session.
	sessionID string
	// name is how reasons call the target.
	name string
	// observe reads the composer again; a verdict means no key may be sent now.
	observe func() (ComposerObservation, DeliveryVerdict, string)
	// verify re-proves the target directly before the Enter.
	verify func() (DeliveryVerdict, string)
	// enter sends one Enter.
	enter func() error
}

// earlierTypedLines returns the lines to keep beside a newly typed one: the
// record's previous line and the ones before it, newest first.
func earlierTypedLines(previous typedLine, line string) []typedLine {
	candidates := append([]typedLine{previous}, previous.earlier...)
	earlier := make([]typedLine, 0, maxEarlierTypedLines)
	for _, candidate := range candidates {
		if candidate.line == "" || candidate.line == line || len(earlier) == maxEarlierTypedLines {
			continue
		}
		candidate.earlier = nil
		candidate.joinEntered = false
		earlier = append(earlier, candidate)
	}
	return earlier
}

// joinedLines reports whether the composer holds exactly two or more recorded
// lines, in any order.
//
// ⚠️ The match is the byte-exact test the Enter guard uses. One added, missing
// or changed character makes it foreign text, which is never submitted.
func (c *paneCarrier) joinedLines(
	key int,
	sessionID string,
	obs ComposerObservation,
) (joinedLines, bool) {
	if obs.State != ComposerBusy || !obs.Live {
		return joinedLines{}, false
	}
	c.typedMu.Lock()
	last := c.typed[key]
	c.typedMu.Unlock()
	candidates := make([]typedLine, 0, maxEarlierTypedLines+1)
	for _, line := range append([]typedLine{last}, last.earlier...) {
		if line.line != "" && (sessionID == "" || line.sessionID == sessionID) {
			candidates = append(candidates, line)
		}
	}
	parts, ok := joinedOrder(obs, candidates, nil, "")
	if !ok {
		return joinedLines{}, false
	}
	return joinedLines{parts: parts, text: joinedPartsText(parts), entered: last.joinEntered}, true
}

// joinedOrder finds the order of two or more candidates whose texts, put
// together, are exactly the composer's text. At most four candidates exist, so
// trying every order stays small.
func joinedOrder(
	obs ComposerObservation,
	candidates []typedLine,
	picked []typedLine,
	text string,
) ([]typedLine, bool) {
	if len(picked) > 1 && composerHoldsLine(obs, text) {
		return picked, true
	}
	for i, candidate := range candidates {
		rest := append(append([]typedLine{}, candidates[:i]...), candidates[i+1:]...)
		next := append(append([]typedLine{}, picked...), candidate)
		if parts, ok := joinedOrder(obs, rest, next, text+candidate.line); ok {
			return parts, true
		}
	}
	return nil, false
}

func joinedPartsText(parts []typedLine) string {
	var text strings.Builder
	for _, part := range parts {
		text.WriteString(part.line)
	}
	return text.String()
}

func (j joinedLines) contains(line string) bool {
	for _, part := range j.parts {
		if part.line == line {
			return true
		}
	}
	return false
}

// recoverJoined submits a composer that holds joined carrier lines with one
// Enter. It returns an empty verdict when the composer holds no such text, and
// DeliveryOK once the transcript holds every part. included reports whether line
// is one of the parts.
//
// ⚠️ One Enter, ever. The parts belong to different deliveries, so a second
// Enter could answer something nobody meant. Without proof the text stays, and
// the deliveries' own overdue handling makes it visible.
func (c *paneCarrier) recoverJoined(
	ctx context.Context,
	target joinedTarget,
	line string,
	obs ComposerObservation,
) (verdict DeliveryVerdict, why string, included bool) {
	joined, ok := c.joinedLines(target.key, target.sessionID, obs)
	if !ok {
		return "", "", false
	}
	verdict, why = c.submitJoined(ctx, target, joined)
	included = joined.contains(line)
	if verdict != DeliveryOK && !included {
		// This delivery typed nothing: its reason must not read as an uncertain
		// delivery of its own line.
		why += " (no keystroke sent for this delivery)"
	}
	glog.V(2).Infof(
		"carrier=joined-lines target=%q parts=%d verdict=%s reason=%q",
		target.name, len(joined.parts), verdict, why,
	)
	return verdict, why, included
}

func (c *paneCarrier) submitJoined(
	ctx context.Context,
	target joinedTarget,
	joined joinedLines,
) (DeliveryVerdict, string) {
	if joined.entered {
		return DeliveryRetry, target.name + " composer holds joined carrier lines and their one " +
			"Enter was already sent — delivery uncertain"
	}
	deliveries, why := c.joinedDeliveries(joined)
	if why != "" {
		return DeliveryRetry, target.name + " composer holds joined carrier lines, " + why +
			" — no Enter sent"
	}
	obs, verdict, why := target.observe()
	if verdict != "" {
		return verdict, why
	}
	if obs.State != ComposerBusy || !obs.Live || !composerHoldsLine(obs, joined.text) {
		return DeliveryRetry, target.name + " changed before the Enter for joined carrier lines (" +
			describeComposer(obs) + ") — no Enter sent"
	}
	// ⚠️ Every answer in the text is re-read against its card directly before the
	// Enter: the text cannot be split, so one answer that no longer waits blocks
	// all of it.
	for i, part := range joined.parts {
		if !c.submitAnswerStillWaiting(ctx, deliveries[i], part.bare) {
			return DeliveryRetry, target.name + " composer holds joined carrier lines, one answer " +
				"no longer waits for delivery — no Enter sent"
		}
	}
	if verdict, why := target.verify(); verdict != "" {
		return verdict, why
	}
	if refusal := c.claimJoinedEnter(ctx, target.key, joined); refusal != "" {
		return DeliveryRetry, target.name + " composer holds joined carrier lines, " + refusal
	}
	if err := target.enter(); err != nil {
		glog.V(2).Infof("carrier=joined-enter target=%q error=%v", target.name, err)
	}
	if !c.waitForJoined(ctx, deliveries) {
		return DeliveryRetry, target.name + " got the one Enter for joined carrier lines, but " +
			"the transcript does not show them — delivery uncertain"
	}
	c.forgetJoined(ctx, target.key, joined)
	return DeliveryOK, "joined carrier lines in " + target.name + " submitted with one Enter"
}

// joinedDeliveries rebuilds the delivery of every part, or says why the text must
// not be submitted.
func (c *paneCarrier) joinedDeliveries(joined joinedLines) ([]*PaneDelivery, string) {
	deliveries := make([]*PaneDelivery, 0, len(joined.parts))
	for _, part := range joined.parts {
		if strings.HasPrefix(part.line, "/") {
			// Joined with other text a command would run with that text as its
			// arguments, or not run at all.
			return nil, "one is a slash command"
		}
		markerID, markerStamp := cardFromRenderedLine(part.line)
		storeItemID, answerStamp := part.storeItemID, ""
		if storeItemID == "" {
			storeItemID = markerID
		}
		// An answer without an answer id is tied to its card's current answer by
		// the answered-at stamp in its line, as in submitStranded.
		if part.answerID == "" {
			answerStamp = markerStamp
		}
		if storeItemID == "" && !part.bare {
			return nil, "one answer names no card"
		}
		delivery := &PaneDelivery{
			SessionID:          part.sessionID,
			StoreItemID:        storeItemID,
			AnswerID:           part.answerID,
			AnswerStamp:        answerStamp,
			PendingLine:        part.line,
			PendingAt:          part.at,
			HasPendingAt:       part.hasAt,
			PendingAtSessionID: part.atSessionID,
			PendingAtTime:      part.atTime,
		}
		if c.holdsLine(delivery, part.line, delivery.since()) {
			return nil, "one already reached the session"
		}
		deliveries = append(deliveries, delivery)
	}
	return deliveries, ""
}

// claimJoinedEnter takes the one Enter for the joined text and records it as sent
// on the typed-line record before it is sent. It returns why no Enter may be sent,
// or "" when the caller may send it.
//
// ⚠️ The check and the mark are one step under the lock. Two session ids of one
// continued session hold separate typing turns, so two deliveries can both have
// seen an Enter that was not sent yet.
//
// ⚠️ The answers' submit intents get no mark of their own. Several writes cannot
// be one step, and a mark left by a failed one would name an Enter that never
// happened. Nothing needs them: the record alone decides about a joined text, and
// a restored intent that left the composer already reads as uncertain.
func (c *paneCarrier) claimJoinedEnter(
	ctx context.Context,
	key int,
	joined joinedLines,
) string {
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	typed := c.typed[key]
	if !typed.holdsUnentered(joined) {
		// Not "no Enter sent": the other delivery sent it, and these lines may
		// have landed with it.
		return "another delivery took their one Enter — waiting for the transcript"
	}
	typed.joinEntered = true
	if err := c.storeTyped(ctx, key, typed); err != nil {
		glog.V(2).Infof("carrier=record-joined-enter key=%d error=%v", key, err)
		return "the Enter could not be recorded — no Enter sent"
	}
	c.typed[key] = typed
	return ""
}

// forgetJoined drops the submitted text from the typed-line record.
//
// ⚠️ One step under the lock, the durable write included. Another id of the same
// session can type its next line as soon as the text left the composer; that
// newer record stays and only loses the submitted lines.
func (c *paneCarrier) forgetJoined(ctx context.Context, key int, joined joinedLines) {
	c.typedMu.Lock()
	defer c.typedMu.Unlock()
	typed, ok := c.typed[key]
	if !ok {
		return
	}
	if typed.joinEntered {
		// Still the claimed record: nothing was typed since.
		delete(c.typed, key)
		if c.typedLines == nil {
			return
		}
		if err := c.typedLines.ClearTypedLine(ctx, key); err != nil {
			glog.V(2).Infof("carrier=clear-joined key=%d error=%v", key, err)
		}
		return
	}
	var earlier []typedLine
	for _, line := range typed.earlier {
		if !joined.contains(line.line) {
			earlier = append(earlier, line)
		}
	}
	typed.earlier = earlier
	c.typed[key] = typed
	c.persistTyped(ctx, key, typed)
}

// holdsUnentered reports whether the record still names every part of the joined
// text and its Enter was not sent. A record without the parts means another
// delivery submitted the text in the meantime.
func (t typedLine) holdsUnentered(joined joinedLines) bool {
	if t.joinEntered {
		return false
	}
	known := map[string]struct{}{t.line: {}}
	for _, earlier := range t.earlier {
		known[earlier.line] = struct{}{}
	}
	for _, part := range joined.parts {
		if _, ok := known[part.line]; !ok {
			return false
		}
	}
	return true
}

// waitForJoined polls until the transcript holds every part.
func (c *paneCarrier) waitForJoined(ctx context.Context, deliveries []*PaneDelivery) bool {
	for i := 0; i < c.submitWaitPolls; i++ {
		if ctx.Err() != nil {
			return false
		}
		time.Sleep(c.submitPollInterval)
		landed := true
		for _, delivery := range deliveries {
			landed = landed && c.holdsLine(delivery, delivery.PendingLine, delivery.since())
		}
		if landed {
			return true
		}
	}
	return false
}

// paneRecoverEarlier submits what earlier deliveries left in the pane's composer
// — one stranded line, or several joined ones — and returns the composer re-read
// after it. A verdict ends this delivery's attempt.
func (c *paneCarrier) paneRecoverEarlier(
	ctx context.Context,
	delivery *PaneDelivery,
	pane int,
	line string,
	obs ComposerObservation,
) (ComposerObservation, DeliveryVerdict, string) {
	// ⚠️ The composer holds a line an EARLIER delivery typed and never submitted.
	// Submit it first. Refusing it as foreign text blocked the pane for every
	// later send until a human pressed Enter (2026-12-08, pane 3: one stranded
	// wake line, 201 refusals).
	if stranded, ok := c.strandedLine(pane, delivery.SessionID, line, obs); ok {
		if verdict, why := c.submitStranded(ctx, pane, stranded, obs); verdict != DeliveryOK {
			return obs, DeliveryRetry, "earlier carrier line in pane " + strconv.Itoa(pane) +
				" not submitted (" + why + ")"
		}
		return c.writer.ObserveComposer(ctx, pane), "", ""
	}
	verdict, why, included := c.recoverJoined(ctx, joinedTarget{
		key:  pane,
		name: "pane " + strconv.Itoa(pane),
		observe: func() (ComposerObservation, DeliveryVerdict, string) {
			return c.writer.ObserveComposer(ctx, pane), "", ""
		},
		verify: func() (DeliveryVerdict, string) { return "", "" },
		enter:  func() error { return c.writer.SendText(ctx, pane, "\r") },
	}, line, obs)
	if verdict == "" {
		return obs, "", ""
	}
	if verdict == DeliveryOK && !included {
		return c.writer.ObserveComposer(ctx, pane), "", ""
	}
	if verdict == DeliveryOK {
		delivery.clearPending()
	}
	return obs, verdict, why
}

// dtachRecoverJoined is paneRecoverEarlier's joined half for the dtach route.
func (c *paneCarrier) dtachRecoverJoined(
	ctx context.Context,
	key int,
	delivery *PaneDelivery,
	socket string,
	line string,
	obs ComposerObservation,
) (ComposerObservation, DeliveryVerdict, string) {
	name := "dtach session " + shortID(delivery.SessionID)
	observe := func() (ComposerObservation, DeliveryVerdict, string) {
		if verdict, why := c.dtachStateGuard(ctx, delivery.SessionID); verdict != "" {
			return ComposerObservation{}, verdict, why
		}
		fresh, ok := c.dtachComposer(ctx, delivery.SessionID, socket)
		if !ok {
			return fresh, DeliveryRetry, name + " composer is unreadable — no socket write sent"
		}
		return fresh, "", ""
	}
	verdict, why, included := c.recoverJoined(ctx, joinedTarget{
		key:       key,
		sessionID: delivery.SessionID,
		name:      name,
		observe:   observe,
		verify: func() (DeliveryVerdict, string) {
			return c.dtachVerifyBeforeWrite(ctx, delivery.SessionID, socket)
		},
		enter: func() error { return c.dtachDelivery().DtachSendText(ctx, socket, "\r") },
	}, line, obs)
	if verdict == "" {
		return obs, "", ""
	}
	if verdict == DeliveryOK && !included {
		return observe()
	}
	if verdict == DeliveryOK {
		delivery.clearPending()
	}
	return obs, verdict, why
}

// JoinedComposerReader reports whether an observed composer holds a line joined
// with other carrier lines.
//
// ⚠️ It is an optional interface, like PaneComposerObserver: the submit-intent
// reconcile asks it before it calls such a composer someone else's text.
type JoinedComposerReader interface {
	// ComposerHoldsJoinedLine reports whether the composer holds exactly joined
	// carrier lines, line is one of them, and their Enter was not sent yet.
	ComposerHoldsJoinedLine(
		ctx context.Context,
		delivery *PaneDelivery,
		obs ComposerObservation,
		line string,
	) bool
}

var _ JoinedComposerReader = (*paneCarrier)(nil)

// ComposerHoldsJoinedLine implements JoinedComposerReader.
func (c *paneCarrier) ComposerHoldsJoinedLine(
	ctx context.Context,
	delivery *PaneDelivery,
	obs ComposerObservation,
	line string,
) bool {
	c.ensureTypedRestored(ctx)
	joined, ok := c.joinedLines(delivery.Pane, "", obs)
	if !ok {
		joined, ok = c.joinedLines(
			dtachTypedKey(delivery.SessionID), delivery.SessionID, obs,
		)
	}
	return ok && !joined.entered && joined.contains(line)
}
