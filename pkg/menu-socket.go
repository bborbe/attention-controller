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

// menuFooterToken is the footer fragment every menu draws.
const menuFooterToken = "esc to cancel"

var (
	menuOptionRe = regexp.MustCompile(`^\s*(❯)?\s*(\d+)\.\s*(?:\[(.*?)\]\s*)?(.*)$`)
	menuSubmitRe = regexp.MustCompile(`^\s*(❯)?\s*Submit\s*$`)
	ansiCSIRe    = regexp.MustCompile(`\x1b\[([0-9;?]*)([A-Za-z])`)
	ansiOtherRe  = regexp.MustCompile(`\x1b[()][0-9A-Za-z]|\x1b\][^\x07]*\x07`)
)

// ParseMenuScreen parses the LAST menu block drawn on the screen.
func ParseMenuScreen(lines []string) MenuScreen {
	screen := MenuScreen{Cursor: -1, Lines: lines}
	footer := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], menuFooterToken) {
			footer = i
			break
		}
	}
	if footer < 0 {
		return screen
	}
	screen.Footer = strings.TrimSpace(lines[footer])
	start := footer - 40
	if start < 0 {
		start = 0
	}
	options := make([]MenuOption, 0, 6)
	topOptionLine := -1
	for i := start; i < footer; i++ {
		line := lines[i]
		if m := menuSubmitRe.FindStringSubmatch(line); m != nil {
			if strings.TrimSpace(m[1]) != "" {
				screen.OnSubmit = true
				screen.Cursor = -1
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
		option := MenuOption{
			Digit:  digit,
			Label:  strings.TrimSpace(m[4]),
			Ticked: strings.TrimSpace(m[3]) != "",
		}
		options = append(options, option)
		if topOptionLine < 0 {
			topOptionLine = i
		}
	}
	if len(options) == 0 || topOptionLine < 0 {
		return screen
	}
	// Re-read the cursor from the option lines, since the regex above sees the
	// cursor per line.
	for i := start; i < footer; i++ {
		m := menuOptionRe.FindStringSubmatch(lines[i])
		if m == nil || strings.TrimSpace(m[1]) == "" {
			continue
		}
		digit, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		for idx := range options {
			if options[idx].Digit == digit {
				screen.Cursor = idx
			}
		}
	}
	screen.Options = options
	screen.Open = true
	// Question: the nearest non-blank line above the TOPMOST option row.
	questionLine := -1
	for i := topOptionLine - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		screen.Question = trimmed
		questionLine = i
		break
	}
	// Header: the "Ask · <header>" line above the question.
	for i := questionLine - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Ask") {
			screen.Header = trimmed
		}
		break
	}
	return screen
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
	if rows <= 0 {
		rows = 40
	}
	if cols <= 0 {
		cols = 100
	}
	grid := make([][]rune, rows)
	put := func(r, c int, ch rune) {
		if r < 0 || r >= rows || c < 0 || c >= cols {
			return
		}
		for len(grid[r]) <= c {
			grid[r] = append(grid[r], ' ')
		}
		grid[r][c] = ch
	}
	clearRow := func(r int) {
		if r >= 0 && r < rows {
			grid[r] = nil
		}
	}
	text := string(raw)
	row, col := 0, 0
	for i := 0; i < len(text); {
		ch := text[i]
		if ch == '\x1b' {
			if loc := ansiCSIRe.FindStringSubmatchIndex(text[i:]); loc != nil {
				params := text[i+loc[2] : i+loc[3]]
				cmd := text[i+loc[4] : i+loc[5]]
				ps := make([]int, 0, 2)
				for _, part := range strings.Split(params, ";") {
					if n, err := strconv.Atoi(part); err == nil {
						ps = append(ps, n)
					}
				}
				p1 := func() int {
					if len(ps) > 0 {
						return ps[0]
					}
					return 1
				}
				switch cmd {
				case "H":
					if len(ps) >= 2 {
						row, col = ps[0]-1, ps[1]-1
					} else {
						row, col = 0, 0
					}
				case "G":
					col = p1() - 1
				case "A":
					row -= p1()
				case "B":
					row += p1()
				case "C":
					col += p1()
				case "D":
					col -= p1()
				case "K":
					if len(ps) > 0 && ps[0] == 2 {
						clearRow(row)
					} else if len(ps) > 0 && ps[0] == 0 && row >= 0 && row < rows {
						if col < len(grid[row]) {
							grid[row] = grid[row][:col]
						}
					}
				case "J":
					for r := row; r < rows; r++ {
						clearRow(r)
					}
				}
				if row < 0 {
					row = 0
				}
				if col < 0 {
					col = 0
				}
				i += loc[1]
				continue
			}
			if loc := ansiOtherRe.FindStringIndex(text[i:]); loc != nil {
				i += loc[1]
				continue
			}
			i++
			continue
		}
		switch ch {
		case '\r':
			col = 0
			i++
		case '\n':
			row++
			col = 0
			i++
		case '\x07':
			i++
		default:
			r, size := utf8.DecodeRuneInString(text[i:])
			put(row, col, r)
			col++
			i += size
		}
	}
	out := make([]string, rows)
	for r := range grid {
		out[r] = strings.TrimRight(string(grid[r]), " ")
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
	run      func(ctx context.Context, name string, args ...string) ([]byte, error)
	send     func(ctx context.Context, socket, text string) error
	pause    time.Duration

	mu          sync.Mutex
	lastAttempt map[string]time.Time
	now         func() time.Time
}

