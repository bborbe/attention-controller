// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	bberrors "github.com/bborbe/errors"
	"github.com/golang/glog"
	"golang.org/x/text/width"
)

// ComposerState is what a pane's input line currently holds.
//
// The composer is the LAST glyph line: echoed prompts above it carry the same
// glyph. Only an empty composer may be typed into — a line holding text is the
// operator's own half-typed input, and Enter would submit it.
type ComposerState string

const (
	// ComposerEmpty is an input line with nothing after the prompt glyph.
	ComposerEmpty ComposerState = "empty"
	// ComposerBusy is an input line holding text.
	ComposerBusy ComposerState = "busy"
	// ComposerUnknown is a pane that could not be read, or that draws no
	// composer. ⚠️ It is deliberately NOT collapsed into `empty`: treating an
	// unreadable composer as empty is what types into a pane whose state was
	// never seen.
	ComposerUnknown ComposerState = "unknown"
	// ComposerDialog is a pane showing a dialog — a menu, a permission prompt, or
	// any other modal that owns the next keystroke.
	//
	// ⚠️ A dialog is NOT a busy composer. A menu row `❯ 1.` reads as `busy` under
	// the plain composer parse, and Enter into a dialog selects an option the
	// operator never chose. Every keystroke of a delivery — the typed line, each
	// Enter — is refused while this state is showing.
	ComposerDialog ComposerState = "dialog"
)

// ComposerObservation is one read of a pane's input line: the state, plus the
// line's own content when it holds text.
//
// ⚠️ The content is what lets the carrier tell its OWN leftover line from text a
// human typed. Both read `busy`; only the content separates them, and the
// difference decides whether the text may ever be cleaned up.
type ComposerObservation struct {
	// State is the composer's classified state.
	State ComposerState
	// Line is the composer's content after the prompt glyph, trimmed. It is set
	// only when State is ComposerBusy.
	Line string
	// Rows is the draft split into the rows the pane draws. A wrapped draft is
	// several rows; comparing them row-by-row is what lets the carrier tell its
	// own line from a shorter draft that merely shares its tail.
	Rows []string
	// Live reports that the line was drawn at the bottom of the pane, within
	// liveComposerRows of its last non-blank row.
	//
	// ⚠️ The state scan is deliberately wider than this, so a pane whose input
	// sits under a tall status panel is still classified. But a KEYSTROKE must
	// only be sent into a LIVE composer: an echoed copy of the carrier's own line
	// further up the transcript would otherwise authorise Enter after the real
	// input stopped being drawn.
	Live bool
}

// composerPromptGlyph is the prompt marker that opens the composer line.
//
// It is the `❯` character. Echoed prompts above the composer carry the same
// glyph, which is why the state is read from the LAST matching line rather than
// the first.
const composerPromptGlyph = "❯"

// paneTextTimeout bounds one `wezterm get-text` / `send-text` call.
//
// ⚠️ Without it the call inherits the caller's context, which is routinely a
// long-lived stream or a delivery sweep with no deadline — and `send-text` into
// a busy or wedged pane is the call that can eat a whole sweep slice on its
// own. Measured 2026-11-13: `scan_context_crossings=18.319s` inside a 6 s
// budget, the cost being iterations rather than one call.
const paneTextTimeout = 2 * time.Second

// PaneTextWriter extends PaneActivator with the TEXT half of the pane
// capability: reading a pane's visible text and typing into it.
//
// ⚠️ It EXTENDS the existing PaneActivator rather than replacing it, because
// activation already exists on master and the watcher port only needs the text
// half. A second pane abstraction would be a second place for the tty and
// pane-id semantics to drift.
type PaneTextWriter interface {
	PaneActivator

	// SendText writes text into the pane WITHOUT submitting it. Enter is sent
	// separately, and only once the text is drawn — sent as one burst the TUI
	// swallowed the `\r` and left the answer sitting unsubmitted (measured
	// 2026-09-29, pane 88).
	SendText(ctx context.Context, pane int, text string) error

	// ComposerState reports what the pane's input line holds.
	ComposerState(ctx context.Context, pane int) ComposerState

	// ObserveComposer reads the pane once and reports both the state and the
	// line's own content.
	//
	// ⚠️ ONE read. The carrier takes this observation immediately before every
	// keystroke it sends, so a second read inside this call would widen the gap
	// between what was observed and what the keystroke assumes.
	ObserveComposer(ctx context.Context, pane int) ComposerObservation

	// Text returns the pane's visible text, and whether it could be read.
	Text(ctx context.Context, pane int) (string, bool)

	// PaneTTY returns the pane's tty device, or "" when the pane does not
	// resolve. It is how delivery proves the pane is still this session's.
	PaneTTY(ctx context.Context, pane int) string

	// ListPanes returns the live pane listing, or an error when it could not be
	// read at all. ⚠️ The error is not decoration: "no panes" and "could not ask"
	// are different facts, and only the first licenses a claim about a pane.
	ListPanes(ctx context.Context) (map[int]Pane, error)

	// SessionTTY returns the tty of the session's own live process, or "" when
	// the session has no live process with a tty or the lookup could not run.
	// ⚠️ It cannot tell those apart; callers that decide delivery must use
	// SessionTTYLookup.
	SessionTTY(ctx context.Context, sessionID string) string

	// SessionTTYLookup returns the session's tty and tells a lookup that could
	// not run apart from a session that provably has no terminal.
	//
	// ⚠️ `SessionTTYLookupFailed` is a failed READ — an unreadable registry or
	// a `ps` that errored or timed out — and is NOT proof the session has no
	// terminal. A caller must retry it rather than refuse as "no live process
	// with a tty", which is the refusal a live session whose lookup timed out
	// used to receive.
	SessionTTYLookup(ctx context.Context, sessionID string) (string, SessionTTYState)

	// SessionPane asks the wrapper which pane holds the session's terminal. Found is
	// false when the wrapper resolves no pane (detached dtach session, no registry
	// entry, or an unreadable answer).
	SessionPane(ctx context.Context, sessionID string) SessionPaneResult

	// SessionEntry returns the session's registry record, or false when there is
	// none. The delivery path needs the pid (is the process alive?), the
	// entrypoint (is the session pane-less by construction?) and the cwd (the
	// routine policy's workspace boundary).
	SessionEntry(ctx context.Context, sessionID string) (SessionEntry, bool)
}

// SessionEntry is the part of a session registry record the delivery path reads.
type SessionEntry struct {
	// SessionID is the session's own id.
	SessionID string
	// PID is the session process's pid, or 0 when the record carries none.
	PID int
	// Entrypoint is the process's entrypoint, e.g. `sdk-cli`.
	Entrypoint string
	// CWD is the session's working directory.
	CWD string
}

// NewWrapperPaneTextWriter creates the text writer the delivery carrier uses,
// over the claude-wrapper pane client. The client owns the WezTerm CLI, so this
// process holds no subprocess of its own.
func NewWrapperPaneTextWriter(client *PaneClient) PaneTextWriter {
	return &wrapperPaneTextWriter{client: client}
}

