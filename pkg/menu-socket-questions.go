// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strconv"
	"strings"
)

// deliverQuestionsRoute runs the multi-question delivery after the session's
// dtach socket is resolved: one attempt at a time, stray cleanup first, then
// the tab-by-tab delivery.
func (d *menuSocketDeliverer) deliverQuestionsRoute(
	ctx context.Context,
	item Item,
	questions []MenuQuestion,
	sessionID, socket, itemID string,
) (bool, DeliveryVerdict, string) {
	if !d.beginAttempt(sessionID) {
		return true, DeliveryRetry, "paused between socket attempts for session " +
			shortID(sessionID)
	}
	tty := d.writer.SessionTTY(ctx, sessionID)
	if handled, verdict, reason := d.cleanStrayBeforeDelivery(
		ctx, sessionID, socket, tty,
	); handled {
		return true, verdict, reason
	}
	return d.deliverQuestions(ctx, item, questions, sessionID, socket, tty, itemID)
}

// deliverQuestions answers a menu with two or more questions (tabs): every
// tab's screen is verified before its keys are sent, the review screen is
// submitted once, and the menu closing is confirmed.
func (d *menuSocketDeliverer) deliverQuestions(
	ctx context.Context,
	item Item,
	questions []MenuQuestion,
	sessionID, socket, tty, itemID string,
) (bool, DeliveryVerdict, string) {
	units := menuUnits(questions, item.Answers, item.Answer)
	if len(units) != len(questions) {
		return true, DeliveryRefuse, "answer does not pair with the menu's questions"
	}
	if allAbsentOrSkip(units) {
		return true, DeliveryRefuse,
			"every question was skipped or left unanswered — nothing to deliver"
	}
	if reason := d.matcher.ValidateAnswers(questions, units); reason != "" {
		return true, DeliveryRefuse, reason
	}
	screen, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture failed: " + err.Error()
	}
	return d.deliverQuestionTabs(ctx, questions, units, sessionID, socket, tty, itemID, screen)
}

// deliverQuestionTabs walks the card's tabs: each captured screen is matched to
// one of the card's questions, verified, and answered; the loop ends on the
// review screen, a refusal, or a retry when the screen did not advance.
func (d *menuSocketDeliverer) deliverQuestionTabs(
	ctx context.Context,
	questions []MenuQuestion,
	units []*Answer,
	sessionID, socket, tty, itemID string,
	screen MenuScreen,
) (bool, DeliveryVerdict, string) {
	answered := make([]string, 0, len(questions))
	for step := 0; step <= len(questions); step++ {
		if err := ctx.Err(); err != nil {
			return true, DeliveryRetry, "context cancelled while answering the menu"
		}
		if d.matcher.IsReviewScreen(screen) {
			return d.submitReviewScreen(
				ctx, questions, units, sessionID, socket, tty, itemID, screen,
			)
		}
		if !screen.Open {
			return d.multiClosedOutcome(ctx, sessionID, socket, tty, screen, itemID, answered)
		}
		idx := d.matcher.MatchQuestion(screen, questions)
		if idx < 0 {
			return true, DeliveryRefuse, d.matcher.MismatchReason(screen, questions, answered)
		}
		if handled, verdict, reason := d.answerQuestionTab(
			ctx, sessionID, socket, tty, itemID, idx, screen, questions[idx], units[idx],
		); handled {
			return true, verdict, reason
		}
		answered = append(answered, strconv.Quote(questions[idx].Tab))
		next, err := d.capturer.Capture(ctx, sessionID, socket, tty)
		if err != nil {
			return true, DeliveryRetry, "menu capture after question keys failed: " + err.Error()
		}
		if !d.matcher.IsReviewScreen(next) && d.matcher.MatchQuestion(next, questions) == idx {
			return true, DeliveryRetry, "answered tab " + strconv.Quote(questions[idx].Tab) +
				" in dtach session " + shortID(sessionID) + ", but the menu is still on it"
		}
		screen = next
	}
	return true, DeliveryRetry, "menu did not reach the review screen after answering every tab"
}

