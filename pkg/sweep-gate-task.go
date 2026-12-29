// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// SweepGateLiveness is a task owner's verdict, mirroring the classifier's
// `liveness_of_set` precedence: live > parked > none.
type SweepGateLiveness string

const (
	// SweepGateLivenessLive is an owner that is running and not waiting on anyone.
	SweepGateLivenessLive SweepGateLiveness = "live"
	// SweepGateLivenessParked is an owner holding an unanswered gate.
	SweepGateLivenessParked SweepGateLiveness = "parked"
	// SweepGateLivenessNone is no live owner at all — an absent session, or one
	// whose heartbeat has aged out.
	SweepGateLivenessNone SweepGateLiveness = "none"
)

// SweepGateTask is one tracked task row: the classifier's `read_task` result,
// rebuilt from vault-api's typed projections instead of a frontmatter parse.
//
// ⚠️ Every field here is one the verdict actually reads. `Met` and
// `ProgressHash` come from the page body, which is why a tracked row costs one
// `GetTask` on top of the list read — the list projection deliberately carries
// no body.
type SweepGateTask struct {
	// Name is the task page's filename without `.md`, which is the key the
	// snapshot and every event line are written under.
	Name string
	// Status and Phase are the frontmatter scalars the classifier compares
	// across ticks.
	Status string
	Phase  string
	// Session is the CURRENT owner alone — the `claude_session_id` key. The
	// hold store keys on it, so it is never widened to SessionIDs.
	Session string
	// SessionIDs is every id the row records: `claude_session_id` plus each
	// `session_id` under `metrics_sessions`. Liveness is probed across the whole
	// set, so a dead owner id cannot mask a live one.
	SessionIDs []string
	// Goals is the row's `goals:` wikilink list, which is how a goal member
	// admits the task.
	Goals []string
	// ProgressHash is the `# Progress` section's hash — the sweep's change
	// signal, and what lets a stuck verdict assert "no Progress entry" rather
	// than "no frontmatter change". When the task has a log file, it is the
	// hash of the log file's entries (see SweepGateLogProgressHash) instead.
	ProgressHash string
	// Met is the `n/m` checkbox reading, or `—` for a page with no boxes.
	Met string
	// UpdatedAt is the page's own change instant, standing in for the file
	// mtime the script stat'd. The idle-stuck rule measures the age of this.
	UpdatedAt time.Time
	// HasLog is true when the task's log file exists (logs/tasks/<name> Log.md).
	// Both stuck rules then read the log file: ProgressHash is the log's hash
	// and the idle rule measures LogChangedAt instead of UpdatedAt.
	HasLog bool
	// LogChangedAt is when the task's log file was last observed to change —
	// the previous tick's value while the log's hash is unchanged, now when it
	// moved (or on first sight). The idle-stuck rule measures the age of this
	// when HasLog is true.
	LogChangedAt time.Time
	// DeferDate is the page's raw `defer_date` scalar (empty when absent). The
	// classifier compares its deferred state across ticks: a row crossing from
	// deferred to due is the `defer due` actionable transition.
	DeferDate string
	// Liveness and Stuck are filled by enrichment, never by the read.
	Liveness SweepGateLiveness
	Stuck    bool
}

var (
	// sweepGateCheckbox matches a checkbox line. The script's `_CHECKBOX`.
	sweepGateCheckbox = regexp.MustCompile(`^\s*-\s*\[([ xX/])\]`)
	// sweepGateStruckRow matches a row struck out of the tracked set: an
	// UNTICKED box whose content begins with a struck wikilink. A ticked struck
	// row stays counted — it is a met box, and dropping it would hide completed
	// work. Never key on `~~` alone: a ticked criterion with inline strikethrough
	// is still live. The script's `_STRUCK_ROW`.
	sweepGateStruckRow = regexp.MustCompile(`^\s*-\s*\[ \]\s*~~\[\[[^\]]+\]\]~~`)
)

