// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
)

// CommandTurnCompleted reports whether the transcript proves the command's own
// turn started and finished.
//
// ⚠️ Fail-closed: an absent or unreadable transcript reports false, so a
// caller withholds rather than typing into a turn it cannot see.
//
// ⚠️ The scan starts AT the mark, not at the 4 KiB backup window
// readTranscriptWindow allows: a record written before the mark belongs to an
// earlier attempt, and reading it would let that attempt's command turn
// satisfy this gate (the restart path re-takes the mark and re-sends
// prepare-compact).
//
// ⚠️ The scan is incremental and has no fixed window: it reads from the mark to
// the end of the file in appended chunks, so a turn larger than any cap still
// finds its completion record, and each 2 s poll reads only the bytes appended
// since the last one. The state is dropped when the file shrinks below the
// scan, or when the command or the mark changes.
func (r *transcriptReader) CommandTurnCompleted(
	sessionID string,
	command string,
	since *int64,
) bool {
	path := r.Path(sessionID)
	if path == "" {
		return false
	}
	return r.commandTurnCompletedAt(path, command, since)
}

// commandTurnCompletedAt is CommandTurnCompleted against a resolved path.
func (r *transcriptReader) commandTurnCompletedAt(
	path string,
	command string,
	since *int64,
) bool {
	info, err := os.Stat(path)
	if err != nil {
		r.forgetCommandScan(path)
		return false
	}
	size := info.Size()
	start := size - transcriptReaderTailBytes
	if since != nil && *since > 0 {
		start = *since
		if start > size {
			// The transcript shrank below the mark: it was replaced or rotated,
			// so the mark belongs to another file. Read the narrow tail instead.
			start = size - transcriptReaderTailBytes
		}
	}
	if start < 0 {
		start = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.commandScans == nil {
		r.commandScans = map[string]*commandTurnScan{}
	}
	state, ok := r.commandScans[path]
	if !ok || state.command != command || state.start != start || state.offset > size {
		state = &commandTurnScan{command: command, start: start, offset: start}
		r.commandScans[path] = state
	}
	if state.done {
		return true
	}
	if size > state.offset {
		delta, ok := r.readDelta(path, state.offset, size)
		if !ok {
			delete(r.commandScans, path)
			return false
		}
		scanCommandDelta(state, delta)
		state.offset = size
	}
	return state.done
}

// commandTurnScan is the incremental state of one CommandTurnCompleted scan.
type commandTurnScan struct {
	command string
	// start is where the scan began: the byte mark, or the tail start for a nil
	// mark.
	start int64
	// offset is how far the transcript has been scanned.
	offset int64
	// started is true once the command's own `<command-name>` record was seen.
	started bool
	// done is true once a completion record followed the command record.
	done bool
	// carry holds a trailing partial line, completed by the next delta.
	carry []byte
}

// scanCommandDelta continues the scan over the bytes appended since the last
// poll. Only complete lines are judged; a trailing partial line is carried to
// the next call.
func scanCommandDelta(state *commandTurnScan, delta []byte) {
	data := delta
	if len(state.carry) > 0 {
		data = append(append([]byte(nil), state.carry...), delta...)
	}
	lines := bytes.Split(data, []byte("\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		state.carry = append([]byte(nil), lines[len(lines)-1]...)
		lines = lines[:len(lines)-1]
	} else {
		state.carry = nil
	}
	marker := "<command-name>" + state.command + "</command-name>"
	for _, chunk := range lines {
		chunk = bytes.TrimSpace(chunk)
		if len(chunk) == 0 {
			continue
		}
		if !state.started {
			state.started = transcriptRecordStartsCommand(chunk, marker)
			continue
		}
		if transcriptRecordEndsTurn(chunk, state.command) {
			state.done = true
			return
		}
	}
}

// forgetCommandScan drops a scan's state, so the next call starts over.
func (r *transcriptReader) forgetCommandScan(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.commandScans, path)
}

// UnfinishedCommand reports whether the transcript tail carries one of the
// given commands' own `<command-name>` record with no completion record after
// it, and which command it is.
//
// ⚠️ It is the restart's proof: a controller that restarted mid-sequence has no
// byte mark, and without this check the restarted job would type
// prepare-compact into the turn that is still running.
func (r *transcriptReader) UnfinishedCommand(
	sessionID string,
	commands []string,
) (string, bool) {
	path := r.Path(sessionID)
	if path == "" {
		return "", false
	}
	raw, ok := readTranscriptWindow(path, nil)
	if !ok {
		return "", false
	}
	return transcriptUnfinishedCommand(raw, commands)
}

// transcriptUnfinishedCommand reports whether raw carries a command record with
// no completion record after it, and which command it is.
func transcriptUnfinishedCommand(raw []byte, commands []string) (string, bool) {
	lines := bytes.Split(raw, []byte("\n"))
	lastCommand := ""
	lastIndex := -1
	for i, chunk := range lines {
		chunk = bytes.TrimSpace(chunk)
		if len(chunk) == 0 {
			continue
		}
		for _, command := range commands {
			if transcriptRecordStartsCommand(chunk, "<command-name>"+command+"</command-name>") {
				lastCommand = command
				lastIndex = i
			}
		}
	}
	if lastIndex < 0 {
		return "", false
	}
	for _, chunk := range lines[lastIndex+1:] {
		chunk = bytes.TrimSpace(chunk)
		if len(chunk) == 0 {
			continue
		}
		if transcriptRecordEndsTurn(chunk, lastCommand) {
			return "", false
		}
	}
	return lastCommand, true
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
