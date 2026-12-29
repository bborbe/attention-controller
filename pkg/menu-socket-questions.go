// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"regexp"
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
	if reason := validateQuestionAnswers(questions, units); reason != "" {
		return true, DeliveryRefuse, reason
	}
	screen, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture failed: " + err.Error()
	}
	return d.deliverQuestionTabs(ctx, questions, units, sessionID, socket, tty, itemID, screen)
}

// validateQuestionAnswers validates every question's answer before any key is
// sent, so an answer that cannot be keyed on a later tab never leaves the menu
// half-answered with the earlier tabs' keys already typed.
func validateQuestionAnswers(questions []MenuQuestion, units []*Answer) string {
	for i, question := range questions {
		unit := units[i]
		if unit == nil || unit.Kind == "" || unit.Kind == SkipAnswerKind {
			continue
		}
		if unit.Kind != OptionAnswerKind {
			return questionName(question.Tab) + " was answered with " +
				kindOrNothing(unit.Kind) + " — only option picks are delivered on the socket route"
		}
		if _, reason := answerWantedLabels(question, unit); reason != "" {
			return questionName(question.Tab) + ": " + reason
		}
	}
	return ""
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
	return d.sendQuestionKeys(ctx, sessionID, socket, itemID, idx, []string{strconv.Itoa(digit)})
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

// tabStripTabs returns the tab labels the strip draws: the segments between
// its box and arrow glyphs, with the review screen's Submit tab dropped.
func tabStripTabs(strip string) []string {
	fields := strings.FieldsFunc(strip, func(r rune) bool {
		switch r {
		case '←', '→', '☐', '✔', '✓', '☑':
			return true
		}
		return false
	})
	tabs := make([]string, 0, len(fields))
	for _, field := range fields {
		label := normalizeMenuLabel(field)
		if label == "" || strings.EqualFold(label, "Submit") {
			continue
		}
		tabs = append(tabs, label)
	}
	return tabs
}

// tabStripMatches reports whether the strip draws exactly the card's tabs: the
// same labels, no extra and no missing tab, so a menu carrying other questions
// is never answered.
func tabStripMatches(strip string, questions []MenuQuestion) bool {
	tabs := tabStripTabs(strip)
	if len(tabs) != len(questions) {
		return false
	}
	remaining := make(map[string]int, len(tabs))
	for _, tab := range tabs {
		remaining[tab]++
	}
	for _, question := range questions {
		label := normalizeMenuLabel(question.Tab)
		if label == "" || remaining[label] == 0 {
			return false
		}
		remaining[label]--
	}
	return true
}

// tabStripHasTab reports whether the strip draws tab as one of its own tabs
// (not as a substring of another tab's label).
func tabStripHasTab(strip, tab string) bool {
	label := normalizeMenuLabel(tab)
	if label == "" {
		return false
	}
	for _, candidate := range tabStripTabs(strip) {
		if candidate == label {
			return true
		}
	}
	return false
}

// matchQuestion returns the index of the card question the screen shows, or -1
// when the screen is not one of the card's tabs. The screen's tab strip must
// draw exactly the card's tabs, and the shown question text must name exactly
// one card question — a text two questions share is ambiguous and refused.
func matchQuestion(screen MenuScreen, questions []MenuQuestion) int {
	if !tabStripMatches(screen.TabStrip, questions) {
		return -1
	}
	shown := normalizeMenuLabel(screen.Question)
	found := -1
	for i, candidate := range questions {
		if candidate.Payload == "" || candidate.Tab == "" {
			continue
		}
		if shown != normalizeMenuLabel(candidate.Payload) {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = i
	}
	return found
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
// tab: the tab strip draws the tab as one of its own tabs, the question text
// is the question's own, the option rows match its labels, the menu is
// untouched and the footer is expected.
func verifyQuestionScreen(
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
	allowProgress bool,
) string {
	if screen.TabStrip == "" {
		return "menu shows no tab strip — not the card's multi-question menu"
	}
	if !tabStripHasTab(screen.TabStrip, question.Tab) {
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

// isReviewScreen reports whether the captured lines carry the multi-question
// review screen's title: a line whose trimmed text is "Review your answers"
// (optionally followed by more words on that title line).
func isReviewScreen(screen MenuScreen) bool {
	for _, line := range screen.Lines {
		trimmed := strings.ToLower(strings.TrimSpace(line))
		if trimmed == "review your answers" ||
			strings.HasPrefix(trimmed, "review your answers ") {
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

// verifyReviewScreen checks the review screen is the card's own: the review
// title, the review footer ("enter to confirm", never a question's footer),
// every answered question's chosen labels on that question's own numbered
// review row (a word in the title, the footer or another question's row does
// not count), and no answer on a skipped or unanswered question's own row.
func verifyReviewScreen(
	screen MenuScreen,
	questions []MenuQuestion,
	units []*Answer,
) string {
	if !isReviewScreen(screen) {
		return "menu is not the review screen"
	}
	if footer := strings.ToLower(screen.Footer); !strings.Contains(footer, "enter to confirm") {
		return "menu footer " + strconv.Quote(screen.Footer) + " is not the review screen's"
	}
	rows := reviewAnswerRows(screen.Lines)
	for i, question := range questions {
		unit := units[i]
		row, ok := questionReviewRow(rows, question)
		if unit == nil || unit.Kind != OptionAnswerKind {
			if reason := verifySkippedReviewRow(question, row, ok); reason != "" {
				return reason
			}
			continue
		}
		if !ok {
			return "review screen shows no row for " + questionName(question.Tab) +
				"; nothing submitted"
		}
		if reason := verifyAnsweredReviewRow(question, unit, row); reason != "" {
			return reason
		}
	}
	return ""
}

// verifySkippedReviewRow refuses a review screen that names an answer for a
// skipped question.
func verifySkippedReviewRow(question MenuQuestion, row reviewAnswerRow, found bool) string {
	if !found {
		return ""
	}
	for _, label := range question.Labels {
		if containsMenuLabel(row.text, label) {
			return "review screen shows an answer for the skipped " +
				questionName(question.Tab) + " (" + strconv.Quote(label) +
				"); nothing submitted"
		}
	}
	return ""
}

// verifyAnsweredReviewRow refuses a review row that omits one of the
// question's chosen labels.
func verifyAnsweredReviewRow(
	question MenuQuestion,
	unit *Answer,
	row reviewAnswerRow,
) string {
	labels := unit.Values
	if len(labels) == 0 {
		labels = []string{unit.Value}
	}
	for _, label := range labels {
		if !containsMenuLabel(row.text, label) {
			return "review screen does not show " + questionName(question.Tab) +
				"'s answer " + strconv.Quote(label) + "; nothing submitted"
		}
	}
	return ""
}

// reviewAnswerRow is one numbered row of the review screen.
type reviewAnswerRow struct {
	// text is the row without its leading number, normalized.
	text string
}

// reviewAnswerRowRe matches a numbered review row ("1. Tab: label" or
// "1. [✔] label").
var reviewAnswerRowRe = regexp.MustCompile(`^\s*\d+\.\s+(.*)$`)

// reviewAnswerRows returns the review screen's numbered rows.
func reviewAnswerRows(lines []string) []reviewAnswerRow {
	rows := make([]reviewAnswerRow, 0, len(lines))
	for _, line := range lines {
		if m := reviewAnswerRowRe.FindStringSubmatch(line); m != nil {
			rows = append(rows, reviewAnswerRow{text: normalizeMenuLabel(m[1])})
		}
	}
	return rows
}

// questionReviewRow returns the review row that belongs to question: the row
// prefixed with the question's tab ("<Tab>: ...") on a tabbed menu, or the one
// answer row (not the Submit row) on a single-question menu.
func questionReviewRow(rows []reviewAnswerRow, question MenuQuestion) (reviewAnswerRow, bool) {
	tab := normalizeMenuLabel(question.Tab)
	if tab == "" {
		for _, row := range rows {
			if !isReviewSubmitRow(row.text) {
				return row, true
			}
		}
		return reviewAnswerRow{}, false
	}
	prefix := strings.ToLower(tab) + ":"
	for _, row := range rows {
		if strings.HasPrefix(strings.ToLower(row.text), prefix) {
			return row, true
		}
	}
	return reviewAnswerRow{}, false
}

// isReviewSubmitRow reports whether a review row is the Submit row.
func isReviewSubmitRow(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "submit", "submit answers":
		return true
	}
	return false
}

// containsMenuLabel reports whether text carries label as its own text, not
// inside a longer word (so an answer "red" is not shown by "colored").
func containsMenuLabel(text, label string) bool {
	normalized := normalizeMenuLabel(label)
	if normalized == "" {
		return false
	}
	for start := 0; start < len(text); {
		idx := strings.Index(text[start:], normalized)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(normalized)
		if (pos == 0 || !isLabelWordByte(text[pos-1])) &&
			(end == len(text) || !isLabelWordByte(text[end])) {
			return true
		}
		start = pos + 1
	}
	return false
}

// isLabelWordByte reports whether b is a word byte for label matching.
func isLabelWordByte(b byte) bool {
	return b == '_' ||
		(b >= '0' && b <= '9') ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z')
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
		s.sentText = ""
		if key != "\r" {
			s.sentText = key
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
// no open menu: closed after the route's submit key is delivered, a stray left
// in the composer is cleaned or reported, anything else is a refusal.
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
