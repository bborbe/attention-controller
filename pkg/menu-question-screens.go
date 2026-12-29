// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

//counterfeiter:generate -o ../mocks/question-screen-matcher.go --fake-name QuestionScreenMatcher . QuestionScreenMatcher

// QuestionScreenMatcher pairs captured multi-question menu screens to the
// card's questions and verifies each screen and the review screen before any
// key is sent.
type QuestionScreenMatcher interface {
	// ValidateAnswers validates every question's answer before any key is sent.
	ValidateAnswers(questions []MenuQuestion, units []*Answer) string
	// MatchQuestion returns the index of the card question the screen shows, or
	// -1 when the screen is not one of the card's tabs.
	MatchQuestion(screen MenuScreen, questions []MenuQuestion) int
	// MismatchReason names what the screen shows against the card's tabs and
	// which tabs were already answered before the screen changed.
	MismatchReason(screen MenuScreen, questions []MenuQuestion, answered []string) string
	// VerifyQuestionScreen checks the captured screen is the card's own question
	// tab: the tab strip draws the tab as one of its own tabs, the question text
	// is the question's own, the option rows match its labels, the menu is
	// untouched and the footer is expected.
	VerifyQuestionScreen(
		screen MenuScreen,
		question MenuQuestion,
		wanted []string,
		allowProgress bool,
	) string
	// IsReviewScreen reports whether the captured screen is the review screen:
	// the old layout's "Review your answers" title, or the live layout's
	// numbered "Submit answers" option row.
	IsReviewScreen(screen MenuScreen) bool
	// ReviewSubmitKey returns the key that submits the review screen: the
	// Submit row's own digit when it carries one, else Enter for the bare row.
	ReviewSubmitKey(screen MenuScreen) (string, bool)
	// VerifyReviewScreen checks the review screen is the card's own: the review
	// title, the review footer ("enter to confirm", never a question's footer),
	// every answered question's chosen labels on that question's own numbered
	// review row (a word in the title, the footer or another question's row does
	// not count), and no answer on a skipped or unanswered question's own row.
	VerifyReviewScreen(screen MenuScreen, questions []MenuQuestion, units []*Answer) string
	// TabNames renders the card's tab labels for a delivery reason.
	TabNames(questions []MenuQuestion) string
}

// NewQuestionScreenMatcher creates the default QuestionScreenMatcher.
func NewQuestionScreenMatcher() QuestionScreenMatcher {
	return &questionScreenMatcher{}
}

// questionScreenMatcher is the default QuestionScreenMatcher.
type questionScreenMatcher struct{}