type wrapperPaneTextWriter struct {
	client *PaneClient
	// sessionsDirOverride replaces the registry directory in specs; empty uses
	// the home registry.
	sessionsDirOverride string
	// psTimeout bounds one `ps` tty lookup; zero means paneTextTimeout. A
	// field so a spec can shorten it without waiting two seconds per attempt.
	psTimeout time.Duration
	// psFunc replaces the real `ps` invocation in specs; nil runs `ps`.
	psFunc func(ctx context.Context, pid int) (string, error)
	// dtachSnapshotFunc replaces the real `ps` process snapshot in specs; nil
	// runs `ps`. A field so a spec can model a killed or timed-out snapshot.
	dtachSnapshotFunc func(ctx context.Context) (dtachSnapshot, error)
	// dtachProcFunc replaces the real single-pid `ps` read in specs; nil runs
	// `ps`. A field so a spec can model a timeout, a failed read or a replaced
	// process without a real one.
	dtachProcFunc func(ctx context.Context, pid int) (dtachProcRow, error)
	// dtachIdentitiesMu guards dtachIdentities, the identity the last lookup
	// resolved per session, which the pre-write check compares against.
	dtachIdentitiesMu sync.Mutex
	dtachIdentities   map[string]dtachIdentity
	// registry caches the session registry's parsed files and each session's
	// tty lookup, so a lookup for an unchanged registry re-reads no file.
	registryOnce sync.Once
	registry     *sessionRegistryCache
}

// sessionRegistry returns the writer's session-registry cache, creating it on
// first use so a spec-built writer needs no constructor call.
func (w *wrapperPaneTextWriter) sessionRegistry() *sessionRegistryCache {
	w.registryOnce.Do(func() {
		w.registry = newSessionRegistryCache()
	})
	return w.registry
}

// Activate delegates to the client, so the writer is a PaneActivator by
// construction rather than by a parallel implementation.
func (w *wrapperPaneTextWriter) Activate(ctx context.Context, pane string) error {
	return w.client.Activate(ctx, pane)
}

// SendText writes text into the pane without submitting it.
//
// ⚠️ The wrapper sends it with `--no-paste`: without it WezTerm routes the text
// through the paste path, which the TUI renders differently and which a
// bracketed-paste guard can swallow.
func (w *wrapperPaneTextWriter) SendText(ctx context.Context, pane int, text string) error {
	return w.client.SendText(ctx, pane, text)
}

// ComposerState reads the pane's input line.
func (w *wrapperPaneTextWriter) ComposerState(ctx context.Context, pane int) ComposerState {
	return w.ObserveComposer(ctx, pane).State
}

// ObserveComposer reads the pane once and classifies its input line.
//
// ⚠️ A dialog is classified BEFORE the composer line is trusted. An open menu
// carries the `❯` glyph on its selected row (`❯ 1. Yes`), so the plain composer
// parse reports `busy` and Enter would select an option instead of submitting
// anything.
func (w *wrapperPaneTextWriter) ObserveComposer(
	ctx context.Context,
	pane int,
) ComposerObservation {
	// ⚠️ Read WITH escapes: the composer's prompt suggestion is drawn faint and is
	// only distinguishable from a typed draft by its attribute (see
	// observeComposerText).
	text, ok := w.text(ctx, pane, true)
	if !ok {
		return ComposerObservation{State: ComposerUnknown}
	}
	return observeComposerText(text)
}

// observeComposerText classifies one captured pane text, which may carry SGR
// escapes (`get-text --escapes`) or be plain.
//
// ⚠️ It is a pure function so the parser is exercised against captured pane text
// rather than against an injected state — the injection let a parser defect and
// a test both pass.
//
// ⚠️ FAINT text is not part of the draft. After idle compaction Claude Code draws
// a predicted next prompt in the empty composer, faint (SGR 2): `❯ ESC[0;2m/compact`.
// Read without attributes it is indistinguishable from a human's draft, so every
// board answer to that pane was refused as "composer holds text this delivery did
// not type" and its card reopened (measured 2026-12-06, panes 12, 14, 5). The
// draft is therefore read from the faint-free rendering; everything else — the
// dialog footer, the live bound — still reads every visible character.
func observeComposerText(text string) ComposerObservation {
	lines, drafts := splitPaneText(text)
	composerAt := -1
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-composerScanLines; i-- {
		if strings.HasPrefix(lines[i], composerPromptGlyph) {
			composerAt = i
			break
		}
	}
	if composerAt < 0 {
		// No composer near the bottom. ⚠️ An older echoed prompt higher up is NOT
		// the input line: accepting one would type into a pane whose real input
		// was never seen.
		return ComposerObservation{State: ComposerUnknown}
	}
	// ⚠️ A multi-word suggestion draws its SEPARATING spaces at normal weight
	// (pane 14: `ESC[0;2mapprove ESC[0m ESC[0;2mRecord …`), so removing the faint
	// runs leaves a row of spaces that would read as a human's space-only draft.
	// Whitespace on a row that drew faint text belongs to the suggestion; a
	// space-only draft with no faint text on its row stays busy.
	if draft := composerContent(drafts[composerAt]); draft != composerContent(lines[composerAt]) &&
		strings.TrimSpace(draft) == "" {
		drafts[composerAt] = composerPromptGlyph
	}
	rows := composerRows(drafts, composerAt)
	// ⚠️ The draft's own wrapped rows sit BELOW the composer glyph, inside the
	// window hasDialogFooter reads. A draft that quotes a menu footer ("space to
	// toggle" / "enter to select") therefore classified its own pane as a dialog,
	// the carrier refused Enter, and the line sat unsubmitted in the composer
	// (2026-12-15, pane 18). Skip the draft's own rows: a real dialog's footer
	// sits under its option rows, which composerRows also collects.
	if hasDialogFooter(lines, composerAt+len(rows)) {
		return ComposerObservation{State: ComposerDialog}
	}
	content := strings.Join(rows, "")
	live := composerIsLive(lines, composerAt, len(rows))
	if content == "" || isComposerPlaceholder(content) {
		return ComposerObservation{State: ComposerEmpty, Live: live}
	}
	if isMenuRow(composerContent(drafts[composerAt]), lines) {
		return ComposerObservation{State: ComposerDialog, Live: live}
	}
	return ComposerObservation{
		State: ComposerBusy,
		Line:  content,
		Rows:  rows,
		Live:  live,
	}
}