// answerQuestionTab verifies the screen shows the question's own tab and sends
// its keys: a skipped or unanswered question is a single Tab, an option pick
// sends its digit (and Tab after a multi-select question's toggles).
func (d *menuSocketDeliverer) answerQuestionTab(
	ctx context.Context,
	sessionID, socket, tty, itemID string,
	idx int,
	screen MenuScreen,
	question MenuQuestion,
	unit *Answer,
) (bool, DeliveryVerdict, string) {
	skip := unit == nil || unit.Kind == "" || unit.Kind == SkipAnswerKind
	if !skip && unit.Kind != OptionAnswerKind {
		return true, DeliveryRefuse, questionName(question.Tab) + " was answered with " +
			kindOrNothing(unit.Kind) + " — only option picks are delivered on the socket route"
	}
	wanted := []string(nil)
	if !skip {
		resolved, reason := answerWantedLabels(question, unit)
		if reason != "" {
			return true, DeliveryRefuse, questionName(question.Tab) + ": " + reason
		}
		wanted = resolved
	}
	st, hasInFlight := d.inFlightState(sessionID, itemID)
	allowProgress := hasInFlight && tabAnswered(st, idx) ||
		(question.Multi && hasInFlight && st.sentToggles && st.multiQuestion == idx)
	// A retry whose screen still shows a single-select tab this route already
	// answered (the live screen marks the chosen option with a trailing check
	// mark, parsed as Ticked): only the advance key is sent. A tick this
	// attempt did not give is refused as half answered (see
	// VerifyQuestionScreen below); a screen without the tick is answered again
	// by the normal path.
	if !skip && !question.Multi && hasInFlight && tabAnswered(st, idx) &&
		menuRowTicked(screen, question, wanted[0]) {
		return d.continueSingleAnsweredTab(ctx, socket, screen, question, wanted)
	}
	if reason := d.matcher.VerifyQuestionScreen(screen, question, wanted, allowProgress); reason != "" {
		return true, DeliveryRefuse, reason
	}
	if question.Multi && !skip {
		return d.answerMultiQuestion(
			ctx, sessionID, socket, tty, itemID, idx, screen, question, wanted,
		)
	}
	if skip {
		return d.sendQuestionKeys(ctx, sessionID, socket, itemID, idx, []string{"\t"})
	}
	// The digit is read off the verified screen row, as the single-question
	// route does, so a key can never name a row the screen does not draw.
	digit, ok := digitFor(screen, question, wanted[0])
	if !ok {
		return true, DeliveryRefuse, "menu row for " + strconv.Quote(wanted[0]) + " not found"
	}
	if digit < 1 || digit > 9 {
		return true, DeliveryRefuse, "menu row for " + strconv.Quote(wanted[0]) +
			" has digit " + strconv.Itoa(digit) + " outside 1-9; nothing sent"
	}
	handled, verdict, reason := d.sendQuestionKeys(
		ctx, sessionID, socket, itemID, idx, []string{strconv.Itoa(digit)},
	)
	if !handled && verdict == "" {
		d.recordAnsweredTab(sessionID, itemID, idx)
	}
	return handled, verdict, reason
}

// continueSingleAnsweredTab advances past a single-select tab this route
// already answered when the screen still shows it with the card's own answer
// ticked: only the advance key is sent.
func (d *menuSocketDeliverer) continueSingleAnsweredTab(
	ctx context.Context,
	socket string,
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
) (bool, DeliveryVerdict, string) {
	if reason := d.matcher.VerifyQuestionScreen(screen, question, wanted, true); reason != "" {
		return true, DeliveryRefuse, reason
	}
	if err := d.send(ctx, socket, "\t"); err != nil {
		return true, DeliveryRetry, "send Tab into dtach socket failed: " + err.Error()
	}
	return false, "", ""
}

// sendQuestionKeys sends one question's keys and records the printable digits
// of THIS step for stray cleanup. sentText is reset at the step's start: only
// the text typed for the current step can be left in the composer when the
// menu closes mid-flow, never the digits an earlier tab already consumed.
func (d *menuSocketDeliverer) sendQuestionKeys(
	ctx context.Context,
	sessionID, socket, itemID string,
	idx int,
	keys []string,
) (bool, DeliveryVerdict, string) {
	d.resetStepText(sessionID, itemID)
	for _, key := range keys {
		if err := d.send(ctx, socket, key); err != nil {
			return true, DeliveryRetry, "send key into dtach socket failed: " + err.Error()
		}
		if key == "\t" || key == "\r" {
			continue
		}
		d.updateInFlight(sessionID, itemID, false, func(s *menuInFlight) {
			s.sentSingle = true
			s.multiQuestion = idx
			s.sentText += key
		})
	}
	return false, "", ""
}