// ValidateAnswers validates every question's answer before any key is sent, so
// an answer that cannot be keyed on a later tab never leaves the menu
// half-answered with the earlier tabs' keys already typed.
func (m *questionScreenMatcher) ValidateAnswers(questions []MenuQuestion, units []*Answer) string {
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

// MatchQuestion returns the index of the card question the screen shows, or -1
// when the screen is not one of the card's tabs. The screen's tab strip must
// draw exactly the card's tabs, and the shown question text must name exactly
// one card question — a text two questions share is ambiguous and refused.
func (m *questionScreenMatcher) MatchQuestion(screen MenuScreen, questions []MenuQuestion) int {
	if !m.tabStripMatches(screen.TabStrip, questions) {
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

// MismatchReason names what the screen shows against the card's tabs and which
// tabs were already answered before the screen changed.
func (m *questionScreenMatcher) MismatchReason(
	screen MenuScreen,
	questions []MenuQuestion,
	answered []string,
) string {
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

// VerifyQuestionScreen checks the captured screen is the card's own question
// tab: the tab strip draws the tab as one of its own tabs, the question text
// is the question's own, the option rows match its labels, the menu is
// untouched and the footer is expected.
func (m *questionScreenMatcher) VerifyQuestionScreen(
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
	allowProgress bool,
) string {
	if screen.TabStrip == "" {
		return "menu shows no tab strip — not the card's multi-question menu"
	}
	if !m.tabStripHasTab(screen.TabStrip, question.Tab) {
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
		if strings.Contains(reason, "ticked option") {
			return "menu is half answered: tab " + strconv.Quote(question.Tab) +
				" already shows an answer this attempt did not give — answer it in the pane"
		}
		return reason
	}
	return verifyMenuFooter(screen, question)
}

// IsReviewScreen reports whether the captured screen is the review screen: a
// line whose trimmed text is "Review your answers" (the old layout), or a
// numbered "Submit answers" option row (the live 2.1.358 layout, which draws
// the answers as "<Tab>: <answer>" rows and the Submit answers / Cancel rows
// as options, with no title).
func (m *questionScreenMatcher) IsReviewScreen(screen MenuScreen) bool {
	for _, line := range screen.Lines {
		trimmed := strings.ToLower(strings.TrimSpace(line))
		if trimmed == "review your answers" ||
			strings.HasPrefix(trimmed, "review your answers ") {
			return true
		}
	}
	for _, option := range screen.Options {
		if strings.EqualFold(strings.TrimSpace(option.Label), "Submit answers") {
			return true
		}
	}
	return false
}

// ReviewSubmitKey returns the key that submits the review screen: the Submit
// row's own digit when it carries one, else Enter for the bare Submit row.
func (m *questionScreenMatcher) ReviewSubmitKey(screen MenuScreen) (string, bool) {
	text := strings.Join(screen.Lines, "\n")
	if submit := submitRowPattern.FindAllStringSubmatch(text, -1); len(submit) > 0 {
		return submit[len(submit)-1][1], true
	}
	if bareSubmitRowPattern.MatchString(text) {
		return "\r", true
	}
	return "", false
}

// VerifyReviewScreen checks the review screen is the card's own: the review
// footer, every answered question's chosen labels on that question's own
// review row (a word in the title, the footer or another question's row does
// not count), and no answer on a skipped or unanswered question's own row.
// The live 2.1.358 layout is checked strictly: numbered "Submit answers" /
// "Cancel" options only, one "<Tab>: <answer>" row per card tab and no other
// content; a row that does not match the card refuses as half answered.
func (m *questionScreenMatcher) VerifyReviewScreen(
	screen MenuScreen,
	questions []MenuQuestion,
	units []*Answer,
) string {
	if !m.IsReviewScreen(screen) {
		return "menu is not the review screen"
	}
	// The old review layout draws "enter to confirm"; the live 2.1.358 review
	// screen is an ordinary single-select menu ("enter to select").
	footer := strings.ToLower(screen.Footer)
	if !strings.Contains(footer, "to navigate") || !strings.Contains(footer, "esc to cancel") ||
		(!strings.Contains(footer, "enter to confirm") &&
			!strings.Contains(footer, "enter to select")) {
		return "menu footer " + strconv.Quote(screen.Footer) + " is not the review screen's"
	}
	if m.isLegacyReviewScreen(screen) {
		return m.verifyReviewRows(screen.Lines, questions, units)
	}
	return m.verifyLiveReviewScreen(screen, questions, units)
}

// isLegacyReviewScreen reports whether the screen carries the old layout's
// "Review your answers" title.
func (m *questionScreenMatcher) isLegacyReviewScreen(screen MenuScreen) bool {
	for _, line := range screen.Lines {
		trimmed := strings.ToLower(strings.TrimSpace(line))
		if trimmed == "review your answers" ||
			strings.HasPrefix(trimmed, "review your answers ") {
			return true
		}
	}
	return false
}

// verifyReviewRows checks each card question's review row against its answer.
func (m *questionScreenMatcher) verifyReviewRows(
	lines []string,
	questions []MenuQuestion,
	units []*Answer,
) string {
	for i, question := range questions {
		unit := units[i]
		row, ok := m.questionReviewRow(lines, question)
		if unit == nil || unit.Kind != OptionAnswerKind {
			if reason := m.verifySkippedReviewRow(question, row, ok); reason != "" {
				return reason
			}
			continue
		}
		if !ok {
			return "review screen shows no row for " + questionName(question.Tab) +
				"; nothing submitted"
		}
		if reason := m.verifyAnsweredReviewRow(question, unit, row); reason != "" {
			return reason
		}
	}
	return ""
}

// verifyLiveReviewScreen checks the live 2.1.358 review screen: the options
// are only the review's action rows (Submit answers, Cancel), the lines
// between the tab strip and the Submit answers row are exactly one
// "<Tab>: <answer>" row per card tab, and each answered row matches the card's
// answer exactly. Anything else is a half-answered menu and is refused.
func (m *questionScreenMatcher) verifyLiveReviewScreen(
	screen MenuScreen,
	questions []MenuQuestion,
	units []*Answer,
) string {
	if reason := m.verifyReviewActionRows(screen); reason != "" {
		return reason
	}
	stripLine, submitLine, reason := reviewBlockBounds(screen.Lines)
	if reason != "" {
		return reason
	}
	if reason := m.verifyReviewAnswerBlock(
		screen.Lines, stripLine, submitLine, questions,
	); reason != "" {
		return reason
	}
	return m.verifyReviewAnswerRows(screen.Lines, questions, units)
}

// verifyReviewActionRows refuses a review screen that carries a question
// option row: the live review screen draws only Submit answers and Cancel.
func (m *questionScreenMatcher) verifyReviewActionRows(screen MenuScreen) string {
	for _, option := range screen.Options {
		label := strings.TrimSpace(option.Label)
		if !strings.EqualFold(label, "Submit answers") &&
			!strings.EqualFold(label, "Cancel") {
			return "review screen carries a question option row " + strconv.Quote(label) +
				"; nothing submitted"
		}
	}
	return ""
}

// reviewBlockBounds returns the tab strip line and the Submit answers line
// that bound the live review screen's answer rows.
func reviewBlockBounds(lines []string) (stripLine, submitLine int, reason string) {
	submitLine = -1
	for i, line := range lines {
		if isReviewSubmitOptionLine(line) {
			submitLine = i
			break
		}
	}
	if submitLine < 0 {
		return -1, -1, "review screen shows no Submit answers row; nothing submitted"
	}
	stripLine = -1
	for i := 0; i < submitLine; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "Ask") && hasSubmitTab(trimmed) {
			stripLine = i
		}
	}
	if stripLine < 0 {
		return -1, -1, "review screen shows no tab strip; nothing submitted"
	}
	return stripLine, submitLine, ""
}

// verifyReviewAnswerBlock checks the lines between the strip and the Submit
// answers row are exactly one "<Tab>: <answer>" row per card tab and nothing
// else.
func (m *questionScreenMatcher) verifyReviewAnswerBlock(
	lines []string,
	stripLine, submitLine int,
	questions []MenuQuestion,
) string {
	known := map[string]bool{}
	for _, question := range questions {
		if tab := strings.ToLower(normalizeMenuLabel(question.Tab)); tab != "" {
			known[tab] = true
		}
	}
	seen := map[string]int{}
	for i := stripLine + 1; i < submitLine; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		tab, value, ok := reviewTabRowSplit(trimmed)
		if !ok || !known[tab] {
			return "review screen shows unexpected content " + strconv.Quote(trimmed) +
				"; nothing submitted"
		}
		if seen[tab] > 0 {
			return "review screen shows more than one row for " + strconv.Quote(tab) +
				"; nothing submitted"
		}
		seen[tab]++
		if value == "" {
			return "review screen shows an empty answer for " + strconv.Quote(tab) +
				"; nothing submitted"
		}
	}
	return ""
}

// verifyReviewAnswerRows checks each answered question's review row against
// the card's answer; a row that shows something else is half answered.
func (m *questionScreenMatcher) verifyReviewAnswerRows(
	lines []string,
	questions []MenuQuestion,
	units []*Answer,
) string {
	for i, question := range questions {
		unit := units[i]
		row, ok := m.questionReviewRow(lines, question)
		if unit == nil || unit.Kind != OptionAnswerKind {
			if reason := m.verifySkippedReviewRow(question, row, ok); reason != "" {
				return reason
			}
			continue
		}
		if !ok {
			return "review screen shows no row for " + questionName(question.Tab) +
				"; nothing submitted"
		}
		if !m.reviewRowMatches(question, unit, row) {
			return "menu is half answered: review screen shows " +
				questionName(question.Tab) + " = " + strconv.Quote(row.text) +
				" but the card answers " + strconv.Quote(answerLabelText(unit)) +
				"; nothing submitted"
		}
	}
	return ""
}

// isReviewSubmitOptionLine reports whether a line is the numbered
// "N. Submit answers" option row.
func isReviewSubmitOptionLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "❯")
	trimmed = strings.TrimSpace(trimmed)
	rest := trimmed
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	rest = strings.TrimSpace(rest[i:])
	if !strings.HasPrefix(rest, ".") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(rest, ".")), "Submit answers")
}

