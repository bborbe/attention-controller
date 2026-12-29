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
	// than "no frontmatter change".
	ProgressHash string
	// Met is the `n/m` checkbox reading, or `—` for a page with no boxes.
	Met string
	// UpdatedAt is the page's own change instant, standing in for the file
	// mtime the script stat'd. The idle-stuck rule measures the age of this.
	UpdatedAt time.Time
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
