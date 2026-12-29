// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

// PollAnswered reports whether the session's transcript holds an
// `attention-ask poll <itemID>` result that starts with ANSWERED, recorded at
// or after since — the delivery proof of the Stop-hook pointer route.
//
// ⚠️ The pointer text itself carries the item id ("Read the answer with
// `attention-ask poll <id>`"), so an item id seen in the transcript is NOT
// proof of a read: only a tool_result whose tool_use ran `attention-ask poll
// <id>` and whose text starts with ANSWERED is. The result must be recorded at
// or after the answer's answered_at, so a poll for an earlier answer
// generation cannot settle a reopened card.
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
	return r.pollAnsweredAt(path, itemID, since)
}

// pollAnsweredAt is PollAnswered against an ALREADY-RESOLVED transcript path.
func (r *transcriptReader) pollAnsweredAt(path string, itemID string, since time.Time) bool {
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
// remembered by its tool_use id, and a matching tool_result that starts with
// ANSWERED and was recorded at or after since reports true.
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

// transcriptPollRecordUse remembers a tool_use that ran `attention-ask poll
// <itemID>`.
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
// remembered poll tool_uses with ANSWERED at or after since.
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
	return strings.HasPrefix(
		strings.TrimSpace(transcriptToolResultText(block.Content)),
		"ANSWERED:",
	)
}

// transcriptPollCommandNames reports whether a Bash tool_use input ran
// `attention-ask poll <itemID>`.
func transcriptPollCommandNames(input json.RawMessage, itemID string) bool {
	var payload struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(input, &payload); err != nil {
		return false
	}
	return strings.Contains(payload.Command, "attention-ask poll "+itemID)
}