// splitPaneText splits captured pane text into rows twice: `lines` holds every
// visible character, `drafts` the same rows with faint (SGR 2) runs removed.
// Escape sequences and carriage returns are dropped from both, so plain text
// yields two identical slices.
//
// ⚠️ The faint attribute is tracked across rows, not reset per row: a terminal
// keeps SGR state over a line break.
//
// ⚠️ Cursor-column and cursor-forward escapes (`ESC[<n>G`, `ESC[<n>C`) are NOT
// dropped: the Claude Code v2.1.357 TUI draws the composer's spaces with them
// between words, so dropping them concatenated the words (`Operatoranswer,`)
// and a detached dtach delivery never matched its own typed line.
func splitPaneText(text string) ([]string, []string) {
	var lines, drafts []string
	var line, draft strings.Builder
	faint := false
	col := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch c {
		case '\n':
			lines = append(lines, line.String())
			drafts = append(drafts, draft.String())
			line.Reset()
			draft.Reset()
			col = 0
		case '\r':
		case 0x1b:
			var move cursorMove
			i, faint, move = skipEscape(text, i, faint)
			col = padCursor(&line, &draft, faint, col, move)
		default:
			line.WriteByte(c)
			if !faint {
				draft.WriteByte(c)
			}
			if c == '\t' {
				col = (col/8 + 1) * 8
			} else if utf8.RuneStart(c) {
				r, _ := utf8.DecodeRuneInString(text[i:])
				col += runeWidth(r)
			}
		}
	}
	lines = append(lines, line.String())
	drafts = append(drafts, draft.String())
	return lines, drafts
}

// cursorMove is one horizontal cursor motion a captured escape draws: 'G' is an
// absolute column (CHA, `ESC[<n>G`), 'C' a forward move (CUF, `ESC[<n>C`). The
// zero value is no motion.
type cursorMove struct {
	kind byte
	n    int
}

// padCursor writes the spaces a cursor move skips over and returns the column
// after it. A backward move writes nothing: the builder cannot un-write text
// already appended.
func padCursor(line, draft *strings.Builder, faint bool, col int, move cursorMove) int {
	var target int
	switch move.kind {
	case 'G':
		target = move.n - 1
	case 'C':
		target = col + move.n
	default:
		return col
	}
	if target <= col {
		return col
	}
	gap := strings.Repeat(" ", target-col)
	line.WriteString(gap)
	if !faint {
		draft.WriteString(gap)
	}
	return target
}

