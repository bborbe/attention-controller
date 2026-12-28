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
		if isReviewScreen(screen) {
			return d.submitReviewScreen(
				ctx, questions, units, sessionID, socket, tty, itemID, screen,
			)
		}
		if !screen.Open {
			return d.multiClosedOutcome(ctx, sessionID, socket, tty, screen, itemID, answered)
		}
		idx := matchQuestion(screen, questions)
		if idx < 0 {
			return true, DeliveryRefuse, questionMismatchReason(screen, questions, answered)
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
		if !isReviewScreen(next) && matchQuestion(next, questions) == idx {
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
	allowProgress := question.Multi && hasInFlight && st.sentToggles && st.multiQuestion == idx
	if reason := verifyQuestionScreen(screen, question, wanted, allowProgress); reason != "" {
		return true, DeliveryRefuse, reason
	}
	if question.Multi && !skip {
		return d.answerMultiQuestion(
			ctx, sessionID, socket, tty, itemID, idx, screen, question, wanted,
		)
	}
	keys, err := questionKeys(ctx, question, unit, true)
	if err != nil {
		return true, DeliveryRefuse, err.Error()
	}
	return d.sendQuestionKeys(ctx, sessionID, socket, itemID, idx, keys)
}

// sendQuestionKeys sends one question's keys and records the printable digits
// for stray cleanup.
func (d *menuSocketDeliverer) sendQuestionKeys(
	ctx context.Context,
	sessionID, socket, itemID string,
	idx int,
	keys []string,
) (bool, DeliveryVerdict, string) {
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
		return true, DeliveryRefuse, "menu closed before leaving tab " +
			strconv.Quote(question.Tab) + "; nothing more sent"
	}
	if reason := verifyTicks(after, question, wanted); reason != "" {
		return true, DeliveryRefuse, reason
	}
	return false, "", ""
}

