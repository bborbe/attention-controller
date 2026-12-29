// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
	"golang.org/x/sys/unix"
)

// MenuOption is one option row of an AskUserQuestion menu read off a dtach
// session's screen.
type MenuOption struct {
	// Digit is the row's own number.
	Digit int
	// Label is the option text as the menu draws it (without the checkbox).
	Label string
	// Ticked reports a checked box on a multi-select menu.
	Ticked bool
	// IsOther reports the menu's "Type something else" row.
	IsOther bool
	// OtherText is the text typed into the Other row, when present.
	OtherText string
}

// MenuScreen is the verified view of an open AskUserQuestion menu captured
// through a second dtach client's winch repaint.
type MenuScreen struct {
	// Open reports a menu footer was found on the screen.
	Open bool
	// Header is the "Ask · <header>" line, when present.
	Header string
	// TabStrip is the multi-question menu's tab strip line above the question
	// (e.g. "← ☐ Tab A ☐ Tab B ✔ Submit →"), when present.
	TabStrip string
	// Question is the question text drawn above the options.
	Question string
	// Options are the option rows in render order.
	Options []MenuOption
	// Cursor is the option row holding the ❯ cursor, or -1.
	Cursor int
	// OnSubmit reports the cursor is on the Submit row.
	OnSubmit bool
	// Footer is the footer line.
	Footer string
	// Lines are the reconstructed screen lines.
	Lines []string
}

// menuFooterText is the footer fragment every menu draws, compared in lower
// case so a casing change in the harness can never make every open menu read
// as absent (the 2026-12-10 casing outage).
const menuFooterText = "esc to cancel"

var (
	menuOptionRe = regexp.MustCompile(`^\s*(❯)?\s*(\d+)\.\s*(?:\[(.*?)\]\s*)?(.*)$`)
	menuSubmitRe = regexp.MustCompile(`(?i)^\s*(❯)?\s*Submit\s*$`)
	ansiCSIRe    = regexp.MustCompile(`^\x1b\[([0-9;?]*)([A-Za-z])`)
	ansiOtherRe  = regexp.MustCompile(`^(?:\x1b[()][0-9A-Za-z]|\x1b\][^\x07]*\x07|\x1b\\)`)
)

// ParseMenuScreen parses the LAST menu block drawn on the screen.
func ParseMenuScreen(lines []string) MenuScreen {
	screen := MenuScreen{Cursor: -1, Lines: lines}
	footer := lastFooterLine(lines)
	if footer < 0 {
		return screen
	}
	screen.Footer = strings.TrimSpace(lines[footer])
	start := footer - 40
	if start < 0 {
		start = 0
	}
	options, topLine, cursor, onSubmit := parseMenuRows(lines, start, footer)
	if len(options) == 0 || topLine < 0 {
		return screen
	}
	screen.Options = options
	screen.Cursor = cursor
	screen.OnSubmit = onSubmit
	screen.Open = true
	screen.Question, screen.Header, screen.TabStrip = menuHeading(lines, topLine)
	return screen
}

// lastFooterLine finds the footer line of the last menu block, or -1. The
// match ignores case.
func lastFooterLine(lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(strings.ToLower(lines[i]), menuFooterText) {
			return i
		}
	}
	return -1
}

// parseMenuRows reads the option and Submit rows between start and footer.
func parseMenuRows(lines []string, start, footer int) ([]MenuOption, int, int, bool) {
	options := make([]MenuOption, 0, 6)
	topLine, cursor := -1, -1
	onSubmit := false
	for i := start; i < footer; i++ {
		line := lines[i]
		if m := menuSubmitRe.FindStringSubmatch(line); m != nil {
			if strings.TrimSpace(m[1]) != "" {
				onSubmit = true
				cursor = -1
			}
			continue
		}
		m := menuOptionRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		digit, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		label := strings.TrimSpace(m[4])
		ticked := strings.TrimSpace(m[3]) != ""
		// The live 2.1.358 single-select screen marks the chosen option with a
		// trailing check mark ("❯ 2. TEST green ✔") instead of a checkbox.
		if strings.HasSuffix(label, "✔") {
			ticked = true
			label = strings.TrimSpace(strings.TrimSuffix(label, "✔"))
		}
		options = append(options, MenuOption{
			Digit:  digit,
			Label:  label,
			Ticked: ticked,
		})
		if strings.TrimSpace(m[1]) != "" {
			cursor = len(options) - 1
		}
		if topLine < 0 {
			topLine = i
		}
	}
	return options, topLine, cursor, onSubmit
}

// menuHeading reads the question, the "Ask · <header>" line and the tab strip
// above the topmost option row. The line directly above the question is the
// header on a single-question menu and the tab strip on a multi-question menu.
func menuHeading(lines []string, topLine int) (string, string, string) {
	question, header, tabStrip := "", "", ""
	questionLine := -1
	for i := topLine - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			question = trimmed
			questionLine = i
			break
		}
	}
	for i := questionLine - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			// ⚠️ The live 2.1.358 multi-question strip starts with "Ask" like a
			// single-question header ("Ask  Run2A   Run2B   Submit"); it is the
			// strip when it carries a Submit tab.
			if strings.HasPrefix(trimmed, "Ask") && !hasSubmitTab(trimmed) {
				header = trimmed
			} else {
				tabStrip = trimmed
			}
			break
		}
	}
	return question, header, tabStrip
}

// hasSubmitTab reports whether a heading line carries a Submit tab as its own
// whitespace-separated token: both the glyph strip ("✔ Submit →") and the
// glyph-less strip ("Ask  Run2A   Run2B   Submit") do.
func hasSubmitTab(line string) bool {
	for _, field := range strings.Fields(line) {
		if strings.EqualFold(field, "Submit") {
			return true
		}
	}
	return false
}

// hasPromptLine reports whether the captured lines carry the input prompt: a
// line whose trimmed text starts with the prompt glyph. A capture with neither
// an open menu nor a prompt line is a partial repaint, not a closed menu.
func hasPromptLine(lines []string) bool {
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "❯") {
			return true
		}
	}
	return false
}

// ComposerText returns the text on the screen's last prompt line, or "".
func ComposerText(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "❯") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "❯"))
		}
	}
	return ""
}

