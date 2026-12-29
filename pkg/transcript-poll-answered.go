// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// PollAnswered reports whether the session's transcript holds an
// `attention-ask poll <itemID>` result with an ANSWERED line, recorded at or
// after since — the delivery proof of the Stop-hook pointer route.
//
// ⚠️ The pointer text itself carries the item id ("Read the answer with
// `attention-ask poll <id>`"), so an item id seen in the transcript is NOT
// proof of a read: only a tool_result whose tool_use ran an attention-ask poll
// of that id and whose text holds an ANSWERED line is. The result must be
// recorded at or after the answer's answered_at, so a poll for an earlier
// answer generation cannot settle a reopened card.
func (r *transcriptReader) PollAnswered(
	sessionID string,
	itemID string,
	since time.Time,
) bool {
	if itemID == "" {
		return false
	}
	path := r.Path(sessionID)
	if path == "" {
		return false
	}
	readWindow := r.readWindow
	if readWindow == nil {
		readWindow = readTranscriptWindow
	}
	// ⚠️ The wide tail: the poll happens at the turn end and the settle may
	// land minutes later (the claim lease and the retry backoff), by which time
	// a busy session can have written past the narrow tail.
	zero := int64(0)
	raw, ok := readWindow(path, &zero)
	if !ok {
		return false
	}
	return transcriptPollAnswered(raw, itemID, since)
}

// pollAnsweredReader is the optional transcript read the delivery arm uses to
// see the Stop-hook pointer's poll result. A TranscriptReader that does not
// implement it leaves the poll settle off (the typed arm keeps its old path).
type pollAnsweredReader interface {
	PollAnswered(sessionID string, itemID string, since time.Time) bool
}

// transcriptPollAnswered scans transcript JSONL for a poll ANSWERED result for
// itemID recorded at or after since.
func transcriptPollAnswered(raw []byte, itemID string, since time.Time) bool {
	uses := map[string]struct{}{}
	found := false
	walkTranscriptLines(raw, func(line []byte) {
		if !found {
			found = transcriptPollAnsweredLine(line, itemID, since, uses)
		}
	})
	return found
}

// transcriptPollAnsweredLine reads one transcript line: a poll tool_use is
// remembered by its tool_use id, and a matching tool_result that holds an
// ANSWERED line and was recorded at or after since reports true.
func transcriptPollAnsweredLine(
	line []byte,
	itemID string,
	since time.Time,
	uses map[string]struct{},
) bool {
	if !bytes.Contains(line, []byte(`"tool_use"`)) &&
		!bytes.Contains(line, []byte(`"tool_result"`)) {
		return false
	}
	var record transcriptJSONLine
	if err := json.Unmarshal(line, &record); err != nil || len(record.Message.Content) == 0 {
		return false
	}
	var blocks []transcriptJSONBlock
	if err := json.Unmarshal(record.Message.Content, &blocks); err != nil {
		return false
	}
	ts, _ := time.Parse(time.RFC3339Nano, record.Timestamp)
	for _, block := range blocks {
		switch block.Type {
		case "tool_use":
			transcriptPollRecordUse(block, itemID, uses)
		case "tool_result":
			if transcriptPollResultAnswered(block, since, ts, uses) {
				return true
			}
		}
	}
	return false
}

// transcriptPollRecordUse remembers a tool_use that ran an attention-ask poll
// of itemID.
func transcriptPollRecordUse(
	block transcriptJSONBlock,
	itemID string,
	uses map[string]struct{},
) {
	if block.ID == "" || !transcriptPollCommandNames(block.Input, itemID) {
		return
	}
	uses[block.ID] = struct{}{}
}

// transcriptPollResultAnswered reports whether a tool_result answers one of the
// remembered poll tool_uses with an ANSWERED line at or after since.
//
// ⚠️ A result that is an error, or that holds only OPEN / DECLINED /
// NOT_OPERATOR_ANSWERED, is not a receipt: only a line that starts with
// `ANSWERED:` proves the session read the answer. The line may sit among
// others — a wrapped command prints its own output around it.
func transcriptPollResultAnswered(
	block transcriptJSONBlock,
	since time.Time,
	ts time.Time,
	uses map[string]struct{},
) bool {
	if _, ok := uses[block.ToolUseID]; !ok {
		return false
	}
	if ts.IsZero() || ts.Before(since) {
		return false
	}
	if block.IsError {
		return false
	}
	return transcriptHoldsAnsweredLine(transcriptToolResultText(block.Content))
}

// transcriptHoldsAnsweredLine reports whether text holds a line that starts
// with `ANSWERED:`.
func transcriptHoldsAnsweredLine(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "ANSWERED:") {
			return true
		}
	}
	return false
}

// pollItemIDPattern matches `poll <id>`: the word `poll`, whitespace, an
// optional quote, and a full 32-character hex item id. The trailing boundary
// rejects a longer token — a prefix of another id is not a poll of this one.
var pollItemIDPattern = regexp.MustCompile(`\bpoll\s+["']?([0-9a-fA-F]{32})\b`)

// transcriptPollCommandNames reports whether a Bash tool_use input ran an
// attention-ask poll of itemID.
func transcriptPollCommandNames(input json.RawMessage, itemID string) bool {
	var payload struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(input, &payload); err != nil {
		return false
	}
	return commandPollsItem(payload.Command, itemID)
}

// commandPollsItem reports whether command runs an attention-ask poll of
// itemID, in the forms that occur in real transcripts: the Go binary (with or
// without a path), the Python script (`attention-ask.py`), inside a wrapper or
// a longer command line, or through a variable holding the script path.
//
// ⚠️ Strict where it counts: the command must invoke attention-ask at all, the
// poll must name the FULL 32-character item id, and a command that polls
// several distinct item ids cannot be tied to this one, so it counts for none.
func commandPollsItem(command string, itemID string) bool {
	if itemID == "" || !strings.Contains(command, "attention-ask") {
		return false
	}
	ids := polledItemIDs(command)
	if len(ids) != 1 {
		return false
	}
	return ids[0] == strings.ToLower(itemID)
}

// polledItemIDs returns the distinct item ids the command polls.
func polledItemIDs(command string) []string {
	seen := map[string]struct{}{}
	ids := make([]string, 0, 1)
	for _, match := range pollItemIDPattern.FindAllStringSubmatch(command, -1) {
		id := strings.ToLower(match[1])
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}