// runeWidth is the number of terminal cells a rune occupies: 0 for control
// characters and combining marks, 2 for East Asian wide/fullwidth runes, 1
// otherwise. A tab is handled by the caller as the next 8-column stop.
func runeWidth(r rune) int {
	if r < 0x20 || r == 0x7f {
		return 0
	}
	if r < 0x7f {
		return 1
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

// skipEscape consumes the escape sequence starting at text[i] (an ESC byte) and
// returns the index of its last byte, the faint state after it, and any
// horizontal cursor move the sequence draws. Only SGR (`CSI … m`) changes the
// state and only CHA/CUF (`CSI … G`, `CSI … C`) move the cursor; OSC, charset
// designations and every other sequence are skipped whole.
func skipEscape(text string, i int, faint bool) (int, bool, cursorMove) {
	if i+1 >= len(text) {
		return i, faint, cursorMove{}
	}
	switch text[i+1] {
	case '[':
		j := i + 2
		for j < len(text) && (text[j] < 0x40 || text[j] > 0x7e) {
			j++
		}
		if j >= len(text) {
			return len(text) - 1, faint, cursorMove{}
		}
		switch text[j] {
		case 'm':
			faint = applySGR(text[i+2:j], faint)
		case 'G':
			return j, faint, cursorMove{kind: 'G', n: csiParam(text[i+2 : j])}
		case 'C':
			return j, faint, cursorMove{kind: 'C', n: csiParam(text[i+2 : j])}
		}
		return j, faint, cursorMove{}
	case ']':
		return skipOSC(text, i), faint, cursorMove{}
	case '(', ')', '*', '+':
		// Charset designation: ESC ( B.
		return min(i+2, len(text)-1), faint, cursorMove{}
	}
	return i + 1, faint, cursorMove{}
}

// csiParam returns the first parameter of a CSI sequence as a positive number.
// An omitted, zero or malformed parameter is the ECMA-48 default, 1.
func csiParam(params string) int {
	first, _, _ := strings.Cut(params, ";")
	n, err := strconv.Atoi(first)
	if err != nil || n <= 0 {
		return 1
	}
	return n
}

// skipOSC returns the index of the last byte of the OSC sequence (e.g. a
// hyperlink) starting at text[i]; it ends at BEL or ST (ESC \).
func skipOSC(text string, i int) int {
	for j := i + 2; j < len(text); j++ {
		if text[j] == 0x07 {
			return j
		}
		if text[j] == 0x1b && j+1 < len(text) && text[j+1] == '\\' {
			return j + 1
		}
	}
	return len(text) - 1
}

// applySGR returns the faint state after one SGR parameter list.
//
// ⚠️ Extended colours carry their own numeric arguments (`38;2;r;g;b`,
// `38;5;n`) — a literal `2` among them is a colour component, not faint.
func applySGR(params string, faint bool) bool {
	if params == "" {
		return false
	}
	fields := strings.Split(params, ";")
	for k := 0; k < len(fields); k++ {
		switch fields[k] {
		case "", "0", "22":
			faint = false
		case "2":
			faint = true
		case "38", "48", "58":
			if k+1 < len(fields) {
				switch fields[k+1] {
				case "5":
					k += 2
				case "2":
					k += 4
				}
			}
		}
	}
	return faint
}

// composerRows returns the composer's rows, first row first.
//
// ⚠️ A continuation row counts ONLY when it is indented: the TUI draws the
// composer's own wrap indented, while a suggestion, a dialog footer or a status
// row starts at column 0. Absorbing those would make a stray row part of the
// draft and let a non-draft row decide whether an Enter is safe.
func composerRows(lines []string, composerAt int) []string {
	first := composerContent(lines[composerAt])
	// ⚠️ Strip the row's padding, but never down to nothing: a draft of a single
	// space is a human's input and must stay busy, not read as empty. The TUI's
	// own padding can be non-breaking spaces (U+00A0) as well as ASCII spaces —
	// the composer draws `❯` + U+00A0 and pads the row with them, and trimming
	// only ASCII spaces left a 109-character answer line with three trailing
	// U+00A0 bytes that matched no wanted line (composerHoldsLine false).
	if trimmed := strings.TrimRight(first, composerPadding); trimmed != "" {
		first = trimmed
	}
	rows := []string{first}
	for i := composerAt + 1; i < len(lines); i++ {
		row := strings.TrimRight(lines[i], composerPadding)
		if row == "" || isSeparatorRow(strings.TrimSpace(row)) {
			break
		}
		if !strings.HasPrefix(row, " ") && !strings.HasPrefix(row, "\t") {
			// Column 0: a suggestion, a footer or a status row — not the draft.
			break
		}
		content := strings.TrimLeft(row, " \t")
		if isComposerHintRow(content) {
			// ⚠️ The TUI can draw its own mode hint directly under the composer
			// row, above the separator rule, indented like a wrapped continuation
			// (`  ⏵⏵ auto mode on (shift+tab to cycle)`). It is the TUI's line,
			// never a continuation of the draft — absorbing it made a complete
			// answer line read as a draft plus foreign text.
			break
		}
		rows = append(rows, content)
	}
	return rows
}

// composerPadding is the whitespace the TUI pads a composer row with: ASCII
// spaces and non-breaking spaces (U+00A0).
const composerPadding = " \u00a0"

// composerHintPrefix is the leading text of the TUI's own mode hint rows
// (`⏵⏵ auto mode on (shift+tab to cycle)`, `⏵⏵ accept edits on`, `⏵⏵ plan mode
// on`, `⏵⏵ bypass permissions on`): the glyph pair and its space. A draft
// continuation never starts with the double-glyph prompt.
const composerHintPrefix = "⏵⏵ "

// isComposerHintRow reports whether a row is one of the TUI's own hint rows.
func isComposerHintRow(row string) bool {
	return strings.HasPrefix(strings.TrimSpace(row), composerHintPrefix)
}

// composerPlaceholders are the hints the TUI draws INSIDE the composer when it
// holds no draft.
//
// ⚠️ They are not text. A busy session queues a typed message and replaces the
// draft with `Press up to edit queued messages`; reading that hint as a draft
// made every delivery to the pane refuse with "composer holds text this delivery
// did not type" — 529 lines in one afternoon, captured 2026-12-04 on pane 729
// (`e2 9d af c2 a0` + `Press up to edit queued messages`).
//
// The list is evidence-driven: add a string only after capturing it from a live
// pane, never from memory.
var composerPlaceholders = []string{
	"Press up to edit queued messages",
	// ⚠️ Captured on Claude Code v2.1.357: the idle composer draws
	// `❯` + U+00A0 + `Try` + `ESC[7G` + `"edit` + `ESC[13G` + `<filepath>` +
	// `ESC[24G` + `to…"`. With the cursor-column gaps restored it is exactly this
	// text; reading it as a draft refused every fresh idle session with
	// "composer holds text this delivery did not type".
	`Try "edit <filepath> to…"`,
}

// isComposerPlaceholder reports whether the composer's content is one of the
// TUI's own hints rather than a draft.
func isComposerPlaceholder(content string) bool {
	for _, placeholder := range composerPlaceholders {
		if content == placeholder {
			return true
		}
	}
	return false
}

// isSeparatorRow reports whether a row is the horizontal rule the TUI draws under
// the input.
func isSeparatorRow(row string) bool {
	trimmed := strings.Trim(row, "─═")
	return trimmed == "" && row != ""
}

// composerIsLive reports whether the input box is drawn at the bottom of the
// pane: a separator rule sits below the composer, and at most liveComposerRows
// non-blank rows sit below that rule.
//
// ⚠️ The bound is measured from the RULE, never from the glyph. The rows between
// the glyph and the rule are the draft's own wrap, and counting them was the
// 2026-12-08 defect: a wake line is a whole Bash command and wraps to 3–6 rows by
// itself, so with the status panel already at 3–5 the sum crossed the bound and
// the carrier refused every keystroke into exactly the panes it exists to type
// into. The line sat in the composer until the operator pressed Enter by hand.
// Measured on the live board: 356 of 370 `composer is not drawn at the bottom of
// the pane` refusals were on the Fleet Manager's pane, 149 of them in one hour.
//
// ⚠️ The rule is what distinguishes the live input from an ECHO higher up the
// transcript. Counting from the draft's end alone would not: a Claude Code
// transcript indents its rows, so composerRows absorbs them as continuations and
// the echo would read as live with nothing below it. A pane with no rule under
// the glyph is an echo, and no keystroke is sent into it.
//
// ⚠️ The status panel under the rule is three to five rows in the observed
// layout and grows with the task list, so this bound is not zero. It is still far
// tighter than composerScanLines, which exists to CLASSIFY a pane, not to
// authorise a keystroke.
func composerIsLive(lines []string, composerAt int, draftRows int) bool {
	below := 0
	seenRule := false
	for i := composerAt + draftRows; i < len(lines) && i <= composerAt+composerScanLines; i++ {
		row := strings.TrimSpace(lines[i])
		if row == "" {
			continue
		}
		if !seenRule {
			if isComposerHintRow(row) {
				// The TUI's own mode hint drawn between the composer and the rule
				// is not part of the draft and not a barrier to the rule.
				continue
			}
			if !isSeparatorRow(row) {
				return false
			}
			seenRule = true
			continue
		}
		below++
	}
	return seenRule && below <= liveComposerRows
}

// composerContent strips the prompt glyph and the single padding character it
// draws.
//
// ⚠️ Exactly ONE padding character, and it may be a NON-BREAKING SPACE. Live
// panes draw `❯` + U+00A0 (bytes `e2 9d af c2 a0 0a`), while a scratch shell
// draws `❯` + an ASCII space; stripping only the ASCII space made a genuinely
// empty composer read `busy` with a line of U+00A0 on every real pane, and the
// carrier then refused to type. A human's space-only draft is `❯` + padding +
// a space, so it still reads busy rather than empty.
func composerContent(line string) string {
	content := strings.TrimPrefix(line, composerPromptGlyph)
	if strings.HasPrefix(content, "\u00a0") {
		return strings.TrimPrefix(content, "\u00a0")
	}
	return strings.TrimPrefix(content, " ")
}

// hasDialogFooter reports whether a dialog footer is drawn BELOW the composer
// line and its own wrapped draft rows.
//
// ⚠️ Searching the whole viewport was wrong: an answer whose own text contains
// "Enter to select" made its composer read as a dialog and blocked its own
// submission. The footer a menu draws sits under the options, i.e. below the
// selected row that carries the glyph — and the composer's own wrapped draft
// rows sit there too, so the scan starts after them (2026-12-15: a wake line
// quoting "(no 'space to toggle' footer)" classified its own pane as a dialog
// and sat unsubmitted in the composer).
func hasDialogFooter(lines []string, start int) bool {
	for i := start; i < len(lines) && i <= start+menuScanLines; i++ {
		if hasMenuMark(lines[i]) {
			return true
		}
	}
	return false
}

// isMenuRow reports whether the composer line is a dialog's selected row rather
// than typed text.
//
// ⚠️ A numbered line alone is NOT enough: an operator's answer legitimately
// reads `1. Rebase`. The row counts only when the same pane also draws a second
// numbered row nearby — which is what a menu does and a typed answer never does.
func isMenuRow(content string, lines []string) bool {
	if !menuRowPattern.MatchString(content) {
		return false
	}
	rows := 0
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-menuScanLines; i-- {
		line := strings.TrimSpace(strings.TrimPrefix(lines[i], composerPromptGlyph))
		if menuRowPattern.MatchString(line) {
			rows++
		}
	}
	return rows >= 2
}

// menuRowPattern matches one numbered row of an open dialog.
//
// ⚠️ `\s` in RE2 is ASCII-only, so a row drawn as `1.` + U+00A0 would read as
// typed text rather than a dialog row. The NBSP class is explicit for that.
var menuRowPattern = regexp.MustCompile(`^\d+\.[\s\x{00a0}]`)

// menuScanLines bounds how far up the pane a second numbered row is looked for.
// A dialog is drawn at the bottom, so a numbered line in the scrollback must not
// turn a typed answer into a dialog.
const menuScanLines = 12

// composerScanLines bounds how far up the pane the composer is looked for when
// CLASSIFYING a pane.
//
// ⚠️ Generous on purpose. The input sits above a status panel that is routinely
// six lines tall (model, mode, background tasks, the task list) and grows with
// the task list; an eight-line bound missed the composer on live panes and
// returned `unknown`, which blocks every delivery to them. `get-text` returns the
// viewport, so this bound is most of a pane — what protects a keystroke is
// composerIsLive and the fact that `busy` never types, not this number.
const composerScanLines = 40

// liveComposerRows is how many non-blank rows may sit below the input box's rule
// for a KEYSTROKE to be sent into the composer.
//
// ⚠️ Much tighter than composerScanLines, and measured against the status panel
// ALONE — the draft's own wrapped rows no longer count (see composerIsLive). The
// observed panel is three to five rows (rule, model, mode, then the `⏺ main` task
// list at one row per running task), so twelve leaves a manager room for six
// running tasks; an echoed copy of the carrier's own line further up the
// transcript is still far below this bound and is not mistaken for live input.
const liveComposerRows = 12

// Text returns the pane's visible text.
func (w *wrapperPaneTextWriter) Text(ctx context.Context, pane int) (string, bool) {
	return w.text(ctx, pane, false)
}

// text returns the pane's visible text, with its SGR/OSC escapes when escapes is
// set.
func (w *wrapperPaneTextWriter) text(ctx context.Context, pane int, escapes bool) (string, bool) {
	raw, err := w.client.ReadText(ctx, pane, escapes)
	if err != nil {
		glog.V(2).Infof("read pane %d failed: %v", pane, err)
		return "", false
	}
	return raw, true
}

// PaneTTY returns the pane's tty device, or "".
func (w *wrapperPaneTextWriter) PaneTTY(ctx context.Context, pane int) string {
	panes, err := w.client.List(ctx)
	if err != nil {
		return ""
	}
	target, ok := panes[pane]
	if !ok {
		return ""
	}
	return target.TTYName
}

// ListPanes returns the live pane listing.
func (w *wrapperPaneTextWriter) ListPanes(ctx context.Context) (map[int]Pane, error) {
	return w.client.List(ctx)
}

// SessionEntry returns the session's registry record.
func (w *wrapperPaneTextWriter) SessionEntry(
	ctx context.Context,
	sessionID string,
) (SessionEntry, bool) {
	record, ok, _ := w.sessionRegistry().lookup(ctx, w.sessionsDir(), sessionID)
	if !ok {
		return SessionEntry{}, false
	}
	return SessionEntry{
		SessionID:  record.SessionID,
		PID:        record.PID,
		Entrypoint: record.Entrypoint,
		CWD:        record.CWD,
	}, true
}

// SessionTTYState is what one terminal lookup proved about a session.
type SessionTTYState string

const (
	// SessionTTYFound means the session's live process reports a tty.
	SessionTTYFound SessionTTYState = "found"
	// SessionTTYNoTerminal means the lookup PROVED the session has no live
	// process with a tty: no registry record, a dead pid, or a live process
	// whose tty is empty or `??`.
	SessionTTYNoTerminal SessionTTYState = "no-terminal"
	// SessionTTYLookupFailed means the lookup itself could not run — the
	// registry was unreadable, or `ps` errored or timed out. It is not a
	// statement about the session's terminal.
	SessionTTYLookupFailed SessionTTYState = "lookup-failed"
)

// SessionTTY returns the tty of the session's own live process, or "".
//
// ⚠️ It collapses every non-found state — no record, dead pid, live process
// with no tty, and a failed lookup — into "". The registry record is matched
// by `sessionId`, not by the file name (the file is named by pid). Callers
// that decide delivery read SessionTTYLookup instead.
func (w *wrapperPaneTextWriter) SessionTTY(ctx context.Context, sessionID string) string {
	tty, _ := w.SessionTTYLookup(ctx, sessionID)
	return tty
}

// SessionTTYLookup returns the session's tty and the state the lookup proved.
//
// ⚠️ The states are not interchangeable: a failed `ps` (error or timeout) or an
// unreadable registry is `SessionTTYLookupFailed` and must be retried, while a
// dead pid, an absent registry record, or a live process reporting no tty is
// `SessionTTYNoTerminal` and stays the no-terminal refusal. A dead pid is
// checked before `ps` runs, so `ps` failing on a gone process reads as absent
// rather than as a failed lookup.
func (w *wrapperPaneTextWriter) SessionTTYLookup(
	ctx context.Context,
	sessionID string,
) (string, SessionTTYState) {
	record, ok, err := w.sessionRegistry().lookup(ctx, w.sessionsDir(), sessionID)
	if err != nil {
		return "", SessionTTYLookupFailed
	}
	if !ok || record.PID <= 0 {
		return "", SessionTTYNoTerminal
	}
	alive, unknown := processState(record.PID)
	if unknown {
		return "", SessionTTYLookupFailed
	}
	if !alive {
		return "", SessionTTYNoTerminal
	}
	if tty, state, cached := w.sessionRegistry().cachedTTY(sessionID, record.PID); cached {
		return tty, state
	}
	timeout := w.psTimeout
	if timeout <= 0 {
		timeout = paneTextTimeout
	}
	psCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := w.runPS(psCtx, record.PID)
	if err != nil {
		return "", SessionTTYLookupFailed
	}
	tty := strings.TrimSpace(raw)
	if tty == "" || tty == "??" {
		w.sessionRegistry().storeTTY(sessionID, record.PID, "", SessionTTYNoTerminal)
		return "", SessionTTYNoTerminal
	}
	if !strings.HasPrefix(tty, "/dev/") {
		tty = "/dev/" + tty
	}
	w.sessionRegistry().storeTTY(sessionID, record.PID, tty, SessionTTYFound)
	return tty, SessionTTYFound
}

// runPS runs `ps -o tty= -p <pid>`. A test seam replaces it through psFunc.
func (w *wrapperPaneTextWriter) runPS(ctx context.Context, pid int) (string, error) {
	if w.psFunc != nil {
		return w.psFunc(ctx, pid)
	}
	// #nosec G204 -- the command and flags are compile-time literals; the only
	// variable is a numeric pid read from the local registry, passed as its own
	// argument (never through a shell).
	cmd := exec.CommandContext(ctx, "ps", "-o", "tty=", "-p", strconv.Itoa(pid))
	raw, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// SessionPane asks the wrapper which pane holds the session's terminal.
func (w *wrapperPaneTextWriter) SessionPane(
	ctx context.Context,
	sessionID string,
) SessionPaneResult {
	res, err := w.client.SessionPane(ctx, sessionID)
	if err != nil {
		glog.V(2).Infof("session pane %s failed: %v", sessionID, err)
		return SessionPaneResult{}
	}
	return res
}

// sessionsDir is where the session registry lives. It is a method so a spec can
// construct the writer without touching the real registry when it only exercises
// the pane half.
func (w *wrapperPaneTextWriter) sessionsDir() string {
	if w.sessionsDirOverride != "" {
		return w.sessionsDirOverride
	}
	return defaultSessionRegistryDir()
}

// sessionProcessRecord is the part of a registry entry the tty resolution reads.
type sessionProcessRecord struct {
	SessionID  string `json:"sessionId"`
	PID        int    `json:"pid"`
	Entrypoint string `json:"entrypoint"`
	CWD        string `json:"cwd"`
	// Status is Claude Code's own live status for the session (`idle`, `busy`,
	// `shell`, `waiting`), written by the CLI itself.
	Status string `json:"status"`
	// ProcStart is the session process's start time in UTC (`Wed Dec 23
	// 23:50:08 2026`); a pid whose start time differs names another process.
	ProcStart string `json:"procStart"`
	// ParkedJobID names the background job this interactive session was parked
	// on when it continued under a new session id (`parkedJobId` in the
	// registry). Empty for a session that is not parked.
	ParkedJobID string `json:"parkedJobId"`
	// JobID is the background job id the session runs as (`jobId` in the
	// registry). Claude Code writes the SHORT job id here (the first 8 chars of
	// the session id, e.g. "1a2b3c4d"), not the full session id — the same value
	// a parked interactive record names in ParkedJobID.
	JobID string `json:"jobId"`
	// Kind is the registry record's kind (`interactive`, `bg`).
	Kind string `json:"kind"`
}

// ParkedSessionState is what one parked-session lookup proved.
type ParkedSessionState string

const (
	// ParkedSessionFound means exactly one parked record names the job and its
	// process is alive and matches the record.
	ParkedSessionFound ParkedSessionState = "found"
	// ParkedSessionNotFound means the registry proves no usable parked record:
	// none, several, a dead pid or a start-time mismatch.
	ParkedSessionNotFound ParkedSessionState = "not-found"
	// ParkedSessionLookupFailed means the registry or the process read could
	// not be read: retry, never refuse on a failed read.
	ParkedSessionLookupFailed ParkedSessionState = "lookup-failed"
)

// ParkedSessionLookup is an optional PaneTextWriter interface: the interactive
// session parked on the background job a continued session runs as, when the
// registry proves it.
type ParkedSessionLookup interface {
	ParkedSessionFor(ctx context.Context, sessionID string) (SessionEntry, ParkedSessionState)
}

// ParkedSessionFor returns the interactive session parked on sessionID's
// background job, when exactly one record names it and that record's process
// is alive and is the one the record describes (pid and start time).
//
// ⚠️ The registry's parkedJobId is the SHORT job id (the `jobId` of the
// session's own registry record), not the full session id. The job id is
// resolved from the record whose sessionId is exactly sessionID; only when
// that record is missing or carries no jobId may a short parkedJobId match as
// a prefix of at least parkedJobIDMinPrefixLen characters of sessionID on an
// interactive record — and the caller's transcript chain check (continued-in)
// still proves the parked session continued into exactly this session id. A
// stale record, a dead or reused pid, several matching records or an ambiguous
// prefix answer not-found: a stale parkedJobId must never send an answer into
// another conversation. An unreadable registry or process list answers
// lookup-failed.
func (w *wrapperPaneTextWriter) ParkedSessionFor(
	ctx context.Context,
	sessionID string,
) (SessionEntry, ParkedSessionState) {
	records, ok := w.sessionRegistry().listParkedFor(ctx, w.sessionsDir(), sessionID)
	if !ok {
		return SessionEntry{}, ParkedSessionLookupFailed
	}
	if len(records) != 1 {
		return SessionEntry{}, ParkedSessionNotFound
	}
	record := records[0]
	if record.SessionID == "" || record.PID <= 0 || !processAlive(record.PID) {
		return SessionEntry{}, ParkedSessionNotFound
	}
	row, err := w.readDtachProc(ctx, record.PID)
	if err != nil {
		return SessionEntry{}, ParkedSessionLookupFailed
	}
	if !dtachStartMatches(record.ProcStart, row.Started) {
		return SessionEntry{}, ParkedSessionNotFound
	}
	return SessionEntry{
		SessionID:  record.SessionID,
		PID:        record.PID,
		Entrypoint: record.Entrypoint,
		CWD:        record.CWD,
	}, ParkedSessionFound
}

// sessionRegistryCache caches the session registry directory's parsed files
// across lookups, plus each session's tty lookup.
//
// ⚠️ The registry holds one file per live session (~145 files on this Mac) and
// a lookup for one session re-read and unmarshalled every one of them. The
// settle arm looks a gate's session up twice per 2 s tick (SessionEntry for the
// CWD, SessionTTYLookup for the tty), which measured 1.26 s of a 180 s profile
// (0.70 % of one core). A file is re-read only when its (size, mtime) stamp
// changed — the same stamp cache the session-record store and the transcript
// reader use — so a lookup against an unchanged registry reads no file content.
//
// ⚠️ The `ps` tty lookup is cached the same way, keyed by (session, pid): a
// process's controlling terminal does not change during its life, and a new pid
// for the same session misses the cache and runs `ps` again. Only a settled
// answer is cached — a `lookup-failed` state is retried next call.
type sessionRegistryCache struct {
	mu    sync.Mutex
	dir   string
	files map[string]sessionRegistryFileEntry
	ttys  map[string]sessionTTYCacheEntry
	// sessionFiles indexes sessionID → registry file name, learned on the scan
	// that found the session, so a lookup for a known session stats and re-reads
	// only that session's file instead of walking every changed file in the
	// directory.
	sessionFiles map[string]string
}

type sessionRegistryFileEntry struct {
	size   int64
	mtime  time.Time
	record sessionProcessRecord
	valid  bool
	err    error
}

type sessionTTYCacheEntry struct {
	pid   int
	tty   string
	state SessionTTYState
}

// sessionRegistryReadFile is the file read the registry cache performs; a test
// seam so a spec can count how many registry files were re-read.
var sessionRegistryReadFile = os.ReadFile

func newSessionRegistryCache() *sessionRegistryCache {
	return &sessionRegistryCache{
		files:        map[string]sessionRegistryFileEntry{},
		ttys:         map[string]sessionTTYCacheEntry{},
		sessionFiles: map[string]string{},
	}
}

// cachedTTY returns the cached tty answer for (sessionID, pid) when one is
// held for that exact pid.
func (c *sessionRegistryCache) cachedTTY(
	sessionID string,
	pid int,
) (string, SessionTTYState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.ttys[sessionID]
	if !ok || entry.pid != pid {
		return "", "", false
	}
	return entry.tty, entry.state, true
}

// storeTTY remembers a settled tty answer for (sessionID, pid).
func (c *sessionRegistryCache) storeTTY(
	sessionID string,
	pid int,
	tty string,
	state SessionTTYState,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ttys == nil {
		c.ttys = map[string]sessionTTYCacheEntry{}
	}
	c.ttys[sessionID] = sessionTTYCacheEntry{pid: pid, tty: tty, state: state}
}

// lookup finds the registry entry for sessionID, re-reading only files whose
// (size, mtime) stamp changed since the last lookup.
//
// ⚠️ It scans the directory rather than opening `<sessionID>.json`, because the
// registry names its files by pid. An unreadable directory or entry reports an
// error; a session with no registry record reports ok=false and no error.
//
// ⚠️ Once a session's registry file is known, the lookup is O(1): the index
// sessionID → file name lets it stat and re-read only that session's file, so
// ~150 continuously rewritten registry files cost nothing per lookup. A session
// not yet indexed (or an index entry whose file is gone or now names another
// session) falls back to the directory scan and learns the index from it.
//
// ⚠️ An unreadable or half-written entry does NOT abort the scan — another
// entry may be the session's own record. The scan continues, remembering the
// first read error; a failed lookup is reported only when the wanted session
// was not found and at least one entry could not be read, so one corrupt
// unrelated file cannot fail every lookup for ever.
func (c *sessionRegistryCache) lookup(
	ctx context.Context,
	sessionsDir string,
	sessionID string,
) (sessionProcessRecord, bool, error) {
	if sessionsDir == "" || sessionID == "" {
		return sessionProcessRecord{}, false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dir != sessionsDir {
		c.dir = sessionsDir
		c.files = map[string]sessionRegistryFileEntry{}
		c.ttys = map[string]sessionTTYCacheEntry{}
		c.sessionFiles = map[string]string{}
	}
	if name, ok := c.sessionFiles[sessionID]; ok {
		record, found, handled, err := c.lookupIndexed(ctx, sessionsDir, sessionID, name)
		if handled {
			return record, found, err
		}
	}
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return sessionProcessRecord{}, false, bberrors.Wrapf(
			ctx, err, "read session registry %s failed", sessionsDir,
		)
	}
	c.pruneAbsentFiles(entries)
	return c.findRecord(ctx, sessionsDir, sessionID, entries)
}

// listParked returns the registry records whose parkedJobId is jobID: the
// interactive sessions parked when they continued into that background job.
// ok is false when the scan could not complete (an unreadable directory, or
// the context was cancelled mid-scan): the caller retries rather than reading
// a partial scan as "not parked".
func (c *sessionRegistryCache) listParked(
	ctx context.Context,
	sessionsDir string,
	jobID string,
) ([]sessionProcessRecord, bool) {
	if jobID == "" {
		return nil, true
	}
	return c.listParkedMatching(ctx, sessionsDir, func(record sessionProcessRecord) bool {
		return record.ParkedJobID == jobID
	})
}

// listParkedMatching scans the registry and returns the valid records for
// which match is true. ok is false when the scan could not complete (an
// unreadable directory, an unreadable or unparsable entry, or a cancelled
// context): the caller retries rather than reading a partial scan as "not
// parked".
func (c *sessionRegistryCache) listParkedMatching(
	ctx context.Context,
	sessionsDir string,
	match func(sessionProcessRecord) bool,
) ([]sessionProcessRecord, bool) {
	if sessionsDir == "" {
		return nil, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dir != sessionsDir {
		c.dir = sessionsDir
		c.files = map[string]sessionRegistryFileEntry{}
		c.ttys = map[string]sessionTTYCacheEntry{}
		c.sessionFiles = map[string]string{}
	}
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return nil, false
	}
	c.pruneAbsentFiles(entries)
	var out []sessionProcessRecord
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		select {
		case <-ctx.Done():
			return nil, false
		default:
		}
		cached, entryErr := c.fileRecord(ctx, sessionsDir, entry)
		if entryErr != nil {
			// ⚠️ An entry that cannot be read or parsed may be the parked
			// record: a failed read is a lookup failure, never "not parked".
			return nil, false
		}
		if !cached.valid {
			continue
		}
		if match(cached.record) {
			out = append(out, cached.record)
		}
	}
	return out, true
}

// listParkedFor returns the registry records parked on the background job of
// sessionID.
//
// ⚠️ Claude Code writes the SHORT job id into parkedJobId (the `jobId` of the
// session's own registry record, e.g. "1a2b3c4d"), not the full session id. The
// job id is resolved from the record whose sessionId is exactly sessionID; a
// parked record matches when its parkedJobId equals that job id. When that
// record is missing or carries no jobId, a parkedJobId equal to sessionID (the
// full-id form) or a prefix of sessionID on an interactive record matches —
// the caller's transcript chain check (continued-in) proves the parked session
// continued into exactly this session id. ok is false when the registry could
// not be read.
func (c *sessionRegistryCache) listParkedFor(
	ctx context.Context,
	sessionsDir string,
	sessionID string,
) ([]sessionProcessRecord, bool) {
	if sessionsDir == "" || sessionID == "" {
		return nil, true
	}
	record, found, err := c.lookup(ctx, sessionsDir, sessionID)
	if err != nil {
		return nil, false
	}
	if found && record.JobID != "" {
		return c.listParked(ctx, sessionsDir, record.JobID)
	}
	return c.listParkedByPrefix(ctx, sessionsDir, sessionID)
}

// parkedJobIDMinPrefixLen is the shortest parkedJobId a prefix match accepts.
// Claude Code writes the 8-char short job id (the first 8 chars of the session
// id); a shorter parkedJobId would match many sessions by chance.
const parkedJobIDMinPrefixLen = 8

// parkedByPrefixMatch reports whether record is parked on sessionID by the
// full-id form or by a short job id prefix of at least parkedJobIDMinPrefixLen
// chars on an interactive record.
func parkedByPrefixMatch(record sessionProcessRecord, sessionID string) bool {
	parked := record.ParkedJobID
	if parked == "" {
		return false
	}
	if parked == sessionID {
		return true
	}
	return record.Kind == "interactive" &&
		len(parked) >= parkedJobIDMinPrefixLen &&
		len(parked) < len(sessionID) &&
		strings.HasPrefix(sessionID, parked)
}

// listParkedByPrefix returns the registry records whose parkedJobId is
// sessionID itself or a prefix of it of at least parkedJobIDMinPrefixLen chars
// on an interactive record. Several matches stay ambiguous and answer
// not-found; the caller's transcript chain check proves the parked session
// continued into exactly sessionID. ok is false when the registry could not be
// read.
func (c *sessionRegistryCache) listParkedByPrefix(
	ctx context.Context,
	sessionsDir string,
	sessionID string,
) ([]sessionProcessRecord, bool) {
	if sessionID == "" {
		return nil, true
	}
	return c.listParkedMatching(ctx, sessionsDir, func(record sessionProcessRecord) bool {
		return parkedByPrefixMatch(record, sessionID)
	})
}

// lookupIndexed serves a lookup for a session the index already maps to its
// registry file: only that one file is stat'ed and, when its stamp moved,
// re-read. handled=false means the index no longer holds the session (the file
// is gone, or a reused pid wrote another session's record into it), so the
// caller falls back to the directory scan.
func (c *sessionRegistryCache) lookupIndexed(
	ctx context.Context,
	sessionsDir string,
	sessionID string,
	name string,
) (sessionProcessRecord, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return sessionProcessRecord{}, false, true, err
	}
	info, err := os.Stat(filepath.Join(sessionsDir, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The indexed file is gone: a resumed session writes a new pid file
			// for the same sessionID, so drop the stale entry and let the caller
			// rescan rather than report the session not found.
			delete(c.sessionFiles, sessionID)
			delete(c.files, name)
			return sessionProcessRecord{}, false, false, nil
		}
		return sessionProcessRecord{}, false, true, bberrors.Wrapf(
			ctx, err, "stat session registry entry %s failed", name,
		)
	}
	if cached, ok := c.files[name]; ok &&
		cached.size == info.Size() && cached.mtime.Equal(info.ModTime()) &&
		cached.valid && cached.record.SessionID == sessionID {
		return cached.record, true, true, nil
	}
	raw, err := sessionRegistryReadFile(filepath.Join(sessionsDir, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Vanished between stat and read: drop the stale entry and rescan.
			delete(c.sessionFiles, sessionID)
			delete(c.files, name)
			return sessionProcessRecord{}, false, false, nil
		}
		return sessionProcessRecord{}, false, true, bberrors.Wrapf(
			ctx, err, "read session registry entry %s failed", name,
		)
	}
	var record sessionProcessRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return sessionProcessRecord{}, false, true, bberrors.Wrapf(
			ctx, err, "parse session registry entry %s failed", name,
		)
	}
	c.files[name] = sessionRegistryFileEntry{
		size: info.Size(), mtime: info.ModTime(), record: record, valid: true,
	}
	if record.SessionID != sessionID {
		// The pid was reused: the file now names another session. Drop the
		// stale index entry and let the caller rescan.
		delete(c.sessionFiles, sessionID)
		return sessionProcessRecord{}, false, false, nil
	}
	return record, true, true, nil
}

