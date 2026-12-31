// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
)

// CommandTurnCompleted reports whether the transcript proves the command's own
// turn started and finished.
//
// ⚠️ Fail-closed: an absent or unreadable transcript reports false, so a
// caller withholds rather than typing into a turn it cannot see.
//
// ⚠️ The read starts AT the mark, not at the 4 KiB backup window
// readTranscriptWindow allows: a record written before the mark belongs to an
// earlier attempt, and reading it would let that attempt's command turn
// satisfy this gate (the restart path re-takes the mark and re-sends
// prepare-compact).
func (r *transcriptReader) CommandTurnCompleted(
	sessionID string,
	command string,
	since *int64,
) bool {
	path := r.Path(sessionID)
	if path == "" {
		return false
	}
	raw, ok := readTranscriptWindowFromMark(path, since)
	if !ok {
		return false
	}
	return transcriptCommandTurnCompleted(raw, command)
}

// readTranscriptWindowFromMark reads the transcript from the byte mark itself.
// A nil or zero mark reads the narrow tail, the same as readTranscriptWindow.
//
// ⚠️ A transcript that shrank below the mark was replaced or rotated, so the
// mark belongs to another file: the narrow tail is read instead of reporting a
// window that can never contain the completion.
//
// ⚠️ A turn longer than the cap keeps the TAIL of the range, so the completion
// record is visible; the command record is then only in the window when the
// turn is shorter than the cap, so a longer turn fails closed.
func readTranscriptWindowFromMark(path string, since *int64) ([]byte, bool) {
	if since == nil || *since <= 0 {
		return readTranscriptWindow(path, since)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	size := info.Size()
	if *since > size {
		return readTranscriptWindow(path, nil)
	}
	if *since == size {
		// Nothing was written since the mark.
		return nil, true
	}
	start := *since
	if size-start > transcriptReaderScanMaxBytes {
		start = size - transcriptReaderScanMaxBytes
	}
	if _, err := file.Seek(start, 0); err != nil {
		return nil, false
	}
	buf := make([]byte, size-start)
	// ⚠️ io.ReadFull, not a single Read: a short read would silently truncate
	// the window and hide the completion record.
	n, err := io.ReadFull(file, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, false
	}
	return buf[:n], true
}

// transcriptCommandTurnCompleted reports whether raw carries the command's own
// prompt record and a completion record after it (`turn_duration`, or a
// `compact_boundary` for `/compact`).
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
		if transcriptRecordEndsTurn(chunk, command) {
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

// transcriptRecordEndsTurn reports whether the record is a command turn's
// completion record: the harness's `turn_duration`, or — for `/compact` only —
// a `compact_boundary`.
//
// ⚠️ `/compact` is a local command and emits NO `turn_duration`: its
// `compact_boundary` record is the completion (measured 2026-12-31 on
// 9b4cdc8c — `/compact` 00:58:16Z, `compact_boundary` 00:59:07Z, no
// `turn_duration` in between). Requiring a `turn_duration` after `/compact`
// would keep the post-compact gate closed forever. A boundary is NOT accepted
// for any other command: a compaction someone else ran is not that command's
// completion.
func transcriptRecordEndsTurn(chunk []byte, command string) bool {
	var record struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
	}
	if err := json.Unmarshal(chunk, &record); err != nil {
		return false
	}
	if record.Type != "system" {
		return false
	}
	if record.Subtype == "turn_duration" {
		return true
	}
	return command == "/compact" && record.Subtype == "compact_boundary"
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