// reviewTabRowSplit splits a "<Tab>: <answer>" line into its tab (normalized,
// lower) and answer text.
func reviewTabRowSplit(line string) (tab, value string, ok bool) {
	idx := strings.Index(line, ":")
	if idx <= 0 {
		return "", "", false
	}
	tab = strings.ToLower(normalizeMenuLabel(line[:idx]))
	if tab == "" {
		return "", "", false
	}
	return tab, strings.TrimSpace(line[idx+1:]), true
}

// reviewRowMatches reports whether the review row shows exactly the answer's
// labels as the live review screen draws them. A single-select answer shows
// its label as it is, commas included (`Run5A:  TEST green, light`). A
// multi-select answer joins the labels with ", " and wraps a label that
// itself contains a comma in double quotes (`TEST Long Tab:  "TEST cheese,
// aged", TEST olives`, measured live on Claude Code 2.1.358), so one label
// with a comma and two labels stay distinguishable (`"a, b"` is one label,
// `a, b` is two).
//
// A label carrying a double quote may be drawn unchanged, backslash-escaped
// or quoted — the live screen's exact treatment of a quote is not proven — so
// the row is checked against the QUESTION'S options: the row is accepted only
// when exactly ONE distinct set of option labels produces it under the
// possible drawings, and that set equals the answer's label set. A row another
// selection could also have drawn is refused rather than guessed: submitting
// it would send a selection the operator did not make.
//
// Without an option list there is nothing to compare the row against: a row
// carrying a double quote is refused, and a row without one keeps the proven
// drawing rule against the answer's own labels.
func (m *questionScreenMatcher) reviewRowMatches(
	question MenuQuestion,
	unit *Answer,
	row reviewAnswerRow,
) bool {
	got := strings.ToLower(normalizeMenuLabel(row.text))
	if len(unit.Values) == 0 {
		return got == strings.ToLower(normalizeMenuLabel(unit.Value))
	}
	want := make([]string, 0, len(unit.Values))
	for _, label := range unit.Values {
		want = append(want, strings.ToLower(normalizeMenuLabel(label)))
	}
	options := make([]string, 0, len(question.Labels))
	for _, label := range question.Labels {
		options = append(options, strings.ToLower(normalizeMenuLabel(label)))
	}
	if len(options) == 0 {
		if strings.Contains(got, `"`) {
			return false
		}
		return reviewRowUniqueSelection(got, want, want, false)
	}
	return reviewRowUniqueSelection(got, options, want, true)
}