// VTLines reconstructs a terminal screen from a raw ANSI byte stream.
func VTLines(raw []byte, rows, cols int) []string {
	screen := newVTScreen(rows, cols)
	text := string(raw)
	for i := 0; i < len(text); {
		if text[i] == '\x1b' {
			i += screen.handleEscape(text[i:])
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		screen.handleRune(r)
		i += size
	}
	return screen.lines()
}

// vtScreen is a minimal terminal screen: cursor moves and text writes.
type vtScreen struct {
	rows, cols int
	grid       [][]rune
	row, col   int
}

func newVTScreen(rows, cols int) *vtScreen {
	if rows <= 0 {
		rows = 40
	}
	if cols <= 0 {
		cols = 100
	}
	return &vtScreen{rows: rows, cols: cols, grid: make([][]rune, rows)}
}

// handleEscape consumes one escape sequence and returns its byte length.
func (s *vtScreen) handleEscape(text string) int {
	if loc := ansiCSIRe.FindStringSubmatchIndex(text); loc != nil {
		s.applyCSI(text[loc[4]:loc[5]], parseCSIParams(text[loc[2]:loc[3]]))
		return loc[1]
	}
	if loc := ansiOtherRe.FindStringIndex(text); loc != nil {
		return loc[1]
	}
	return 1
}

// parseCSIParams parses the numeric parameters of a CSI sequence, keeping
// empty parameters as zero so positions do not shift (e.g. CSI ;5 H).
func parseCSIParams(params string) []int {
	ps := make([]int, 0, 2)
	for _, part := range strings.Split(params, ";") {
		if n, err := strconv.Atoi(part); err == nil {
			ps = append(ps, n)
		} else {
			ps = append(ps, 0)
		}
	}
	return ps
}

// applyCSI applies one cursor or erase command.
func (s *vtScreen) applyCSI(cmd string, ps []int) {
	first := 1
	if len(ps) > 0 && ps[0] > 0 {
		first = ps[0]
	}
	switch cmd {
	case "H", "f":
		switch {
		case len(ps) >= 2:
			s.row, s.col = ps[0]-1, ps[1]-1
		case len(ps) == 1:
			s.row, s.col = ps[0]-1, 0
		default:
			s.row, s.col = 0, 0
		}
	case "d":
		s.row = first - 1
	case "G":
		s.col = first - 1
	case "A":
		s.row -= first
	case "B":
		s.row += first
	case "C":
		s.col += first
	case "D":
		s.col -= first
	case "K":
		s.eraseLine(ps)
	case "J":
		s.eraseDisplay(ps)
	}
	s.clampCursor()
}

// clampCursor keeps the cursor inside the screen.
func (s *vtScreen) clampCursor() {
	if s.row < 0 {
		s.row = 0
	}
	if s.row >= s.rows {
		s.row = s.rows - 1
	}
	if s.col < 0 {
		s.col = 0
	}
	if s.col >= s.cols {
		s.col = s.cols - 1
	}
}

// eraseLine erases the current row (EL): 0 cursor to end, 1 start to cursor,
// 2 the whole row.
func (s *vtScreen) eraseLine(ps []int) {
	if s.row < 0 || s.row >= s.rows {
		return
	}
	mode := 0
	if len(ps) > 0 {
		mode = ps[0]
	}
	switch mode {
	case 2:
		s.clearRow(s.row)
	case 1:
		if s.col >= len(s.grid[s.row]) {
			s.clearRow(s.row)
			return
		}
		for c := 0; c <= s.col && c < len(s.grid[s.row]); c++ {
			s.grid[s.row][c] = ' '
		}
	default:
		if s.col < len(s.grid[s.row]) {
			s.grid[s.row] = s.grid[s.row][:s.col]
		}
	}
}

// eraseDisplay erases the screen (ED): 0 cursor to end, 1 start to cursor,
// 2 or 3 the whole screen.
func (s *vtScreen) eraseDisplay(ps []int) {
	mode := 0
	if len(ps) > 0 {
		mode = ps[0]
	}
	switch mode {
	case 2, 3:
		for r := 0; r < s.rows; r++ {
			s.clearRow(r)
		}
	case 1:
		for r := 0; r < s.row; r++ {
			s.clearRow(r)
		}
		s.eraseLine([]int{1})
	default:
		s.eraseLine([]int{0})
		for r := s.row + 1; r < s.rows; r++ {
			s.clearRow(r)
		}
	}
}

func (s *vtScreen) clearRow(row int) {
	if row >= 0 && row < s.rows {
		s.grid[row] = nil
	}
}

// handleRune applies one control or printable rune.
func (s *vtScreen) handleRune(r rune) {
	switch r {
	case '\r':
		s.col = 0
	case '\n':
		// A terminal scrolls when a line feed arrives on its bottom row; the TUI
		// draws the full screen plus the status bar, so without the scroll the
		// last rows overlap and the footer is overwritten.
		if s.row >= s.rows-1 {
			s.scrollUp()
			s.row = s.rows - 1
		} else {
			s.row++
		}
		s.col = 0
	case '\b':
		if s.col > 0 {
			s.col--
		}
	case '\t':
		s.col += 8 - s.col%8
		if s.col >= s.cols {
			s.col = s.cols - 1
		}
	case '\x07':
	default:
		if r < 0x20 || r == 0x7f {
			return
		}
		s.put(r)
	}
}

// scrollUp moves every row up by one and blanks the last row, the way a
// terminal scrolls when a line feed arrives on its bottom row.
func (s *vtScreen) scrollUp() {
	copy(s.grid, s.grid[1:])
	s.grid[s.rows-1] = nil
}

func (s *vtScreen) put(ch rune) {
	if s.row < 0 || s.row >= s.rows || s.col < 0 || s.col >= s.cols {
		return
	}
	for len(s.grid[s.row]) <= s.col {
		s.grid[s.row] = append(s.grid[s.row], ' ')
	}
	s.grid[s.row][s.col] = ch
	s.col++
}

func (s *vtScreen) lines() []string {
	out := make([]string, s.rows)
	for r := range s.grid {
		out[r] = strings.TrimRight(string(s.grid[r]), " ")
	}
	return out
}

// MenuCapturer captures the verified view of a session's open menu.
type MenuCapturer interface {
	Capture(ctx context.Context, sessionID, socket, tty string) (MenuScreen, error)
}

// MenuSocketDeliverer delivers a menu answer into a dtach-attached session's
// open menu through the dtach socket.
type MenuSocketDeliverer interface {
	// Deliver attempts one delivery. handled is false when the session is not a
	// dtach-attached session, so the caller keeps its existing fallback.
	Deliver(
		ctx context.Context,
		item Item,
		questions []MenuQuestion,
	) (handled bool, verdict DeliveryVerdict, reason string)
}

// menuSocketSessions is the session lookup the socket arm needs.
type menuSocketSessions interface {
	SessionEntry(ctx context.Context, sessionID string) (SessionEntry, bool)
	SessionTTY(ctx context.Context, sessionID string) string
}

// menuSocketDeliverer delivers board picks into a dtach-attached session's open
// menu through the dtach socket after a winch verified-view capture.
type menuSocketDeliverer struct {
	writer   menuSocketSessions
	capturer MenuCapturer
	matcher  QuestionScreenMatcher
	run      func(ctx context.Context, name string, args ...string) ([]byte, error)
	send     func(ctx context.Context, socket, text string) error
	pause    time.Duration
	stateDir string

	mu          sync.Mutex
	lastAttempt map[string]time.Time
	inFlight    map[string]*menuInFlight
	now         func() time.Time
}

// menuInFlight remembers the keys an earlier attempt already sent into a
// session's menu, so a retry after a partial attempt reconciles with the menu
// instead of refusing it or sending a key twice.
type menuInFlight struct {
	itemID      string
	multi       bool
	sentSingle  bool
	sentToggles bool
	sentEnter   bool
	// sentSubmit reports the multi-question review screen's submit key (a row
	// digit or Enter) was already sent, so a retry never submits twice.
	sentSubmit bool
	// multiQuestion is the multi-question tab index whose toggles were sent, so
	// only that tab accepts ticks from an earlier attempt.
	multiQuestion int
	// answeredTabs lists the question tabs this route already answered (a
	// single-select digit or a multi-select Tab was sent), so a retry can
	// recognise its own answers and continue from the next tab.
	answeredTabs []int
	// sentText is the printable text the attempts sent for this card (digits
	// only), used to recognise and clean a stray left in the composer.
	sentText string
}

// tabAnswered reports whether this route already answered tab idx.
func tabAnswered(st menuInFlight, idx int) bool {
	for _, seen := range st.answeredTabs {
		if seen == idx {
			return true
		}
	}
	return false
}

// recordAnsweredTab remembers that this route answered tab idx, so a retry
// recognises the tab's tick as its own answer.
func (d *menuSocketDeliverer) recordAnsweredTab(sessionID, itemID string, idx int) {
	d.updateInFlight(sessionID, itemID, false, func(s *menuInFlight) {
		if tabAnswered(*s, idx) {
			return
		}
		s.answeredTabs = append(s.answeredTabs, idx)
	})
}

// inFlightState returns the recorded in-flight state for a card, when one
// exists for this session and item.
func (d *menuSocketDeliverer) inFlightState(sessionID, itemID string) (menuInFlight, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	state, ok := d.inFlight[sessionID]
	if !ok || state.itemID != itemID {
		return menuInFlight{}, false
	}
	return *state, true
}

// updateInFlight mutates the session's in-flight state for a card, creating it
// when absent or when another card's state was left behind.
func (d *menuSocketDeliverer) updateInFlight(
	sessionID, itemID string,
	multi bool,
	update func(*menuInFlight),
) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inFlight == nil {
		d.inFlight = map[string]*menuInFlight{}
	}
	state, ok := d.inFlight[sessionID]
	if !ok || state.itemID != itemID {
		state = &menuInFlight{itemID: itemID, multi: multi}
		d.inFlight[sessionID] = state
	}
	update(state)
}

