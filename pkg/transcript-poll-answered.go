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

// pollCallPattern matches one `poll` call and its argument token: the word
// `poll`, whitespace, then the next token up to whitespace or a shell
// separator. The argument may be a literal id, a quoted string or a variable.
var pollCallPattern = regexp.MustCompile(`\bpoll\s+([^\s;|&)]+)`)

// commandSegmentSeparator splits a command line into its simple commands.
var commandSegmentSeparator = regexp.MustCompile(`[;\n]|&&|\|\||\|`)

// pollMentionCommands are command words whose arguments only MENTION a poll
// (print or search the text) instead of running one.
var pollMentionCommands = map[string]bool{
	"echo": true, "printf": true, "grep": true, "egrep": true, "fgrep": true,
	"rg": true, "cat": true, "head": true, "tail": true, "sed": true, "awk": true,
}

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
// ⚠️ Strict where it counts: the command must invoke attention-ask at all, and
// EVERY attention-ask poll call in the command must name literally this item
// id — the full 32-character id, never a variable, never another id. One call
// the command cannot tie to this id (a loop over ids, `poll "$B"`) makes the
// whole command count for no card, because the result's ANSWERED line cannot
// be attributed to a call. A segment whose command word only mentions a poll
// (echo, grep, …) is not a call.
func commandPollsItem(command string, itemID string) bool {
	if itemID == "" || !strings.Contains(command, "attention-ask") {
		return false
	}
	calls := commandPollCalls(command)
	if len(calls) == 0 {
		return false
	}
	want := strings.ToLower(itemID)
	for _, arg := range calls {
		if pollArgItemID(arg) != want {
			return false
		}
	}
	return true
}

// commandPollCalls returns the argument token of every attention-ask poll call
// in command, skipping a segment whose command word only prints or searches a
// mention of a poll.
func commandPollCalls(command string) []string {
	calls := make([]string, 0, 1)
	for _, segment := range commandSegmentSeparator.Split(command, -1) {
		if pollMentionSegment(segment) {
			continue
		}
		for _, match := range pollCallPattern.FindAllStringSubmatch(segment, -1) {
			calls = append(calls, match[1])
		}
	}
	return calls
}

// pollArgItemID returns the lower-cased item id the poll argument names, or ""
// when the argument is not a literal 32-character hex id (a variable, a quoted
// variable, another word).
func pollArgItemID(arg string) string {
	literal := strings.Trim(arg, `"'`)
	if len(literal) != 32 {
		return ""
	}
	for _, r := range literal {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return ""
		}
	}
	return strings.ToLower(literal)
}

// pollMentionSegment reports whether the segment's command word only prints or
// searches text that mentions a poll rather than running one.
func pollMentionSegment(segment string) bool {
	for _, word := range strings.Fields(segment) {
		if word == "do" || word == "then" || word == "else" || strings.Contains(word, "=") {
			continue
		}
		return pollMentionCommands[strings.Trim(word, `"'()`)]
	}
	return false
}