// pruneAbsentFiles drops cached entries whose registry file no longer exists,
// so the cache stays bounded by the live registry.
func (c *sessionRegistryCache) pruneAbsentFiles(entries []os.DirEntry) {
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			seen[entry.Name()] = struct{}{}
		}
	}
	for name := range c.files {
		if _, ok := seen[name]; !ok {
			delete(c.files, name)
		}
	}
	for sessionID, name := range c.sessionFiles {
		if _, ok := seen[name]; !ok {
			delete(c.sessionFiles, sessionID)
		}
	}
}

// findRecord scans the registry entries for sessionID's record.
func (c *sessionRegistryCache) findRecord(
	ctx context.Context,
	sessionsDir string,
	sessionID string,
	entries []os.DirEntry,
) (sessionProcessRecord, bool, error) {
	var firstErr error
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return sessionProcessRecord{}, false, ctx.Err()
		default:
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		cached, entryErr := c.fileRecord(ctx, sessionsDir, entry)
		if entryErr != nil && firstErr == nil {
			firstErr = entryErr
		}
		if cached.valid && cached.record.SessionID == sessionID {
			return cached.record, true, nil
		}
	}
	if firstErr != nil {
		return sessionProcessRecord{}, false, firstErr
	}
	return sessionProcessRecord{}, false, nil
}

