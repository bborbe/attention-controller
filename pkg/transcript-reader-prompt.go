// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"strings"
)

// transcriptTailAtPrompt walks the tail backwards to the last turn-boundary
// record: `turn_duration` is the harness's turn end; a `user` or `assistant`
// record is turn activity. A `stop_hook_summary` is skipped because a Stop hook
// that continues the turn writes one mid-turn; other timestamped records
// (away_summary, pr-link, attachments, queue operations) are bookkeeping that
// says nothing about whether a turn is open; and a user record that is
// local-command bookkeeping (`<local-command-stdout>`, `<local-command-caveat>`,
// `<command-name>`) starts no turn and is skipped too. Every other user record
// counts as turn activity — a prompt, a system-reminder, a task-notification
// and a cross-session message can all start a turn, so when in doubt this
// refuses. No turn-boundary record in the tail reads false.
func transcriptTailAtPrompt(tail []byte, midFile bool) bool {
	lines := bytes.Split(tail, []byte("\n"))
	if midFile && len(lines) > 0 {
		lines = lines[1:] // the first line of a mid-file read is partial
	}
	for i := len(lines) - 1; i >= 0; i-- {
		switch transcriptTailRecordClassify(lines[i]) {
		case transcriptTailTurnEnd:
			return true
		case transcriptTailTurnActivity:
			return false
		}
	}
	return false
}

// transcriptTailRecordClass is what one transcript record says about whether a
// turn is open.
type transcriptTailRecordClass int

const (
	// transcriptTailBookkeeping is a record that says nothing about a turn:
	// untimed lines, away_summary, pr-link, attachments, queue operations and
	// local-command meta user records.
	transcriptTailBookkeeping transcriptTailRecordClass = iota
	// transcriptTailTurnEnd is the harness's turn_duration record.
	transcriptTailTurnEnd
	// transcriptTailTurnActivity is a user or assistant record, or an
	// unparseable line (a torn last record is no proof of anything).
	transcriptTailTurnActivity
)

// transcriptTailRecordClassify classifies one transcript record for the
// at-prompt scan. A record that is not valid JSON reads as turn activity, so a
// torn tail refuses rather than assuming the prompt is free.
func transcriptTailRecordClassify(rawLine []byte) transcriptTailRecordClass {
	raw := bytes.TrimSpace(rawLine)
	if len(raw) == 0 {
		return transcriptTailBookkeeping
	}
	var record struct {
		Type      string `json:"type"`
		Subtype   string `json:"subtype"`
		Timestamp string `json:"timestamp"`
		Message   *struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return transcriptTailTurnActivity // a torn last record is no proof of anything
	}
	if record.Timestamp == "" {
		return transcriptTailBookkeeping
	}
	switch record.Type {
	case "assistant":
		return transcriptTailTurnActivity
	case "user":
		var content json.RawMessage
		if record.Message != nil {
			content = record.Message.Content
		}
		if userRecordStartsNoTurn(content) {
			return transcriptTailBookkeeping
		}
		return transcriptTailTurnActivity
	case "system":
		if record.Subtype == "turn_duration" {
			return transcriptTailTurnEnd
		}
	}
	return transcriptTailBookkeeping
}

// userRecordStartsNoTurn reports whether a user record is local-command
// bookkeeping that starts no model turn: the `<local-command-caveat>` context
// line, the command's own `<command-name>` record and its
// `<local-command-stdout>` output. Measured across the host's transcripts on
// 2026-12-28: none of these three is ever followed directly by an assistant
// record, while every other user record kind (a prompt, a system-reminder, a
// task-notification, a cross-session message) can start a turn. Anything else —
// including structured content — answers false, so the record counts as turn
// activity and the delivery is refused.
func userRecordStartsNoTurn(content json.RawMessage) bool {
	if len(content) == 0 {
		return false
	}
	var text string
	if err := json.Unmarshal(content, &text); err != nil {
		return false // structured content is a message, not local-command text
	}
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "<local-command-stdout>") ||
		strings.HasPrefix(trimmed, "<local-command-caveat>") ||
		strings.HasPrefix(trimmed, "<command-name>")
}