// reviewRowWalkLimit bounds the combinations examined for one row: an
// ambiguous row is refused anyway, and a question with many options must not
// turn the check into an unbounded search. A row that needs more steps than
// this is refused rather than guessed.
const reviewRowWalkLimit = 512

// reviewRowUniqueSelection reports whether exactly one distinct set of the
// option labels produces row under the possible drawings, and that set equals
// the answer's set. When rejectDuplicates is set, two option labels that
// normalize to the same text cannot be told apart and the row is refused.
func reviewRowUniqueSelection(
	row string,
	options []string,
	want []string,
	rejectDuplicates bool,
) bool {
	if rejectDuplicates {
		seen := make(map[string]struct{}, len(options))
		for _, option := range options {
			if _, dup := seen[option]; dup {
				return false
			}
			seen[option] = struct{}{}
		}
	}
	search := &reviewRowSearch{
		row:     row,
		options: options,
		sets:    map[string]struct{}{},
	}
	search.walk(make([]bool, len(options)), 0, 0, nil)
	if search.truncated || len(search.sets) != 1 {
		return false
	}
	for key := range search.sets {
		return key == reviewLabelSetKey(want)
	}
	return false
}

// reviewRowSearch walks the combinations of option labels whose drawings
// produce the row, collecting the distinct label SETS that do.
type reviewRowSearch struct {
	row     string
	options []string
	sets    map[string]struct{}
	steps   int
	// truncated reports that the walk stopped at the step limit, so the sets
	// collected so far do not cover every combination and the row is refused.
	truncated bool
}

// walk explores the options not yet used whose drawing matches row at pos.
// It stops at a second distinct set or at reviewRowWalkLimit steps.
func (s *reviewRowSearch) walk(used []bool, pos, placed int, chosen []string) {
	if len(s.sets) > 1 || s.truncated {
		return
	}
	if s.steps >= reviewRowWalkLimit {
		s.truncated = true
		return
	}
	s.steps++
	if pos == len(s.row) {
		if placed > 0 {
			s.sets[reviewLabelSetKey(chosen)] = struct{}{}
		}
		return
	}
	sep := ""
	if placed > 0 {
		sep = ", "
	}
	for i, option := range s.options {
		if used[i] {
			continue
		}
		used[i] = true
		for _, drawn := range reviewLabelDrawings(option) {
			piece := sep + drawn
			if strings.HasPrefix(s.row[pos:], piece) {
				next := append(append([]string(nil), chosen...), option)
				s.walk(used, pos+len(piece), placed+1, next)
			}
		}
		used[i] = false
	}
}