// clearInFlight drops the session's in-flight state once the card reaches a
// terminal verdict.
func (d *menuSocketDeliverer) clearInFlight(sessionID, itemID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if state, ok := d.inFlight[sessionID]; ok && state.itemID == itemID {
		delete(d.inFlight, sessionID)
	}
}

// NewMenuSocketDeliverer creates the socket menu deliverer. stateDir is where
// the width marker and stray records live; it is required (no default) so a
// caller, and a spec in particular, cannot silently write into the real state
// folder.
func NewMenuSocketDeliverer(writer PaneTextWriter, stateDir string) MenuSocketDeliverer {
	send := func(ctx context.Context, socket, text string) error {
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(runCtx, "dtach", "-p", socket)
		cmd.Stdin = strings.NewReader(text)
		return cmd.Run()
	}
	if dtach, ok := writer.(DtachDelivery); ok {
		send = dtach.DtachSendText
	}
	return &menuSocketDeliverer{
		writer:   writer,
		capturer: newWinchCapturer(),
		matcher:  NewQuestionScreenMatcher(),
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			return exec.CommandContext(runCtx, name, args...).Output()
		},
		send:        send,
		pause:       defaultMenuSocketPause,
		stateDir:    stateDir,
		lastAttempt: map[string]time.Time{},
		now:         time.Now,
	}
}

const defaultMenuSocketPause = 2 * time.Second

// dtachSessionsPayload is the slice of `claude-wrapper dtach-sessions` read here.
type dtachSessionsPayload struct {
	SocketForPID       map[string]string `json:"socket_for_pid"`
	ClientTTYForSocket map[string]string `json:"client_tty_for_socket"`
}

// resolveSocket reports the session's dtach socket and whether a client is
// attached to it.
func (d *menuSocketDeliverer) resolveSocket(
	ctx context.Context,
	sessionID string,
) (string, bool, bool) {
	entry, ok := d.writer.SessionEntry(ctx, sessionID)
	if !ok || entry.PID <= 0 {
		return "", false, false
	}
	raw, err := d.run(ctx, "claude-wrapper", "dtach-sessions")
	if err != nil {
		return "", false, false
	}
	var sessions dtachSessionsPayload
	if err := json.Unmarshal(raw, &sessions); err != nil {
		return "", false, false
	}
	socket := sessions.SocketForPID[strconv.Itoa(entry.PID)]
	if socket == "" {
		return "", false, false
	}
	_, attached := sessions.ClientTTYForSocket[socket]
	return socket, attached, true
}

