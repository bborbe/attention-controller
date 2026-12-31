// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"strings"
)

// CommandTurnCompleted reports whether the transcript proves the command's own
// turn started and finished.
//
// ⚠️ Fail-closed: an absent or unreadable transcript reports false, so a
// caller withholds rather than typing into a turn it cannot see.
func (r *transcriptReader) CommandTurnCompleted(
	sessionID string,
	command string,
	since *int64,
) bool {
	path := r.Path(sessionID)
	if path == "" {
		return false
	}
	raw, ok := readTranscriptWindow(path, since)
	if !ok {
		return false
	}
	return transcriptCommandTurnCompleted(raw, command)
}

// transcriptCommandTurnCompleted reports whether raw carries the command's own
// prompt record and a `turn_duration` record after it.
//
// ⚠️ Only a USER record whose message content is the `<command-name>` string
// counts as the command's start: the same text also occurs inside tool output
// and quoted prose, and a match there would prove a turn that never started.
func transcriptCommandTurnCompleted(raw []byte, command string) bool {
	marker := "<command-name>" + command + "</command-name>"
	started := false
	for _, chunk := range bytes.Split(raw, []byte("\n")) {
		chunk = bytes.TrimSpace(chunk)
		if len(chunk) == 0 {
			continue
		}
		if !started {
			started = transcriptRecordStartsCommand(chunk, marker)
			continue
		}
		if transcriptRecordEndsTurn(chunk) {
			return true
		}
	}
	return false
}

// transcriptRecordStartsCommand reports whether the record is a user record
// whose message content carries the command's own `<command-name>` prompt.
func transcriptRecordStartsCommand(chunk []byte, marker string) bool {
	var record struct {
		Type    string `json:"type"`
		Message *struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(chunk, &record); err != nil {
		return false
	}
	if record.Type != "user" || record.Message == nil {
		return false
	}
	var text string
	if err := json.Unmarshal(record.Message.Content, &text); err != nil {
		return false
	}
	return strings.Contains(text, marker)
}

// transcriptRecordEndsTurn reports whether the record is the harness's
// `turn_duration` turn end.
func transcriptRecordEndsTurn(chunk []byte) bool {
	var record struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
	}
	if err := json.Unmarshal(chunk, &record); err != nil {
		return false
	}
	return record.Type == "system" && record.Subtype == "turn_duration"
}

// transcriptQuoteNeedle is the text a transcript record must carry to quote
// want. A slash command is quoted only by the harness's own `<command-name>`
// record: the bare text `/compact` also occurs inside prose — the
// prepare-compact prompt says "Pre-`/compact` checkpoint" — and a plain
// substring match proved a `/compact` that was never typed (measured
// 2026-12-29: 16 runs logged `action=send command=/compact` with no `/compact`
// command in the transcript, and the trio then waited 600 s for a boundary
// that could not come).
func transcriptQuoteNeedle(want string) string {
	if !isSlashCommandLine(want) {
		return want
	}
	return "<command-name>" + want + "</command-name>"
}

// isSlashCommandLine reports whether line is a single slash-command token such
// as `/compact` or `/vault-cli:prepare-compact`.
func isSlashCommandLine(line string) bool {
	if !strings.HasPrefix(line, "/") {
		return false
	}
	return !strings.ContainsAny(line, " \t\r\n")
}