// fileRecord returns one registry file's parsed record, re-reading the file
// only when its (size, mtime) stamp moved.
func (c *sessionRegistryCache) fileRecord(
	ctx context.Context,
	sessionsDir string,
	entry os.DirEntry,
) (sessionRegistryFileEntry, error) {
	name := entry.Name()
	info, infoErr := entry.Info()
	if infoErr != nil {
		// An entry removed between ReadDir and Info is gone, not unreadable;
		// only a real stat failure marks the lookup incomplete.
		if errors.Is(infoErr, os.ErrNotExist) {
			delete(c.files, name)
			return sessionRegistryFileEntry{}, nil
		}
		return sessionRegistryFileEntry{}, bberrors.Wrapf(
			ctx, infoErr, "stat session registry entry %s failed", name,
		)
	}
	if cached, ok := c.files[name]; ok &&
		cached.size == info.Size() && cached.mtime.Equal(info.ModTime()) {
		return cached, cached.err
	}
	raw, err := sessionRegistryReadFile(filepath.Join(sessionsDir, name))
	if err != nil {
		// An entry removed between ReadDir and ReadFile is gone, not
		// unreadable; only a real read failure marks the lookup incomplete.
		if errors.Is(err, os.ErrNotExist) {
			delete(c.files, name)
			return sessionRegistryFileEntry{}, nil
		}
		// ⚠️ A read failure that is not absence is transient: never cache it, so
		// the next lookup retries the read.
		return sessionRegistryFileEntry{}, bberrors.Wrapf(
			ctx, err, "read session registry entry %s failed", name,
		)
	}
	var record sessionProcessRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		// A half-written entry is re-read on the next lookup rather than cached
		// against its stamp: its completion moves the stamp, and caching the
		// failure would hide it until then.
		return sessionRegistryFileEntry{}, bberrors.Wrapf(
			ctx, err, "parse session registry entry %s failed", name,
		)
	}
	cached := sessionRegistryFileEntry{
		size: info.Size(), mtime: info.ModTime(), record: record, valid: true,
	}
	c.files[name] = cached
	if record.SessionID != "" {
		if c.sessionFiles == nil {
			c.sessionFiles = map[string]string{}
		}
		c.sessionFiles[record.SessionID] = name
	}
	return cached, nil
}

// processState reports whether pid names a live process, and whether the check
// itself could not run. A process owned by another user answers EPERM from
// signal 0 — that is ALIVE, not dead; only ESRCH proves it gone.
func processState(pid int) (alive bool, unknown bool) {
	if pid <= 0 {
		return false, false
	}
	process, err := findProcess(pid)
	if err != nil {
		return false, true
	}
	err = process.Signal(syscall.Signal(0))
	switch {
	case err == nil:
		return true, false
	case errors.Is(err, syscall.EPERM):
		return true, false
	case errors.Is(err, syscall.ESRCH), errors.Is(err, os.ErrProcessDone):
		return false, false
	default:
		return false, true
	}
}

// defaultSessionRegistryDir resolves ~/.claude/sessions.
func defaultSessionRegistryDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "sessions")
}

// Compile-time guard: the writer must satisfy its own interface.
var _ PaneTextWriter = (*wrapperPaneTextWriter)(nil)