// resetStepText clears the printable text recorded for the previous step, so
// stray cleanup only ever compares the composer against the current step's keys.
func (d *menuSocketDeliverer) resetStepText(sessionID, itemID string) {
	d.updateInFlight(sessionID, itemID, false, func(s *menuInFlight) {
		s.sentText = ""
	})
}

// answerMultiQuestion toggles the wanted boxes of a multi-select question
// without re-toggling a box an earlier attempt already ticked, verifies exactly
// the wanted boxes are ticked, and sends Tab to leave the question for the next
// tab or the review screen.
func (d *menuSocketDeliverer) answerMultiQuestion(
	ctx context.Context,
	sessionID, socket, tty, itemID string,
	idx int,
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
) (bool, DeliveryVerdict, string) {
	missing, refuse := missingToggleDigits(screen, question, wanted)
	if refuse != "" {
		return true, DeliveryRefuse, refuse
	}
	if handled, verdict, reason := d.toggleQuestionBoxes(
		ctx, sessionID, socket, tty, itemID, idx, question, wanted, missing,
	); handled {
		return true, verdict, reason
	}
	if err := d.send(ctx, socket, "\t"); err != nil {
		return true, DeliveryRetry, "send Tab into dtach socket failed: " + err.Error()
	}
	d.recordAnsweredTab(sessionID, itemID, idx)
	return false, "", ""
}

// toggleQuestionBoxes sends the missing wanted toggles, captures the menu and
// requires exactly the wanted boxes ticked.
func (d *menuSocketDeliverer) toggleQuestionBoxes(
	ctx context.Context,
	sessionID, socket, tty, itemID string,
	idx int,
	question MenuQuestion,
	wanted, missing []string,
) (bool, DeliveryVerdict, string) {
	if len(missing) == 0 {
		return false, "", ""
	}
	if handled, verdict, reason := d.sendToggleDigits(
		ctx, sessionID, socket, itemID, idx, missing,
	); handled {
		return true, verdict, reason
	}
	after, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture after toggles failed: " + err.Error()
	}
	if !after.Open {
		st, _ := d.inFlightState(sessionID, itemID)
		return true, DeliveryRefuse,
			d.refuseStray(ctx, sessionID, socket, tty, after, st.sentText, itemID)
	}
	if reason := verifyTicks(after, question, wanted); reason != "" {
		return true, DeliveryRefuse, reason
	}
	return false, "", ""
}

// sendToggleDigits sends a multi-select question's toggle digits and records
// them as this question's in-flight progress. sentText is reset at the step's
// start so a mid-flow menu close cleans only this step's toggles.
func (d *menuSocketDeliverer) sendToggleDigits(
	ctx context.Context,
	sessionID, socket, itemID string,
	idx int,
	digits []string,
) (bool, DeliveryVerdict, string) {
	d.resetStepText(sessionID, itemID)
	for _, digit := range digits {
		if err := d.send(ctx, socket, digit); err != nil {
			return true, DeliveryRetry, "send toggle into dtach socket failed: " + err.Error()
		}
		d.updateInFlight(sessionID, itemID, true, func(s *menuInFlight) {
			s.sentToggles = true
			s.multiQuestion = idx
			s.sentText += digit
		})
	}
	return false, "", ""
}

