// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	berrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// composerGlyph is the TUI prompt glyph. Readiness is the composer glyph, not a
// fixed sleep — mirrors server/tab.mjs.
const composerGlyph = "❯"

// processTimeout bounds every wezterm / ps subprocess call.
const processTimeout = 20 * time.Second

// reloadResult is one pane's reload outcome.
type reloadResult struct {
	Pane string `json:"pane"`
	OK   bool   `json:"ok"`
	Why  string `json:"why"`
}

// Reload timing knobs. Package vars so a test can shrink them; production keeps
// the Python's 15 s readiness and 30 s settle windows.
var (
	reloadReadyTimeout  = 15 * time.Second
	reloadSettleTimeout = 30 * time.Second
	reloadPollInterval  = time.Second
)

// clock is the libtime clock the reload deadlines read from.
var clock = libtime.NewCurrentDateTime()

// Every escape shape a real `get-text --escapes` read carries, not just the SGR
// ones: CSI with private/intermediate bytes, OSC/DCS, charset selection and the
// remaining two-char escapes. A narrower pattern leaves those bytes in the
// visible text, where they read as non-faint characters and turn a genuinely
// empty composer into `not ready`.
var sgrPattern = regexp.MustCompile(
	`\x1b\[[0-?]*[ -/]*[@-~]` +
		`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)` +
		`|\x1b[PX^_][^\x1b]*\x1b\\` +
		`|\x1b[()][A-Za-z0-9]` +
		`|\x1b[@-Z\\-_]`,
)

var sgrAttrsPattern = regexp.MustCompile(`^\x1b\[([0-?]*)[ -/]*m$`)

// plainLine returns the line's visible text, with escape sequences removed.
func plainLine(line string) string {
	return sgrPattern.ReplaceAllString(line, "")
}

// sgrAttrs returns the parameter list of an SGR (`…m`) escape as ints, nil for
// anything else.
//
// An omitted parameter is 0, not a dropped one: `\x1b[m` is the reset form and
// `\x1b[1;;2m` carries an empty middle parameter; filtering empties out would
// leave no state change at all, so a bare reset would fail to clear faint.
func sgrAttrs(escape string) []int {
	match := sgrAttrsPattern.FindStringSubmatch(escape)
	if match == nil {
		return nil
	}
	body := match[1]
	if body == "" {
		return []int{0}
	}
	parts := strings.Split(body, ";")
	out := make([]int, 0, len(parts))
	for _, part := range parts {
		if isDigits(part) {
			if value, err := strconv.Atoi(part); err == nil {
				out = append(out, value)
				continue
			}
		}
		out = append(out, 0)
	}
	return out
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// visibleIsDim reports whether every visible character in segment is drawn
// faint (SGR 2), and some is.
//
// Parsed positionally, never by membership: a bare 2 is a parameter in
// `38;2;r;g;b` (truecolor) and `38;5;2` (256-colour index 2) as well as the
// faint attribute, so a `2 in params` test would read every truecolor escape as
// faint. Scoped to the visible text, not the whole segment: dim must hold for
// every visible character.
func visibleIsDim(segment string) bool {
	dim := false
	sawVisible := false
	pos := 0
	for _, loc := range sgrPattern.FindAllStringIndex(segment, -1) {
		visible, ok := scanVisible(segment[pos:loc[0]], dim)
		if !ok {
			return false
		}
		sawVisible = sawVisible || visible
		dim = applySGR(segment[loc[0]:loc[1]], dim)
		pos = loc[1]
	}
	visible, ok := scanVisible(segment[pos:], dim)
	if !ok {
		return false
	}
	return sawVisible || visible
}

// scanVisible reports whether text holds a visible character (saw) and whether
// every visible character in it is dim (allDim).
func scanVisible(text string, dim bool) (saw bool, allDim bool) {
	for _, ch := range text {
		if unicode.IsSpace(ch) {
			continue
		}
		saw = true
		if !dim {
			return saw, false
		}
	}
	return saw, true
}

// applySGR updates the faint state for one SGR escape. 38/48 introduce a colour
// whose sub-parameters are skipped; 2 sets faint, 0/22 cancel it.
func applySGR(escape string, dim bool) bool {
	params := sgrAttrs(escape)
	index := 0
	for index < len(params) {
		param := params[index]
		if param == 38 || param == 48 {
			index++
			if index < len(params) && params[index] == 5 {
				index += 2
			} else if index < len(params) && params[index] == 2 {
				index += 4
			}
			continue
		}
		switch param {
		case 0, 22:
			dim = false
		case 2:
			dim = true
		}
		index++
	}
	return dim
}

// composerLine returns the LAST line whose visible text starts with the prompt
// glyph, and whether one was found. Position — not the glyph alone — identifies
// the composer: every echoed submitted prompt above it carries the same glyph.
func composerLine(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(plainLine(lines[i]), composerGlyph) {
			return lines[i], true
		}
	}
	return "", false
}