// SweepGateProgressHash hashes the task's `# Progress` section.
//
// The script hashed the section body with sha256 and kept 16 hex characters; the
// truncation is load-bearing, because the value is persisted in the snapshot and
// compared across ticks, so a longer hash would change every recorded digest.
func SweepGateProgressHash(body string) string {
	section, _ := sweepGateSection(body, "Progress")
	sum := sha256.Sum256([]byte(section))
	return hex.EncodeToString(sum[:])[:16]
}

// SweepGateLogPath returns the vault-relative path of a task's log file:
// logs/tasks/<page name> Log.md — the location decided for every page's log.
func SweepGateLogPath(pageName string) string {
	return "logs/tasks/" + pageName + " Log.md"
}

// SweepGateLogProgressHash hashes a task log file's entry body — the dated
// entries, from the first entry line to the end of the content.
//
// ⚠️ The entry body is deliberately the same text the page's `# Progress`
// section held before a move: `vault-cli log move` appends the entries verbatim
// to the log file and removes them from the page, so the hash is UNCHANGED
// across a bulk move. That is what makes the migration count as neither
// progress nor a stuck verdict.
func SweepGateLogProgressHash(content string) string {
	sum := sha256.Sum256([]byte(sweepGateLogEntryBody(content)))
	return hex.EncodeToString(sum[:])[:16]
}

// sweepGateLogEntryLine matches the first line of a dated log entry — a
// top-level bullet or level-2 heading whose text starts with an ISO date.
var sweepGateLogEntryLine = regexp.MustCompile(`^(?:- |## )\d{4}-\d{2}-\d{2}`)

// sweepGateLogEntryBody returns the log file's dated entries: from the first
// entry line to the end of the content. A content with no dated entry is empty.
func sweepGateLogEntryBody(content string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if sweepGateLogEntryLine.MatchString(line) {
			return strings.Join(lines[i:], "\n")
		}
	}
	return ""
}

// SweepGateCheckboxCount renders `n/m` ticked-versus-total checkboxes, or `—`
// when the text holds none.
//
// ⚠️ `—` is not `0/0`: a section holding no boxes is a real reading of nothing,
// and `0/0` would read as a measured zero.
func SweepGateCheckboxCount(text string) string {
	done, total := 0, 0
	for line := range strings.SplitSeq(text, "\n") {
		// ⚠️ Split on a newline only, never a Unicode line-separator split: the
		// script's exclusion is anchored with `re.M`'s caret, which does not
		// anchor on those characters, so a struck row carrying one would split in
		// two and escape the exclusion.
		match := sweepGateCheckbox.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		if sweepGateStruckRow.MatchString(line) {
			continue
		}
		total++
		if match[1] == "x" || match[1] == "X" {
			done++
		}
	}
	if total == 0 {
		return "—"
	}
	return strconv.Itoa(done) + "/" + strconv.Itoa(total)
}

// SweepGateOpenBoxCount reads the open-box count out of a `n/m` reading.
//
// `—` (no boxes) is zero open boxes, not a parse failure: the stuck rule's
// qualifier is `>= 1 open box`, and both read the same way here.
func SweepGateOpenBoxCount(met string) int {
	done, total, found := strings.Cut(met, "/")
	if !found {
		return 0
	}
	d, err := strconv.Atoi(done)
	if err != nil {
		return 0
	}
	t, err := strconv.Atoi(total)
	if err != nil {
		return 0
	}
	return t - d
}

// sweepGateSection returns the body of the `# <name>` section: everything after
// the heading line, up to the next top-level `# ` heading or the end of the text.
//
// ⚠️ It reproduces the script's regex exactly, and both of its quirks are
// load-bearing. Blank lines immediately after the heading are skipped, because
// `^# Progress\s*\n` lets `\s*` swallow them; and the section ends BEFORE the
// newline that precedes the next heading, so a trailing blank line survives into
// the body. A naive "join the lines between the headings" changes the hash of
// every page whose Progress section is followed by a blank line — which is all of
// them.
func sweepGateSection(text, name string) (string, bool) {
	lines := strings.Split(text, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimRight(line, " \t\r") == "# "+name {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return "", false
	}
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for i := start; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "# ") {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n"), true
}