// NewMenuSocketDeliverer creates the socket menu deliverer.
func NewMenuSocketDeliverer(writer PaneTextWriter) MenuSocketDeliverer {
	return &menuSocketDeliverer{
		writer:   writer,
		capturer: newWinchCapturer(),
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			return exec.CommandContext(runCtx, name, args...).Output()
		},
		send: func(ctx context.Context, socket, text string) error {
			runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(runCtx, "dtach", "-p", socket)
			cmd.Stdin = strings.NewReader(text)
			return cmd.Run()
		},
		pause:       defaultMenuSocketPause,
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
) (bool, DeliveryVerdict, string) {
	sessionID, ok := itemSessionID(ctx, item)
	if !ok {
		return false, DeliveryRetry, "no session id"
	}
	socket, attached, dtach := d.resolveSocket(ctx, sessionID)
	if !dtach || !attached {
		return false, DeliveryRetry, "not a dtach-attached session"
	}
	if len(questions) != 1 {
		return true, DeliveryRefuse, "multi-question menu is not supported on the socket route"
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
	screen, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture failed: " + err.Error()
	}
	if !screen.Open {
		return true, DeliveryRefuse,
			"session " + shortID(sessionID) + " shows no open menu — answered in the terminal or closed"
	}
	if reason := verifyMenuScreen(screen, item, question, wanted); reason != "" {
		return true, DeliveryRefuse, reason
	}
	if question.Multi {
		return d.deliverMulti(ctx, sessionID, socket, tty, screen, question, wanted)
	}
	return d.deliverSingle(ctx, sessionID, socket, tty, screen, question, wanted)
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

// verifyMenuScreen checks the captured menu is the card's own, open, untouched
// menu: same question, same option set, cursor on the first option row, no
// ticked boxes, no Other text.
func verifyMenuScreen(screen MenuScreen, item Item, question MenuQuestion, _ []string) string {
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
	rows := screen.Options
	if len(rows) != len(question.Labels)+1 {
		return "menu shows " + strconv.Itoa(len(rows)) + " rows, card has " +
			strconv.Itoa(len(question.Labels)) + " options"
	}
	for i, label := range question.Labels {
		row := rows[i]
		rowLabel := row.Label
		if row.IsOther || row.OtherText != "" {
			return "menu option " + strconv.Itoa(i+1) + " is not the card's option"
		}
		if normalizeMenuLabel(rowLabel) != normalizeMenuLabel(label) {
			return "menu option " + strconv.Itoa(i+1) + " is " + strconv.Quote(rowLabel) +
				", card has " + strconv.Quote(label)
		}
	}
	other := rows[len(rows)-1]
	if other.Ticked || other.OtherText != "" ||
		normalizeMenuLabel(other.Label) != "Type something else" {
		return "menu's Other row carries text " + strconv.Quote(other.OtherText) +
			" — the operator is using the menu"
	}
	for _, row := range rows {
		if row.Ticked {
			return "menu already has a ticked option — the operator is using the menu"
		}
	}
	if screen.OnSubmit || screen.Cursor != 0 {
		return "menu cursor is not on its first option — the operator is using the menu"
	}
	if !strings.Contains(screen.Footer, "to navigate") {
		return "menu footer is unexpected: " + strconv.Quote(screen.Footer)
	}
	if question.Multi && !strings.Contains(screen.Footer, "space to toggle") &&
		!strings.Contains(screen.Footer, "to confirm") {
		return "multi-select menu footer is unexpected: " + strconv.Quote(screen.Footer)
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
) (bool, DeliveryVerdict, string) {
	digit, ok := digitFor(screen, question, wanted[0])
	if !ok {
		return true, DeliveryRefuse, "menu row for " + strconv.Quote(wanted[0]) + " not found"
	}
	if err := d.send(ctx, socket, strconv.Itoa(digit)); err != nil {
		return true, DeliveryRetry, "send digit into dtach socket failed: " + err.Error()
	}
	after, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture after key failed: " + err.Error()
	}
	if after.Open {
		return true, DeliveryRetry, "picked " + strconv.Quote(wanted[0]) +
			" in dtach session " + shortID(sessionID) + ", but the menu is still open"
	}
	if composer := ComposerText(after.Lines); composer != "" &&
		strings.Contains(composer, strconv.Itoa(digit)) {
		return true, DeliveryRefuse, "menu closed before the key; digit " +
			strconv.Itoa(digit) + " left in the prompt (not submitted)"
	}
	return true, DeliveryOK, "picked " + strconv.Quote(wanted[0]) +
		" in dtach session " + shortID(sessionID) + "; menu closed"
}

// deliverMulti toggles the wanted boxes, verifies exactly those are ticked,
// moves to Submit, verifies the cursor is there, and only then presses Enter.
func (d *menuSocketDeliverer) deliverMulti(
	ctx context.Context,
	sessionID, socket, tty string,
	screen MenuScreen,
	question MenuQuestion,
	wanted []string,
) (bool, DeliveryVerdict, string) {
	digits := make([]string, 0, len(wanted))
	for _, label := range wanted {
		digit, ok := digitFor(screen, question, label)
		if !ok {
			return true, DeliveryRefuse, "menu row for " + strconv.Quote(label) + " not found"
		}
		digits = append(digits, strconv.Itoa(digit))
	}
	for _, digit := range digits {
		if err := d.send(ctx, socket, digit); err != nil {
			return true, DeliveryRetry, "send toggle into dtach socket failed: " + err.Error()
		}
	}
	after, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture after toggles failed: " + err.Error()
	}
	if !after.Open {
		composer := ComposerText(after.Lines)
		return true, DeliveryRefuse, "menu closed before the toggles; prompt holds " +
			strconv.Quote(composer) + " (not submitted)"
	}
	if reason := verifyTicks(after, question, wanted); reason != "" {
		return true, DeliveryRefuse, reason
	}
	// Move the cursor down to the Submit row: one row per option row (including
	// the Other row).
	downs := len(after.Options)
	for i := 0; i < downs; i++ {
		if err := d.send(ctx, socket, "\x1b[B"); err != nil {
			return true, DeliveryRetry, "send down-arrow into dtach socket failed: " + err.Error()
		}
	}
	submit, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture before submit failed: " + err.Error()
	}
	if !submit.Open || !submit.OnSubmit || !strings.Contains(submit.Footer, "enter to confirm") {
		return true, DeliveryRefuse, "Submit row not verified (onSubmit=" +
			strconv.FormatBool(submit.OnSubmit) + ", footer=" + strconv.Quote(submit.Footer) +
			"); nothing submitted"
	}
	if err := d.send(ctx, socket, "\r"); err != nil {
		return true, DeliveryRetry, "send Enter into dtach socket failed: " + err.Error()
	}
	final, err := d.capturer.Capture(ctx, sessionID, socket, tty)
	if err != nil {
		return true, DeliveryRetry, "menu capture after submit failed: " + err.Error()
	}
	if final.Open {
		return true, DeliveryRetry, "picked " + strings.Join(wanted, ", ") +
			" in dtach session " + shortID(sessionID) + ", but the menu is still open"
	}
	return true, DeliveryOK, "picked " + strings.Join(wanted, ", ") +
		" in dtach session " + shortID(sessionID) + "; menu closed"
}