// Deliver answers the open menu through the session's dtach socket.
func (d *menuSocketDeliverer) Deliver(
	ctx context.Context,
	item Item,
	questions []MenuQuestion,
) (handled bool, verdict DeliveryVerdict, reason string) {
	if item.AnswerMechanism != MessageAnswerMechanism {
		// A permission card is a verdict prompt, never a menu: the menu route
		// sends zero keys and records no delivery for it.
		return true, DeliveryRefuse, "permission card is not answered by the menu route"
	}
	sessionID, ok := itemSessionID(ctx, item)
	if !ok {
		return false, DeliveryRetry, "no session id"
	}
	itemID := item.ItemID.String()
	defer func() {
		if verdict != DeliveryRetry {
			d.clearInFlight(sessionID, itemID)
		}
	}()
	socket, attached, dtach := d.resolveSocket(ctx, sessionID)
	if !dtach || !attached {
		return false, DeliveryRetry, "not a dtach-attached session"
	}
	if len(questions) == 0 {
		return true, DeliveryRefuse, "menu card carries no questions"
	}
	if len(questions) > 1 {
		return d.deliverQuestionsRoute(ctx, item, questions, sessionID, socket, itemID)
	}
	question := questions[0]
	if !d.beginAttempt(sessionID) {
		return true, DeliveryRetry, "paused between socket attempts for session " +
			shortID(sessionID)
	}
	wanted, reason := menuWantedLabels(item, question)
	if reason != "" {
		return true, DeliveryRefuse, reason
	}
	tty := d.writer.SessionTTY(ctx, sessionID)
	if handled, verdict, strayReason := d.cleanStrayBeforeDelivery(
		ctx, sessionID, socket, tty,
	); handled {
		return true, verdict, strayReason
	}
	screen, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture failed: " + err.Error()
	}
	st, hasInFlight := d.inFlightState(sessionID, itemID)
	if !screen.Open {
		return d.closedMenuOutcome(
			ctx, sessionID, socket, tty, screen, st, hasInFlight, itemID,
		)
	}
	allowProgress := question.Multi && hasInFlight && (st.sentToggles || st.sentEnter)
	if reason := verifyMenuScreen(screen, item, question, wanted, allowProgress); reason != "" {
		return true, DeliveryRefuse, reason
	}
	if question.Multi {
		return d.deliverMulti(
			ctx,
			sessionID,
			socket,
			tty,
			screen,
			question,
			wanted,
			itemID,
		)
	}
	return d.deliverSingle(
		ctx,
		sessionID,
		socket,
		tty,
		screen,
		question,
		wanted,
		itemID,
	)
}

// closedMenuOutcome classifies a capture that shows no open menu. A menu that
// closed after this route already sent its confirming key is the delivered
// outcome (a retry after a failed post-key capture), not a refusal; stray
// printable keys left in the composer are cleaned or reported as usual.
func (d *menuSocketDeliverer) closedMenuOutcome(
	ctx context.Context,
	sessionID, socket, tty string,
	screen MenuScreen,
	st menuInFlight,
	hasInFlight bool,
	itemID string,
) (bool, DeliveryVerdict, string) {
	composer := ComposerText(screen.Lines)
	if hasInFlight && (st.sentSingle || st.sentEnter) {
		if composer == "" {
			return true, DeliveryOK,
				"menu closed after key in dtach session " + shortID(sessionID)
		}
		return true, DeliveryRefuse,
			d.refuseStray(ctx, sessionID, socket, tty, screen, st.sentText, itemID)
	}
	if hasInFlight && st.sentToggles && st.sentText != "" && composer != "" {
		return true, DeliveryRefuse,
			d.refuseStray(ctx, sessionID, socket, tty, screen, st.sentText, itemID)
	}
	return true, DeliveryRefuse,
		"session " + shortID(
			sessionID,
		) + " shows no open menu — answered in the terminal or closed"
}

// beginAttempt enforces one attempt at a time per session with a pause between
// attempts, so the operator's screen does not flicker.
func (d *menuSocketDeliverer) beginAttempt(sessionID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastAttempt == nil {
		d.lastAttempt = map[string]time.Time{}
	}
	last, seen := d.lastAttempt[sessionID]
	if seen && d.now().Sub(last) < d.pause {
		return false
	}
	d.lastAttempt[sessionID] = d.now()
	return true
}

// menuWantedLabels returns the answer's option labels for the single question.
func menuWantedLabels(item Item, question MenuQuestion) ([]string, string) {
	var answer *Answer
	if item.Answer != nil {
		answer = item.Answer
	} else if len(item.Answers) > 0 {
		answer = &item.Answers[0].Answer
	}
	return answerWantedLabels(question, answer)
}

// answerWantedLabels resolves one question's answer into the menu's own option
// labels, refusing anything the socket route cannot key.
func answerWantedLabels(question MenuQuestion, answer *Answer) ([]string, string) {
	if answer == nil {
		return nil, "card carries no answer"
	}
	if answer.Kind != OptionAnswerKind {
		return nil, "only option picks are delivered on the socket route (answer kind " +
			answer.Kind.String() + ")"
	}
	labels := answer.Values
	if len(labels) == 0 {
		labels = []string{answer.Value}
	}
	if !question.Multi && len(labels) != 1 {
		return nil, "single-select question answered with more than one label"
	}
	resolved := make([]string, 0, len(labels))
	for _, label := range labels {
		found := false
		for _, option := range question.Labels {
			if normalizeMenuLabel(option) == normalizeMenuLabel(label) {
				resolved = append(resolved, option)
				found = true
				break
			}
		}
		if !found {
			return nil, "answer " + strconv.Quote(label) + " is not one of the menu's options"
		}
	}
	if len(resolved) == 0 {
		return nil, "answer names no option"
	}
	return resolved, ""
}

// recommendedSuffixRe strips the recommendation marker the board removes.
var recommendedSuffixRe = regexp.MustCompile(`(?i)\s*\(recommended\)\s*`)

// normalizeMenuLabel collapses whitespace and strips the recommendation marker.
func normalizeMenuLabel(label string) string {
	cleaned := recommendedSuffixRe.ReplaceAllString(label, "")
	return strings.Join(strings.Fields(cleaned), " ")
}

// verifyMenuScreen checks the captured menu is the card's own, open menu: same
// question, same option set, no Other text, and no ticked box or moved cursor
// except the progress an earlier attempt of this route already made.
func verifyMenuScreen(
	screen MenuScreen,
	item Item,
	question MenuQuestion,
	wanted []string,
	allowProgress bool,
) string {
	if reason := verifyMenuHeading(screen, item, question); reason != "" {
		return reason
	}
	if reason := verifyMenuOptions(screen, question); reason != "" {
		return reason
	}
	if reason := verifyMenuUntouched(screen, question, wanted, allowProgress); reason != "" {
		return reason
	}
	return verifyMenuFooter(screen, question)
}

// verifyMenuHeading checks the screen shows the card's own question and header.
func verifyMenuHeading(screen MenuScreen, item Item, question MenuQuestion) string {
	cardQuestion := normalizeMenuLabel(string(item.Payload))
	if cardQuestion != "" && normalizeMenuLabel(screen.Question) != cardQuestion {
		return "menu shows question " + strconv.Quote(screen.Question) +
			", card has " + strconv.Quote(string(item.Payload))
	}
	if question.Tab != "" && screen.Header != "" &&
		!strings.Contains(screen.Header, question.Tab) {
		return "menu header " + strconv.Quote(screen.Header) + " is not the card's tab " +
			strconv.Quote(question.Tab)
	}
	return ""
}