// reviewLabelSetKey names a label set independent of order.
func reviewLabelSetKey(labels []string) string {
	sorted := append([]string(nil), labels...)
	sort.Strings(sorted)
	return strings.Join(sorted, "\x00")
}

// reviewLabelDrawings returns the distinct strings the live review screen may
// draw for one label: a label containing a comma is drawn wrapped in double
// quotes (proven on the live screen); a label with neither a comma nor a
// quote is drawn as it is; a label carrying a double quote may be drawn
// unchanged, backslash-escaped, quoted or quoted-and-escaped, because the
// screen's exact treatment of a quote is not proven.
func reviewLabelDrawings(label string) []string {
	escaped := strings.ReplaceAll(label, `"`, `\"`)
	candidates := make([]string, 0, 4)
	switch {
	case strings.Contains(label, ","):
		candidates = append(candidates, `"`+label+`"`, `"`+escaped+`"`)
	case strings.Contains(label, `"`):
		candidates = append(
			candidates, label, escaped, `"`+label+`"`, `"`+escaped+`"`,
		)
	default:
		candidates = append(candidates, label)
	}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		out = append(out, candidate)
	}
	return out
}

// answerLabelText renders an answer's labels for a refusal reason.
func answerLabelText(unit *Answer) string {
	labels := unit.Values
	if len(labels) == 0 {
		labels = []string{unit.Value}
	}
	return strings.Join(labels, ", ")
}

// TabNames renders the card's tab labels for a delivery reason.
func (m *questionScreenMatcher) TabNames(questions []MenuQuestion) string {
	names := make([]string, 0, len(questions))
	for _, question := range questions {
		names = append(names, strconv.Quote(question.Tab))
	}
	return strings.Join(names, ", ")
}

// tabStripTabs returns the tab labels the strip draws: the segments between
// its box and arrow glyphs, or the wide-gap fields of the live 2.1.358 strip
// ("Ask  Run2A   Run2B   Submit"), with the leading "Ask" label and the
// review screen's Submit tab dropped. A strip that cannot be split with
// certainty yields a single label that matches no card tab, so the screen is
// refused rather than guessed at.
func (m *questionScreenMatcher) tabStripTabs(strip string) []string {
	fields := m.tabStripFields(strip)
	tabs := make([]string, 0, len(fields))
	for i, field := range fields {
		label := normalizeMenuLabel(strings.Trim(field, " ←→☐✔✓☑"))
		if label == "" {
			continue
		}
		if i == 0 && strings.EqualFold(label, "Ask") {
			continue
		}
		if strings.EqualFold(label, "Submit") {
			continue
		}
		tabs = append(tabs, label)
	}
	return tabs
}

// tabStripFields splits the strip into its drawn fields. The live 2.1.358
// strip starts with the "Ask" label and separates its tabs with wide gaps; an
// answered tab carries a trailing check mark ("Ask  Run2A ✔   Run2B   Submit"),
// which is trimmed off the field rather than splitting it. The older glyph
// layout ("← ☐ Color ☐ Size ✔ Submit →") separates its tabs with box and arrow
// glyphs.
func (m *questionScreenMatcher) tabStripFields(strip string) []string {
	trimmed := strings.TrimSpace(strip)
	if strings.HasPrefix(trimmed, "Ask") {
		return splitTabStripGaps(trimmed)
	}
	if strings.ContainsAny(trimmed, "←→☐✔✓☑") {
		return strings.FieldsFunc(trimmed, func(r rune) bool {
			switch r {
			case '←', '→', '☐', '✔', '✓', '☑':
				return true
			}
			return false
		})
	}
	return splitTabStripGaps(trimmed)
}

// splitTabStripGaps splits a glyph-less strip on runs of two or more spaces:
// the live strip draws its tabs with wide gaps while a label's own words are
// single-spaced.
func splitTabStripGaps(strip string) []string {
	fields := make([]string, 0, 4)
	trimmed := strings.TrimSpace(strip)
	start := 0
	for i := 0; i < len(trimmed); {
		if trimmed[i] != ' ' && trimmed[i] != '\t' {
			i++
			continue
		}
		j := i
		for j < len(trimmed) && (trimmed[j] == ' ' || trimmed[j] == '\t') {
			j++
		}
		if j-i >= 2 {
			if field := strings.TrimSpace(trimmed[start:i]); field != "" {
				fields = append(fields, field)
			}
			start = j
		}
		i = j
	}
	if field := strings.TrimSpace(trimmed[start:]); field != "" {
		fields = append(fields, field)
	}
	return fields
}