// verifyTicks requires exactly the wanted boxes ticked and the cursor unchanged.
func verifyTicks(screen MenuScreen, question MenuQuestion, wanted []string) string {
	if screen.OnSubmit || screen.Cursor != 0 {
		return "menu cursor moved off its first option — the operator is using the menu"
	}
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
	run      func(ctx context.Context, name string, args ...string) ([]byte, error)
	openPTY  func() (*os.File, *os.File, error)
	now      func() time.Time
}

// newWinchCapturer creates the production winch capturer.
func newWinchCapturer() MenuCapturer {
	return &winchCapturer{
		stateDir: menuSocketStateDir(),
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return exec.CommandContext(runCtx, name, args...).Output()
		},
		openPTY: openPTY,
		now:     time.Now,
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
	rows, cols := c.sessionSize(ctx, tty)
	marker := filepath.Join(c.stateDir, sessionID+".size")
	if raw, err := os.ReadFile(marker); err == nil {
		if r, k, ok := parseSize(string(raw)); ok {
			// Heal a width left shrunk by a killed probe: attach at the original
			// size (a different size from the shrunk one), which redraws and sets
			// it back.
			c.attach(ctx, socket, r, k, 400*time.Millisecond)
			rows, cols = r, k
		}
		_ = os.Remove(marker)
	}
	_ = os.MkdirAll(c.stateDir, 0o755)
	_ = os.WriteFile(marker, []byte(strconv.Itoa(rows)+" "+strconv.Itoa(cols)), 0o644)
	defer func() {
		// Restore the original width before detaching; the attach helper's defer
		// restores the size it was given.
		_ = os.Remove(marker)
	}()
	raw, err := c.attach(ctx, socket, rows, cols-1, 2*time.Second)
	if err != nil {
		return MenuScreen{}, err
	}
	lines := VTLines(raw, rows, cols)
	screen := ParseMenuScreen(lines)
	if !screen.Open {
		return MenuScreen{Open: false, Lines: lines}, nil
	}
	return screen, nil
}