// verifyMenuOptions checks the menu's option rows are exactly the card's.
func verifyMenuOptions(screen MenuScreen, question MenuQuestion) string {
	rows := screen.Options
	if len(rows) != len(question.Labels)+1 {
		return "menu shows " + strconv.Itoa(len(rows)) + " rows, card has " +
			strconv.Itoa(len(question.Labels)) + " options"
	}
	for i, label := range question.Labels {
		row := rows[i]
		if row.IsOther || row.OtherText != "" {
			return "menu option " + strconv.Itoa(i+1) + " is not the card's option"
		}
		if normalizeMenuLabel(row.Label) != normalizeMenuLabel(label) {
			return "menu option " + strconv.Itoa(i+1) + " is " + strconv.Quote(row.Label) +
				", card has " + strconv.Quote(label)
		}
	}
	other := rows[len(rows)-1]
	if other.Ticked || other.OtherText != "" ||
		normalizeMenuLabel(other.Label) != "Type something else" {
		return "menu's Other row carries text " + strconv.Quote(other.OtherText) +
			" — the operator is using the menu"
	}
	return ""
}

// verifyMenuUntouched checks no operator tick and the cursor on its first
// option. When allowProgress is set, ticks that are all wanted options are this
// route's own earlier toggles: a subset is accepted while the cursor is still on
// the first option, and the full wanted set accepts any cursor position because
// every wanted box is already ticked and the route's next key (the Submit move
// on the single-question route, Tab on the multi-question route) leaves the
// question.
func verifyMenuUntouched(
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
	allowProgress bool,
) string {
	wantedSet := map[string]bool{}
	for _, label := range wanted {
		wantedSet[normalizeMenuLabel(label)] = true
	}
	for i, row := range screen.Options {
		if !row.Ticked {
			continue
		}
		if !allowProgress || i >= len(question.Labels) ||
			!wantedSet[normalizeMenuLabel(row.Label)] {
			return "menu already has a ticked option — the operator is using the menu"
		}
	}
	if allowProgress && allWantedTicked(screen, question, wanted) {
		return ""
	}
	if screen.OnSubmit || screen.Cursor != 0 {
		return "menu cursor is not on its first option — the operator is using the menu"
	}
	return ""
}

// allWantedTicked reports every wanted option row carries a tick.
func allWantedTicked(screen MenuScreen, question MenuQuestion, wanted []string) bool {
	for _, label := range wanted {
		found := false
		for i, row := range screen.Options {
			if i < len(question.Labels) && row.Ticked &&
				normalizeMenuLabel(row.Label) == normalizeMenuLabel(label) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// verifyMenuFooter checks the menu footer is the expected one, ignoring case:
// the navigation hint, the select/confirm hint of the question's cardinality,
// and the cancel hint.
func verifyMenuFooter(screen MenuScreen, question MenuQuestion) string {
	footer := strings.ToLower(screen.Footer)
	if !strings.Contains(footer, "to navigate") || !strings.Contains(footer, "esc to cancel") {
		return "menu footer is unexpected: " + strconv.Quote(screen.Footer)
	}
	if question.Multi {
		if !strings.Contains(footer, "space to toggle") && !strings.Contains(footer, "to confirm") {
			return "multi-select menu footer is unexpected: " + strconv.Quote(screen.Footer)
		}
		return ""
	}
	if !strings.Contains(footer, "enter to select") {
		return "menu footer is unexpected: " + strconv.Quote(screen.Footer)
	}
	return ""
}

// digitFor returns the menu row number for a label.
func digitFor(screen MenuScreen, question MenuQuestion, label string) (int, bool) {
	for i, row := range screen.Options {
		if i >= len(question.Labels) {
			break
		}
		if normalizeMenuLabel(row.Label) == normalizeMenuLabel(label) {
			return row.Digit, true
		}
	}
	return 0, false
}

// deliverSingle sends the option's digit and confirms the menu closed.
func (d *menuSocketDeliverer) deliverSingle(
	ctx context.Context,
	sessionID, socket, tty string,
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
	itemID string,
) (bool, DeliveryVerdict, string) {
	digit, ok := digitFor(screen, question, wanted[0])
	if !ok {
		return true, DeliveryRefuse, "menu row for " + strconv.Quote(wanted[0]) + " not found"
	}
	digitText := strconv.Itoa(digit)
	if err := d.send(ctx, socket, digitText); err != nil {
		return true, DeliveryRetry, "send digit into dtach socket failed: " + err.Error()
	}
	d.updateInFlight(sessionID, itemID, false, func(s *menuInFlight) {
		s.sentSingle = true
		s.sentText = digitText
	})
	after, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture after key failed: " + err.Error()
	}
	if after.Open {
		return true, DeliveryRetry, "picked " + strconv.Quote(wanted[0]) +
			" in dtach session " + shortID(sessionID) + ", but the menu is still open"
	}
	if composer := ComposerText(after.Lines); composer != "" {
		return true, DeliveryRefuse, d.refuseStray(
			ctx, sessionID, socket, tty, after, digitText, itemID,
		)
	}
	return true, DeliveryOK, "picked " + strconv.Quote(wanted[0]) +
		" in dtach session " + shortID(sessionID) + "; menu closed"
}

// deliverMulti toggles the wanted boxes, verifies exactly those are ticked,
// moves to Submit, verifies the cursor is there, and only then presses Enter.
//
// A retry reconciles with the menu it finds: boxes already ticked by an earlier
// attempt are not toggled again (a second toggle would untick them), the cursor
// is moved from wherever the earlier attempt left it, and an Enter already sent
// is not treated as a refusal when the menu has since closed.
func (d *menuSocketDeliverer) deliverMulti(
	ctx context.Context,
	sessionID, socket, tty string,
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
	itemID string,
) (bool, DeliveryVerdict, string) {
	after, done, verdict, reason := d.applyMultiToggles(
		ctx, sessionID, socket, tty, screen, question, wanted, itemID,
	)
	if done {
		return true, verdict, reason
	}
	if reason := verifyTicks(after, question, wanted); reason != "" {
		return true, DeliveryRefuse, reason
	}
	verdict, reason = d.moveToSubmitAndEnter(
		ctx, sessionID, socket, tty, after, wanted, itemID,
	)
	return true, verdict, reason
}

// applyMultiToggles sends the toggles for wanted boxes that are not ticked yet,
// captures the menu again, and reports a terminal outcome when the menu closed.
func (d *menuSocketDeliverer) applyMultiToggles(
	ctx context.Context,
	sessionID, socket, tty string,
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
	itemID string,
) (MenuScreen, bool, DeliveryVerdict, string) {
	missing, refuse := missingToggleDigits(screen, question, wanted)
	if refuse != "" {
		return screen, true, DeliveryRefuse, refuse
	}
	sentNow, err := d.sendToggles(ctx, sessionID, socket, itemID, missing)
	if err != nil {
		return screen, true, DeliveryRetry, "send toggle into dtach socket failed: " + err.Error()
	}
	after := screen
	if sentNow != "" {
		after, err = d.capturer.Capture(ctx, sessionID, socket, tty)
		if err != nil {
			return screen, true, DeliveryRetry,
				"menu capture after toggles failed: " + err.Error()
		}
	}
	if after.Open {
		return after, false, "", ""
	}
	if sentNow == "" {
		return after, true, DeliveryRefuse, "menu closed before Submit; nothing submitted"
	}
	return after, true, DeliveryRefuse, d.refuseStray(
		ctx, sessionID, socket, tty, after, sentNow, itemID,
	)
}

// missingToggleDigits returns the digits for wanted rows not yet ticked.
func missingToggleDigits(
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
) ([]string, string) {
	missing := make([]string, 0, len(wanted))
	for _, label := range wanted {
		digit, ok := digitFor(screen, question, label)
		if !ok {
			return nil, "menu row for " + strconv.Quote(label) + " not found"
		}
		if digit < 1 || digit > 9 {
			return nil, "menu row for " + strconv.Quote(label) + " has digit " +
				strconv.Itoa(digit) + " outside 1-9; nothing sent"
		}
		if menuRowTicked(screen, question, label) {
			continue
		}
		missing = append(missing, strconv.Itoa(digit))
	}
	return missing, ""
}

// sendToggles sends the digits and records them as the card's in-flight text.
func (d *menuSocketDeliverer) sendToggles(
	ctx context.Context,
	sessionID, socket, itemID string,
	digits []string,
) (string, error) {
	sentNow := ""
	for _, digit := range digits {
		if err := d.send(ctx, socket, digit); err != nil {
			return sentNow, err
		}
		sentNow += digit
		d.updateInFlight(sessionID, itemID, true, func(s *menuInFlight) {
			s.sentToggles = true
			s.sentText = sentNow
		})
	}
	return sentNow, nil
}

// moveToSubmitAndEnter moves the cursor from where the menu has it to Submit,
// verifies the Submit row, sends Enter and confirms the menu closed.
func (d *menuSocketDeliverer) moveToSubmitAndEnter(
	ctx context.Context,
	sessionID, socket, tty string,
	after MenuScreen,
	wanted []string,
	itemID string,
) (DeliveryVerdict, string) {
	if st, ok := d.inFlightState(sessionID, itemID); ok && st.sentEnter {
		return d.confirmSubmitted(ctx, sessionID, socket, tty, wanted)
	}
	currentRow, ok := menuCursorRow(after)
	if !ok {
		return DeliveryRefuse, "menu cursor is unreadable; nothing submitted"
	}
	targetRow := len(after.Options)
	if currentRow > targetRow {
		return DeliveryRefuse, "menu cursor is past Submit; nothing submitted"
	}
	for row := currentRow; row < targetRow; row++ {
		if err := d.send(ctx, socket, "\x1b[B"); err != nil {
			return DeliveryRetry, "send down-arrow into dtach socket failed: " + err.Error()
		}
	}
	submit, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return DeliveryRetry, "menu capture before submit failed: " + err.Error()
	}
	if !submit.Open || !submit.OnSubmit ||
		!strings.Contains(strings.ToLower(submit.Footer), "enter to confirm") {
		return DeliveryRefuse, "Submit row not verified (onSubmit=" +
			strconv.FormatBool(submit.OnSubmit) + ", footer=" + strconv.Quote(submit.Footer) +
			"); nothing submitted"
	}
	if err := d.send(ctx, socket, "\r"); err != nil {
		return DeliveryRetry, "send Enter into dtach socket failed: " + err.Error()
	}
	d.updateInFlight(sessionID, itemID, true, func(s *menuInFlight) {
		s.sentEnter = true
	})
	final, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return DeliveryRetry, "menu capture after submit failed: " + err.Error()
	}
	if final.Open {
		return DeliveryRetry, "picked " + strings.Join(wanted, ", ") +
			" in dtach session " + shortID(sessionID) + ", but the menu is still open"
	}
	return DeliveryOK, "picked " + strings.Join(wanted, ", ") +
		" in dtach session " + shortID(sessionID) + "; menu closed"
}