// paneIsReady reports whether the composer is EMPTY — including when it holds
// only the TUI's dim placeholder. Text somebody typed is not dim, so a composer
// holding the operator's unsent answer is refused rather than concatenated with
// a reload command.
func paneIsReady(text string) bool {
	line, ok := composerLine(text)
	if !ok {
		return false
	}
	plain := plainLine(line)
	if strings.TrimSpace(strings.TrimPrefix(plain, composerGlyph)) == "" {
		return true
	}
	idx := strings.Index(line, composerGlyph)
	if idx < 0 {
		return false
	}
	return visibleIsDim(line[idx+len(composerGlyph):])
}

// paneInfo is one WezTerm pane-list entry, in list order.
type paneInfo struct {
	ID  string
	TTY string
}

// weztermPanes returns the panes from the WezTerm pane list in JSON form, or
// ok=false when the query could not run.
//
// ok=false, never an empty slice: a failed pane listing cannot prove a pane is
// absent any more than it can prove one is live, so no caller may read it as
// "nothing to reach".
func weztermPanes() ([]paneInfo, bool) {
	result := runProcess("wezterm", "cli", "list", "--format", "json")
	if result.startErr != nil || result.timedOut || result.exitCode != 0 {
		return nil, false
	}
	var entries []struct {
		PaneID  *int   `json:"pane_id"`
		TtyName string `json:"tty_name"`
	}
	if err := json.Unmarshal([]byte(result.stdout), &entries); err != nil {
		return nil, false
	}
	panes := make([]paneInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.PaneID == nil {
			return nil, false
		}
		panes = append(panes, paneInfo{ID: strconv.Itoa(*entry.PaneID), TTY: entry.TtyName})
	}
	return panes, true
}

// pidTTYs returns {pid: tty} for the pids `ps` knows about, or ok=false when
// `ps` could not run. An empty map is a positive "ps answered with nothing",
// distinct from a failed read.
func pidTTYs(pids []int) (map[int]string, bool) {
	if len(pids) == 0 {
		return map[int]string{}, true
	}
	parts := make([]string, 0, len(pids))
	for _, pid := range pids {
		parts = append(parts, strconv.Itoa(pid))
	}
	result := runProcess("ps", "-o", "pid=,tty=", "-p", strings.Join(parts, ","))
	// `ps` exits non-zero when some pid is gone; its stdout is still the answer
	// (Python ignores the returncode). Only a start failure is "could not run".
	if result.startErr != nil || result.timedOut {
		return nil, false
	}
	out := map[int]string{}
	for _, line := range strings.Split(result.stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && isDigits(fields[0]) {
			pid, err := strconv.Atoi(fields[0])
			if err == nil {
				out[pid] = fields[1]
			}
		}
	}
	return out, true
}

// panesForPIDs joins pids to pane ids by the tty, which both `ps` and wezterm
// carry. ok=false when either read failed; an empty map when both answered and
// nothing joined.
func panesForPIDs(pids []int) (map[int]string, bool) {
	panes, ok := weztermPanes()
	if !ok {
		return nil, false
	}
	byTTY := map[string]string{}
	for _, pane := range panes {
		tty := strings.Replace(pane.TTY, "/dev/", "", 1)
		if tty == "" {
			continue
		}
		if _, exists := byTTY[tty]; !exists {
			byTTY[tty] = pane.ID
		}
	}
	ttys, ok := pidTTYs(pids)
	if !ok {
		return nil, false
	}
	out := map[int]string{}
	for pid, tty := range ttys {
		if pane, exists := byTTY[tty]; exists {
			out[pid] = pane
		}
	}
	return out, true
}

// reloadPane types `/reload-plugins` into an idle pane and confirms the reload
// landed. Nothing is activated: `send-text --pane-id` reaches a pane in an
// inactive tab.
//
// Success is the newest marker for this pid changing — never the pre-reload
// version directory's mtime. A reload writes a NEW `.in_use/<pid>` entry under
// the installed version and never touches the old one.
func reloadPane(paneID string, pid int, cacheDir, marketplace, plugin string) reloadResult {
	before := newestMarker(cacheDir, marketplace, plugin, pid)
	if before == nil {
		return reloadResult{
			Pane: paneID,
			OK:   false,
			Why:  "no marker before the send — unverified",
		}
	}
	if failure, ok := waitForComposerReady(paneID); !ok {
		return failure
	}
	if failure, ok := sendReload(paneID); !ok {
		return failure
	}
	return waitForMarkerMove(paneID, pid, before, cacheDir, marketplace, plugin)
}