// tabStripMatches reports whether the strip draws exactly the card's tabs: the
// same labels, no extra and no missing tab, so a menu carrying other questions
// is never answered.
func (m *questionScreenMatcher) tabStripMatches(strip string, questions []MenuQuestion) bool {
	tabs := m.tabStripTabs(strip)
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
func (m *questionScreenMatcher) tabStripHasTab(strip, tab string) bool {
	label := normalizeMenuLabel(tab)
	if label == "" {
		return false
	}
	for _, candidate := range m.tabStripTabs(strip) {
		if candidate == label {
			return true
		}
	}
	return false
}

// verifySkippedReviewRow refuses a review screen that names an answer for a
// skipped question.
func (m *questionScreenMatcher) verifySkippedReviewRow(
	question MenuQuestion,
	row reviewAnswerRow,
	found bool,
) string {
	if !found {
		return ""
	}
	for _, label := range question.Labels {
		if m.containsMenuLabel(row.text, label) {
			return "review screen shows an answer for the skipped " +
				questionName(question.Tab) + " (" + strconv.Quote(label) +
				"); nothing submitted"
		}
	}
	return ""
}

// verifyAnsweredReviewRow refuses a review row that omits one of the
// question's chosen labels.
func (m *questionScreenMatcher) verifyAnsweredReviewRow(
	question MenuQuestion,
	unit *Answer,
	row reviewAnswerRow,
) string {
	labels := unit.Values
	if len(labels) == 0 {
		labels = []string{unit.Value}
	}
	for _, label := range labels {
		if !m.containsMenuLabel(row.text, label) {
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
func (m *questionScreenMatcher) reviewAnswerRows(lines []string) []reviewAnswerRow {
	rows := make([]reviewAnswerRow, 0, len(lines))
	for _, line := range lines {
		if match := reviewAnswerRowRe.FindStringSubmatch(line); match != nil {
			rows = append(rows, reviewAnswerRow{text: normalizeMenuLabel(match[1])})
		}
	}
	return rows
}

// questionReviewRow returns the review screen's answer text for question: a
// line prefixed with the question's tab ("Run3A:          TEST green" in the
// live 2.1.358 layout), or a numbered row carrying the tab prefix ("1. Color:
// green" in the old layout). On a single-question menu without a tab prefix,
// the first numbered non-Submit row is the answer. The tab prefix itself is
// stripped, so a label that equals the tab name cannot match it.
func (m *questionScreenMatcher) questionReviewRow(
	lines []string,
	question MenuQuestion,
) (reviewAnswerRow, bool) {
	tab := normalizeMenuLabel(question.Tab)
	if tab == "" {
		for _, row := range m.reviewAnswerRows(lines) {
			if !m.isReviewSubmitRow(row.text) {
				return row, true
			}
		}
		return reviewAnswerRow{}, false
	}
	prefix := strings.ToLower(tab) + ":"
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmed), prefix) {
			return reviewAnswerRow{
				text: normalizeMenuLabel(trimmed[len(prefix):]),
			}, true
		}
	}
	for _, row := range m.reviewAnswerRows(lines) {
		if strings.HasPrefix(strings.ToLower(row.text), prefix) {
			return reviewAnswerRow{
				text: normalizeMenuLabel(row.text[len(prefix):]),
			}, true
		}
	}
	return reviewAnswerRow{}, false
}

// isReviewSubmitRow reports whether a review row is the Submit row.
func (m *questionScreenMatcher) isReviewSubmitRow(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "submit", "submit answers":
		return true
	}
	return false
}

// containsMenuLabel reports whether text carries label as its own text, not
// inside a longer word (so an answer "red" is not shown by "colored").
func (m *questionScreenMatcher) containsMenuLabel(text, label string) bool {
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
		if (pos == 0 || !m.isLabelWordByte(text[pos-1])) &&
			(end == len(text) || !m.isLabelWordByte(text[end])) {
			return true
		}
		start = pos + 1
	}
	return false
}

// isLabelWordByte reports whether b is a word byte for label matching.
func (m *questionScreenMatcher) isLabelWordByte(b byte) bool {
	return b == '_' ||
		(b >= '0' && b <= '9') ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z')
}