// confirmSubmitted checks a retry whose Enter was already sent. It never sends
// a second Enter: the menu closing is delivered, and a menu still open is a
// retry that waits for it to close.
func (d *menuSocketDeliverer) confirmSubmitted(
	ctx context.Context,
	sessionID, socket, tty string,
	wanted []string,
) (DeliveryVerdict, string) {
	submit, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return DeliveryRetry, "menu capture after Enter failed: " + err.Error()
	}
	if submit.Open {
		return DeliveryRetry, "Enter already sent for this card; menu still open"
	}
	return DeliveryOK, "picked " + strings.Join(wanted, ", ") +
		" in dtach session " + shortID(sessionID) + "; menu closed"
}

// menuRowTicked reports the option row for label currently carries a tick.
func menuRowTicked(screen MenuScreen, question MenuQuestion, label string) bool {
	for i, row := range screen.Options {
		if i < len(question.Labels) && row.Ticked &&
			normalizeMenuLabel(row.Label) == normalizeMenuLabel(label) {
			return true
		}
	}
	return false
}

// menuCursorRow returns the cursor's row index, with the Submit row at
// len(Options).
func menuCursorRow(screen MenuScreen) (int, bool) {
	if screen.OnSubmit {
		return len(screen.Options), true
	}
	if screen.Cursor >= 0 && screen.Cursor < len(screen.Options) {
		return screen.Cursor, true
	}
	return 0, false
}

// strayRecord is the persisted note that our printable keys landed in the
// composer after the menu closed before them. It is only ever removed when the
// composer holds exactly this text and nothing else, and only for the session
// the record names.
type strayRecord struct {
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	ItemID    string `json:"item_id,omitempty"`
}

// DefaultMenuSocketStateDir is where production keeps the menu-socket markers.
func DefaultMenuSocketStateDir() string {
	return menuSocketStateDir()
}

// strayPath returns the record path for a session, or false when the deliverer
// has no state folder (a spec must pass its own temporary one).
func (d *menuSocketDeliverer) strayPath(sessionID string) (string, bool) {
	if d.stateDir == "" {
		return "", false
	}
	return filepath.Join(
		d.stateDir,
		safeSessionFile(sessionID)+".stray",
	), true //nolint:gosec // session id restricted to [A-Za-z0-9-]
}