// attach opens a second dtach client at the given size with -r winch, captures
// its repaint for the window, restores the size to originalCols, and detaches.
func (c *winchCapturer) attach(
	ctx context.Context,
	socket string,
	rows, cols int,
	window time.Duration,
) ([]byte, error) {
	// The attach size is cols-1; the restore size is the original cols.
	restoreCols := cols + 1
	master, slave, err := c.openPTY()
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = master.Close()
		_ = slave.Close()
	}()
	if err := unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{
		Row: uint16(rows), Col: uint16(cols),
	}); err != nil {
		return nil, err
	}
	cmd := exec.Command("dtach", "-a", socket, "-r", "winch")
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		// Restore the session width on every path, then detach.
		_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{
			Row: uint16(rows), Col: uint16(restoreCols),
		})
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
	}()
	var mu sync.Mutex
	buf := make([]byte, 0, 4096)
	done := make(chan struct{})
	go func() {
		defer close(done)
		chunk := make([]byte, 8192)
		for {
			n, readErr := master.Read(chunk)
			if n > 0 {
				mu.Lock()
				buf = append(buf, chunk[:n]...)
				mu.Unlock()
			}
			if readErr != nil {
				return
			}
		}
	}()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		mu.Lock()
		snapshot := append([]byte(nil), buf...)
		mu.Unlock()
		if len(snapshot) > 0 {
			screen := ParseMenuScreen(VTLines(snapshot, rows, restoreCols))
			if screen.Open || strings.Contains(string(snapshot), "❯") && len(snapshot) > 1500 {
				// Enough drawn; stop waiting early.
				break
			}
		}
		select {
		case <-ctx.Done():
			break
		case <-time.After(60 * time.Millisecond):
		}
	}
	mu.Lock()
	out := append([]byte(nil), buf...)
	mu.Unlock()
	return out, nil
}

// sessionSize reads the session tty's size, defaulting to 40x100.
func (c *winchCapturer) sessionSize(ctx context.Context, tty string) (int, int) {
	if tty == "" {
		return 40, 100
	}
	raw, err := c.run(ctx, "stty", "-f", tty, "size")
	if err != nil {
		return 40, 100
	}
	if rows, cols, ok := parseSize(string(raw)); ok {
		return rows, cols
	}
	return 40, 100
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