// sendToggleDigits sends a multi-select question's toggle digits and records
// them as this question's in-flight progress.
func (d *menuSocketDeliverer) sendToggleDigits(
	ctx context.Context,
	sessionID, socket, itemID string,
	idx int,
	digits []string,
) (bool, DeliveryVerdict, string) {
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

// matchQuestion returns the index of the card question the screen shows, or -1
// when the screen is not one of the card's tabs. The screen's tab strip must
// list every card tab, so a menu carrying other questions is never answered.
func matchQuestion(screen MenuScreen, questions []MenuQuestion) int {
	if screen.TabStrip == "" {
		return -1
	}
	for _, candidate := range questions {
		if candidate.Tab != "" && !strings.Contains(screen.TabStrip, candidate.Tab) {
			return -1
		}
	}
	for i, candidate := range questions {
		if candidate.Payload == "" || candidate.Tab == "" {
			continue
		}
		if normalizeMenuLabel(screen.Question) != normalizeMenuLabel(candidate.Payload) {
			continue
		}
		return i
	}
	return -1
}

// questionMismatchReason names what the screen shows against the card's tabs
// and which tabs were already answered before the screen changed.
func questionMismatchReason(screen MenuScreen, questions []MenuQuestion, answered []string) string {
	tabs := make([]string, 0, len(questions))
	for _, question := range questions {
		tabs = append(tabs, strconv.Quote(question.Tab))
	}
	reason := "menu shows question " + strconv.Quote(screen.Question) +
		" under tab strip " + strconv.Quote(screen.TabStrip) +
		", card has tabs " + strings.Join(tabs, ", ")
	if len(answered) > 0 {
		reason += "; already answered tabs " + strings.Join(answered, ", ") + " — stopped typing"
	}
	return reason
}

// verifyQuestionScreen checks the captured screen is the card's own question
// tab: the tab strip names the tab, the question text is the question's own,
// the option rows match its labels, the menu is untouched and the footer is
// expected.
func verifyQuestionScreen(
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
	allowProgress bool,
) string {
	if screen.TabStrip == "" {
		return "menu shows no tab strip — not the card's multi-question menu"
	}
	if !strings.Contains(screen.TabStrip, question.Tab) {
		return "menu tab strip " + strconv.Quote(screen.TabStrip) +
			" is not the card's tab " + strconv.Quote(question.Tab)
	}
	if normalizeMenuLabel(screen.Question) != normalizeMenuLabel(question.Payload) {
		return "menu shows question " + strconv.Quote(screen.Question) +
			", card has " + strconv.Quote(question.Payload)
	}
	if reason := verifyMenuOptions(screen, question); reason != "" {
		return reason
	}
	if reason := verifyMenuUntouched(screen, question, wanted, allowProgress); reason != "" {
		return reason
	}
	return verifyMenuFooter(screen, question)
}

// isReviewScreen reports whether the captured lines are the multi-question
// review screen ("Review your answers").
func isReviewScreen(screen MenuScreen) bool {
	for _, line := range screen.Lines {
		if strings.Contains(strings.ToLower(line), "review your answers") {
			return true
		}
	}
	return false
}

// reviewSubmitKey returns the key that submits the review screen: the Submit
// row's own digit when it carries one, else Enter for the bare Submit row.
func reviewSubmitKey(screen MenuScreen) (string, bool) {
	text := strings.Join(screen.Lines, "\n")
	if submit := submitRowPattern.FindAllStringSubmatch(text, -1); len(submit) > 0 {
		return submit[len(submit)-1][1], true
	}
	if bareSubmitRowPattern.MatchString(text) {
		return "\r", true
	}
	return "", false
}

// verifyReviewScreen checks the review screen is the card's own: it is the
// review screen and it shows every answered question's chosen labels.
func verifyReviewScreen(
	screen MenuScreen,
	questions []MenuQuestion,
	units []*Answer,
) string {
	if !isReviewScreen(screen) {
		return "menu is not the review screen"
	}
	text := normalizeMenuLabel(strings.Join(screen.Lines, "\n"))
	for i, question := range questions {
		unit := units[i]
		if unit == nil || unit.Kind != OptionAnswerKind {
			continue
		}
		labels := unit.Values
		if len(labels) == 0 {
			labels = []string{unit.Value}
		}
		for _, label := range labels {
			if !strings.Contains(text, normalizeMenuLabel(label)) {
				return "review screen does not show " + questionName(question.Tab) +
					"'s answer " + strconv.Quote(label) + "; nothing submitted"
			}
		}
	}
	return ""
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
	if reason := verifyReviewScreen(screen, questions, units); reason != "" {
		return true, DeliveryRefuse, reason
	}
	key, ok := reviewSubmitKey(screen)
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
		if key != "\r" {
			s.sentText += key
		}
	})
	final, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture after submit failed: " + err.Error()
	}
	if final.Open || isReviewScreen(final) {
		return true, DeliveryRetry, "submitted the review screen in dtach session " +
			shortID(sessionID) + ", but the menu is still open"
	}
	if composer := ComposerText(final.Lines); composer != "" {
		if key == "\r" {
			return true, DeliveryRefuse, "menu closed after submit; prompt holds " +
				strconv.Quote(composer) + " — not ours to delete (not submitted)"
		}
		return true, DeliveryRefuse, d.refuseStray(ctx, sessionID, socket, tty, final, key, itemID)
	}
	return true, DeliveryOK, "answered tabs " + tabNames(questions) +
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
	if final.Open || isReviewScreen(final) {
		return true, DeliveryRetry, "review submit already sent for this card; menu still open"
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
// no open menu: closed after our submit key is delivered, a stray left in the
// composer is cleaned or reported, anything else is a refusal.
func (d *menuSocketDeliverer) multiClosedOutcome(
	ctx context.Context,
	sessionID, socket, tty string,
	screen MenuScreen,
	itemID string,
	answered []string,
) (bool, DeliveryVerdict, string) {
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

// tabNames renders the card's tab labels for a delivery reason.
func tabNames(questions []MenuQuestion) string {
	names := make([]string, 0, len(questions))
	for _, question := range questions {
		names = append(names, strconv.Quote(question.Tab))
	}
	return strings.Join(names, ", ")
}