// readStrayRecord returns the session's stray record, when one exists and
// belongs to this session.
func (d *menuSocketDeliverer) readStrayRecord(sessionID string) (strayRecord, bool) {
	path, ok := d.strayPath(sessionID)
	if !ok {
		return strayRecord{}, false
	}
	raw, err := os.ReadFile(path) //nolint:gosec // confined to the state dir
	if err != nil {
		return strayRecord{}, false
	}
	var record strayRecord
	if err := json.Unmarshal(raw, &record); err != nil || record.Text == "" {
		return strayRecord{}, false
	}
	// ⚠️ A record naming another session (or none at all) is never acted on: a
	// leftover file must not let the deliverer type or clear anything in a
	// session it does not belong to.
	if record.SessionID != sessionID {
		return strayRecord{}, false
	}
	return record, true
}

// writeStrayRecord persists the stray text. It is a no-op without a state
// folder, so no spec can write into the real one by accident.
func (d *menuSocketDeliverer) writeStrayRecord(sessionID, text, itemID string) {
	path, ok := d.strayPath(sessionID)
	if !ok {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o750)
	raw, err := json.Marshal(strayRecord{SessionID: sessionID, Text: text, ItemID: itemID})
	if err != nil {
		return
	}
	_ = os.WriteFile(path, raw, 0o600) //nolint:gosec // confined to the state dir
}

// removeStrayRecord deletes the session's stray record.
func (d *menuSocketDeliverer) removeStrayRecord(sessionID string) {
	if path, ok := d.strayPath(sessionID); ok {
		_ = os.Remove(path) //nolint:gosec // confined to the state dir
	}
}

// refuseStray ends a delivery whose keys landed in the composer after the menu
// closed. It removes the stray text only when the composer holds exactly that
// text; anything else is left untouched and recorded so the next attempt can
// recognise it.
func (d *menuSocketDeliverer) refuseStray(
	ctx context.Context,
	sessionID, socket, tty string,
	screen MenuScreen,
	strayText, itemID string,
) string {
	composer := ComposerText(screen.Lines)
	if composer == "" {
		return "menu closed before the key; prompt is empty (not submitted)"
	}
	if composer != strayText {
		d.writeStrayRecord(sessionID, strayText, itemID)
		return "menu closed before the key; prompt holds " +
			strconv.Quote(composer) + " — not ours to delete (not submitted)"
	}
	cleaned, err := d.removeStray(ctx, sessionID, socket, tty, strayText)
	if err != nil || !cleaned {
		d.writeStrayRecord(sessionID, strayText, itemID)
		return "menu closed before the key; stray " +
			strconv.Quote(strayText) + " not removed from the prompt (not submitted)"
	}
	return "menu closed before the key; stray " +
		strconv.Quote(strayText) + " removed from the prompt (not submitted)"
}

// removeStray deletes exactly the stray runes with backspaces and verifies the
// composer is empty afterwards.
func (d *menuSocketDeliverer) removeStray(
	ctx context.Context,
	sessionID, socket, tty, strayText string,
) (bool, error) {
	backspaces := strings.Repeat("\x7f", utf8.RuneCountInString(strayText))
	if err := d.send(ctx, socket, backspaces); err != nil {
		return false, err
	}
	after, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return false, err
	}
	if after.Open {
		return false, nil
	}
	return ComposerText(after.Lines) == "", nil
}

// cleanStrayBeforeDelivery handles a persisted stray record before a new
// delivery: it cleans it only when the composer holds exactly the recorded
// text, and refuses otherwise without sending a key.
func (d *menuSocketDeliverer) cleanStrayBeforeDelivery(
	ctx context.Context,
	sessionID, socket, tty string,
) (bool, DeliveryVerdict, string) {
	record, ok := d.readStrayRecord(sessionID)
	if !ok {
		return false, DeliveryRetry, ""
	}
	screen, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "stray cleanup capture failed: " + err.Error()
	}
	if screen.Open {
		return true, DeliveryRefuse, "stray " + strconv.Quote(record.Text) +
			" pending in the prompt; menu is open — not touched"
	}
	composer := ComposerText(screen.Lines)
	if composer == "" {
		d.removeStrayRecord(sessionID)
		return false, DeliveryRetry, ""
	}
	if composer != record.Text {
		return true, DeliveryRefuse, "stray " + strconv.Quote(record.Text) +
			" pending but the prompt holds " + strconv.Quote(composer) +
			" — not ours to delete"
	}
	cleaned, err := d.removeStray(ctx, sessionID, socket, tty, record.Text)
	if err != nil || !cleaned {
		return true, DeliveryRefuse, "stray " + strconv.Quote(record.Text) +
			" not removed from the prompt"
	}
	d.removeStrayRecord(sessionID)
	return false, DeliveryRetry, ""
}

// verifyTicks requires exactly the wanted boxes ticked and the Other row
// untouched; the cursor position is reconciled by the caller.
func verifyTicks(screen MenuScreen, question MenuQuestion, wanted []string) string {
	wantSet := map[string]bool{}
	for _, label := range wanted {
		wantSet[normalizeMenuLabel(label)] = true
	}
	for i, row := range screen.Options {
		if i >= len(question.Labels) {
			if row.Ticked || row.OtherText != "" ||
				normalizeMenuLabel(row.Label) != "Type something else" {
				return "menu's Other row carries text " + strconv.Quote(row.OtherText) +
					" after the toggles"
			}
			continue
		}
		want := wantSet[normalizeMenuLabel(question.Labels[i])]
		if row.Ticked != want {
			return "after toggles the menu shows option " + strconv.Itoa(i+1) + " ticked=" +
				strconv.FormatBool(row.Ticked) + ", wanted ticked=" + strconv.FormatBool(want) +
				"; nothing more sent"
		}
	}
	return ""
}

// winchCapturer captures a menu through a second dtach client attached with
// -r winch at one column less than the session's own width.
type winchCapturer struct {
	stateDir string
	// attachFn and sizeFn are test seams; production leaves them nil.
	attachFn func(
		ctx context.Context,
		socket string,
		rows, cols, restoreCols int,
		window time.Duration,
	) ([]byte, error)
	sizeFn func(ctx context.Context, tty string) (int, int)
}

// newWinchCapturer creates the production winch capturer.
func newWinchCapturer() MenuCapturer {
	return &winchCapturer{
		stateDir: menuSocketStateDir(),
	}
}

// menuSocketStateDir is where the width marker lives, so a killed probe heals.
func menuSocketStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "attention-controller-menu-socket")
	}
	return filepath.Join(home, ".local", "state", "attention-controller", "menu-socket")
}