// submitReviewScreen submits the review screen once and confirms the menu
// closed. A retry after the submit key was already sent never sends it twice.
func (d *menuSocketDeliverer) submitReviewScreen(
	ctx context.Context,
	questions []MenuQuestion,
	units []*Answer,
	sessionID, socket, tty, itemID string,
	screen MenuScreen,
) (bool, DeliveryVerdict, string) {
	if reason := d.matcher.VerifyReviewScreen(screen, questions, units); reason != "" {
		return true, DeliveryRefuse, reason
	}
	key, ok := d.matcher.ReviewSubmitKey(screen)
	if !ok {
		return true, DeliveryRefuse, "review screen shows no Submit row; nothing submitted"
	}
	st, hasInFlight := d.inFlightState(sessionID, itemID)
	if hasInFlight && st.sentSubmit {
		return d.confirmReviewClosed(ctx, sessionID, socket, tty, itemID, st)
	}
	if err := d.send(ctx, socket, key); err != nil {
		return true, DeliveryRetry, "send submit into dtach socket failed: " + err.Error()
	}
	d.updateInFlight(sessionID, itemID, false, func(s *menuInFlight) {
		s.sentSubmit = true
		s.sentText = ""
		if key != "\r" {
			s.sentText = key
		}
	})
	final, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture after submit failed: " + err.Error()
	}
	if final.Open || d.matcher.IsReviewScreen(final) {
		return true, DeliveryRetry, "submitted the review screen in dtach session " +
			shortID(sessionID) + ", but the menu is still open"
	}
	if !hasPromptLine(final.Lines) {
		return true, DeliveryRetry,
			"menu capture after submit shows no menu and no prompt — retrying"
	}
	if composer := ComposerText(final.Lines); composer != "" {
		if key == "\r" {
			return true, DeliveryRefuse, "menu closed after submit; prompt holds " +
				strconv.Quote(composer) + " — not ours to delete (not submitted)"
		}
		return true, DeliveryRefuse, d.refuseStray(ctx, sessionID, socket, tty, final, key, itemID)
	}
	return true, DeliveryOK, "answered tabs " + d.matcher.TabNames(questions) +
		" in dtach session " + shortID(sessionID) + "; menu closed"
}

// confirmReviewClosed checks a retry whose review-screen submit key was already
// sent: it never sends a second submit.
func (d *menuSocketDeliverer) confirmReviewClosed(
	ctx context.Context,
	sessionID, socket, tty, itemID string,
	st menuInFlight,
) (bool, DeliveryVerdict, string) {
	final, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture after submit failed: " + err.Error()
	}
	if final.Open || d.matcher.IsReviewScreen(final) {
		return true, DeliveryRetry, "review submit already sent for this card; menu still open"
	}
	if !hasPromptLine(final.Lines) {
		return true, DeliveryRetry,
			"menu capture after submit shows no menu and no prompt — retrying"
	}
	if composer := ComposerText(final.Lines); composer != "" {
		return true, DeliveryRefuse, d.refuseStray(
			ctx, sessionID, socket, tty, final, st.sentText, itemID,
		)
	}
	return true, DeliveryOK, "answered the menu in dtach session " +
		shortID(sessionID) + "; menu closed"
}

// multiClosedOutcome classifies a capture of a multi-question menu that shows
// no open menu: closed after the route's submit key is delivered, a stray left
// in the composer is cleaned or reported, anything else is a refusal.
func (d *menuSocketDeliverer) multiClosedOutcome(
	ctx context.Context,
	sessionID, socket, tty string,
	screen MenuScreen,
	itemID string,
	answered []string,
) (bool, DeliveryVerdict, string) {
	// ⚠️ A capture with neither a menu nor the input prompt is a partial repaint
	// (measured live: a 6-byte repaint of the 2.1.358 screen), not a closed
	// menu: retry so the job's bounded cycles decide, never settle failed on it.
	if !hasPromptLine(screen.Lines) {
		return true, DeliveryRetry,
			"menu capture shows no menu and no prompt — retrying"
	}
	st, hasInFlight := d.inFlightState(sessionID, itemID)
	composer := ComposerText(screen.Lines)
	if hasInFlight && st.sentSubmit && composer == "" {
		return true, DeliveryOK, "menu closed after submit in dtach session " +
			shortID(sessionID)
	}
	if hasInFlight && composer != "" {
		return true, DeliveryRefuse, d.refuseStray(
			ctx, sessionID, socket, tty, screen, st.sentText, itemID,
		)
	}
	reason := "session " + shortID(sessionID) +
		" shows no open menu — answered in the terminal or closed"
	if len(answered) > 0 {
		reason += " after answering tabs " + strings.Join(answered, ", ")
	}
	return true, DeliveryRefuse, reason
}