// waitForComposerReady polls the pane until the composer is empty, returning
// (failure, false) when it cannot prove readiness or the deadline passes.
func waitForComposerReady(paneID string) (reloadResult, bool) {
	deadline := clock.Now().Time().Add(reloadReadyTimeout)
	for clock.Now().Time().Before(deadline) {
		probe := runProcess("wezterm", "cli", "get-text", "--pane-id", paneID, "--escapes")
		if probe.timedOut {
			// A slow read is retried inside the readiness deadline, never aborted
			// on: a busy machine would otherwise end the whole lever here.
			continue
		}
		if probe.startErr != nil {
			return reloadResult{
				Pane: paneID,
				OK:   false,
				Why:  fmt.Sprintf("get-text failed: %v", probe.startErr),
			}, false
		}
		if probe.exitCode != 0 {
			// A non-zero exit is a READ failure, not a busy pane.
			return reloadResult{
				Pane: paneID,
				OK:   false,
				Why: fmt.Sprintf(
					"get-text exited %d: %s",
					probe.exitCode,
					strings.TrimSpace(probe.stderr),
				),
			}, false
		}
		if paneIsReady(probe.stdout) {
			return reloadResult{}, true
		}
		time.Sleep(reloadPollInterval)
	}
	return reloadResult{
		Pane: paneID,
		OK:   false,
		Why:  "composer not empty — pane not idle at a prompt",
	}, false
}

// sendReload types the reload command into the pane, returning (failure, false)
// on any failure.
func sendReload(paneID string) (reloadResult, bool) {
	sent := runProcess(
		"wezterm",
		"cli",
		"send-text",
		"--pane-id",
		paneID,
		"--no-paste",
		"/reload-plugins\r",
	)
	if sent.startErr != nil || sent.timedOut {
		return reloadResult{
			Pane: paneID,
			OK:   false,
			Why:  fmt.Sprintf("send-text failed: %v", processErr(sent)),
		}, false
	}
	if sent.exitCode != 0 {
		return reloadResult{
			Pane: paneID,
			OK:   false,
			Why: fmt.Sprintf(
				"send-text exited %d: %s",
				sent.exitCode,
				strings.TrimSpace(sent.stderr),
			),
		}, false
	}
	return reloadResult{}, true
}

// waitForMarkerMove polls the pid's newest marker until the reload moves it, or
// the settle window passes.
func waitForMarkerMove(
	paneID string,
	pid int,
	before *marker,
	cacheDir, marketplace, plugin string,
) reloadResult {
	deadline := clock.Now().Time().Add(reloadSettleTimeout)
	for clock.Now().Time().Before(deadline) {
		after := newestMarker(cacheDir, marketplace, plugin, pid)
		if after != nil && (after.Version != before.Version || after.Mtime > before.Mtime) {
			return reloadResult{
				Pane: paneID,
				OK:   true,
				Why:  fmt.Sprintf("marker moved %s → %s", before.Version, after.Version),
			}
		}
		time.Sleep(reloadPollInterval)
	}
	return reloadResult{
		Pane: paneID,
		OK:   false,
		Why:  "marker did not move — reload unconfirmed",
	}
}

// processResult is the outcome of one bounded subprocess run.
type processResult struct {
	stdout   string
	stderr   string
	exitCode int
	timedOut bool
	startErr error
}

// processErr renders a process failure for a message.
func processErr(result processResult) error {
	if result.startErr != nil {
		return result.startErr
	}
	if result.timedOut {
		return berrors.Errorf(context.Background(), "timed out")
	}
	return berrors.Errorf(context.Background(), "exit %d", result.exitCode)
}

// runProcess runs name with args under processTimeout, capturing stdout and
// stderr separately. A non-zero exit is reported in exitCode (not startErr); a
// timeout sets timedOut; a failure to start sets startErr.
func runProcess(name string, args ...string) processResult {
	ctx, cancel := context.WithTimeout(context.Background(), processTimeout)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		name,
		args...) // #nosec G204 -- fixed binary names and literal argv
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	result := processResult{
		stdout: outBuf.String(),
		stderr: errBuf.String(),
	}
	glog.V(2).Infof(
		"job=plugin-version-census action=exec cmd=%s exit=%d timed_out=%t "+
			"stdout_bytes=%d stderr_bytes=%d",
		name,
		result.exitCode,
		result.timedOut,
		len(result.stdout),
		len(result.stderr),
	)
	if err == nil {
		return result
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.exitCode = exitErr.ExitCode()
		// A process killed by the deadline has exit code -1 and the context
		// expired; a real non-zero exit that raced the deadline keeps its code.
		if result.exitCode == -1 && ctx.Err() == context.DeadlineExceeded {
			result.timedOut = true
			result.exitCode = 0
		}
		return result
	}
	if ctx.Err() == context.DeadlineExceeded {
		result.timedOut = true
		return result
	}
	result.startErr = err
	return result
}