// Capture attaches the winch probe, reads the repaint, restores the width and
// detaches. The width is restored on every path (defer), and a marker file
// remembers the original width across a killed helper.
func (c *winchCapturer) Capture(
	ctx context.Context,
	sessionID, socket, tty string,
) (MenuScreen, error) {
	rows, cols := c.currentSize(ctx, tty)
	marker := filepath.Join(
		c.stateDir,
		safeSessionFile(sessionID),
	) //nolint:gosec // session id restricted to [A-Za-z0-9-]
	if raw, err := os.ReadFile(marker); err == nil { //nolint:gosec // marker path is confined to the state dir
		if r, k, ok := parseSize(string(raw)); ok {
			// Heal a width left shrunk by a killed probe: attach at the original
			// size (a different size from the shrunk one), which redraws and sets
			// it back.
			if _, healErr := c.attach(ctx, socket, r, k, k, 400*time.Millisecond); healErr != nil {
				glog.V(2).Infof(
					"menu-socket: heal attach failed for session %s: %v",
					shortID(sessionID), healErr,
				)
			}
			// ⚠️ The marker's size is the original width whether or not the heal
			// attach ran: the normal capture below restores to it, so a failed
			// heal cannot leave the session permanently shrunk by one column.
			rows, cols = r, k
		}
		_ = os.Remove(marker) //nolint:gosec // marker path is confined to the state dir
	}
	_ = os.MkdirAll(c.stateDir, 0o750)
	_ = os.WriteFile( //nolint:gosec // marker path is confined to the state dir
		marker, []byte(strconv.Itoa(rows)+" "+strconv.Itoa(cols)), 0o600,
	)
	defer func() {
		// Restore the original width before detaching; the attach helper's defer
		// restores the size it was given.
		_ = os.Remove(marker) //nolint:gosec // marker path is confined to the state dir
	}()
	raw, err := c.attach(ctx, socket, rows, cols-1, cols, 2*time.Second)
	if err != nil {
		return MenuScreen{}, err
	}
	lines := VTLines(raw, rows, cols)
	// A repaint that carries no visible text (measured live: the 6-byte clear
	// "\x1b[H\x1b[J" the TUI sends before its redraw) is not a screen: attach
	// again instead of returning an empty view the caller would read as closed.
	for attempt := 1; !hasVisibleLines(lines) && attempt < menuCaptureAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return MenuScreen{}, err
		}
		raw, err = c.attach(ctx, socket, rows, cols-1, cols, 2*time.Second)
		if err != nil {
			return MenuScreen{}, err
		}
		lines = VTLines(raw, rows, cols)
	}
	if !hasVisibleLines(lines) {
		// A blank repaint is not a closed menu: the single-question route would
		// read Open=false as "menu closed" and report delivered. It is a retry.
		return MenuScreen{}, errors.New(
			ctx, "menu capture shows no visible text after "+
				strconv.Itoa(menuCaptureAttempts)+" repaint attempts",
		)
	}
	screen := ParseMenuScreen(lines)
	if !screen.Open {
		return MenuScreen{Open: false, Lines: lines}, nil
	}
	return screen, nil
}

// menuCaptureAttempts bounds how often a capture re-attaches when the repaint
// carried no visible text.
const menuCaptureAttempts = 3

// hasVisibleLines reports whether the screen has any non-blank line.
func hasVisibleLines(lines []string) bool {
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			return true
		}
	}
	return false
}

// safeSessionFile restricts the marker file name to session-id characters.
func safeSessionFile(sessionID string) string {
	if sessionFileRe.MatchString(sessionID) {
		return sessionID
	}
	return "invalid-session"
}

var sessionFileRe = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// currentSize returns the session's current width, through the test seam when
// set.
func (c *winchCapturer) currentSize(ctx context.Context, tty string) (int, int) {
	if c.sizeFn != nil {
		return c.sizeFn(ctx, tty)
	}
	return c.sessionSize(ctx, tty)
}

// attach opens a second dtach client at rows x cols with -r winch, captures its
// repaint for the window, restores the size to rows x restoreCols, and detaches.
func (c *winchCapturer) attach(
	ctx context.Context,
	socket string,
	rows, cols, restoreCols int,
	window time.Duration,
) ([]byte, error) {
	if c.attachFn != nil {
		return c.attachFn(ctx, socket, rows, cols, restoreCols, window)
	}
	master, slave, err := OpenPTY(ctx, rows, cols)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = master.Close()
		_ = slave.Close()
	}()
	cmd, err := startDtachAttach(socket, slave)
	if err != nil {
		return nil, err
	}
	defer func() {
		restoreAndDetach(ctx, master, cmd, rows, restoreCols)
	}()
	start := time.Now()
	raw, ok := ReadPTYUntilQuiet(master, window, menuRepaintQuiet)
	return repaintBytes(ctx, raw, ok, time.Since(start), window)
}

// repaintBytes turns one winch capture into bytes. A capture with no data, or
// one that ran out the window without settling, is an error so the caller
// retries; it is never evidence that the menu closed.
func repaintBytes(
	ctx context.Context,
	raw string,
	ok bool,
	elapsed, window time.Duration,
) ([]byte, error) {
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, errors.New(ctx, "no repaint data within "+window.String())
	}
	if elapsed >= window {
		return nil, errors.New(ctx, "repaint did not settle within "+window.String())
	}
	return []byte(raw), nil
}

// menuRepaintQuiet is how long the winch repaint must be quiet to count as
// complete.
const menuRepaintQuiet = 200 * time.Millisecond

// startDtachAttach starts the second dtach client on the pty slave.
func startDtachAttach(socket string, slave *os.File) (*exec.Cmd, error) {
	//nolint:gosec // dtach and its flags are literals; socket comes from claude-wrapper dtach-sessions
	cmd := exec.Command("dtach", "-a", socket, "-r", "winch")
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

// restoreAndDetach restores the original width, signals the program to redraw,
// and ends the second client.
func restoreAndDetach(
	ctx context.Context,
	master *os.File,
	cmd *exec.Cmd,
	rows, restoreCols int,
) {
	_ = SetPTYSize(ctx, master, rows, restoreCols)
	_ = syscall.Kill(cmd.Process.Pid, syscall.SIGWINCH)
	time.Sleep(250 * time.Millisecond)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
	}
}

// sessionSize reads the session tty's size with TIOCGWINSZ, defaulting to 40x100.
func (c *winchCapturer) sessionSize(_ context.Context, tty string) (int, int) {
	if tty == "" {
		return 40, 100
	}
	file, err := os.OpenFile(tty, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return 40, 100
	}
	defer func() { _ = file.Close() }()
	ws, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Row == 0 || ws.Col <= 1 {
		return 40, 100
	}
	return int(ws.Row), int(ws.Col)
}

// parseSize parses "rows cols".
func parseSize(text string) (int, int, bool) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return 0, 0, false
	}
	rows, err1 := strconv.Atoi(fields[0])
	cols, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil || rows <= 0 || cols <= 1 {
		return 0, 0, false
	}
	return rows, cols, true
}
