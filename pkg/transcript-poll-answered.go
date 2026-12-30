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
	raw, ok := r.pollTranscriptWindow(path)
	if !ok {
		return false
	}
	return transcriptPollAnswered(raw, itemID, since)
}

// pollTranscriptWindow reads the wide tail a poll receipt may sit in: the poll
// happens at the turn end and the settle may land minutes later (the claim
// lease and the retry backoff), by which time a busy session can have written
// past the narrow tail.
func (r *transcriptReader) pollTranscriptWindow(path string) ([]byte, bool) {
	readWindow := r.readWindow
	if readWindow == nil {
		readWindow = readTranscriptWindow
	}
	zero := int64(0)
	return readWindow(path, &zero)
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
	return newPollReceiptScanner(itemID).scan(raw, since)
}

// pollReceiptScanner walks the transcripts of one continuation chain in order
// and reports whether one proves the session read itemID's answer:
//
//   - the result of an `attention-ask poll <id>` tool_use holds an ANSWERED
//     line (the direct poll), or
//   - a poll ran as a background Bash task: its start result names the task's
//     output file, and a later tool_use reads exactly that file (a Bash
//     command naming the path, or the Read tool) and its non-error result,
//     recorded at or after the answer time, holds an ANSWERED line belonging
//     to this item — the file's own id line names itemID, never another item.
//
// ⚠️ The background arm exists because a real session runs its wait in a
// background Bash call (e.g. a wrapper script polling the id) and reads the
// answer later with `cat <task>.output`: the ANSWERED line then sits in the
// result of the read, not of the poll call.
type pollReceiptScanner struct {
	itemID     string
	background map[string]struct{} // background Bash tool_use ids
	outputs    map[string]struct{} // output files named by a background start
	directUses map[string]struct{} // tool_use ids that polled itemID
	readPaths  map[string]string   // tool_use id -> background output file it reads
}

func newPollReceiptScanner(itemID string) *pollReceiptScanner {
	return &pollReceiptScanner{
		itemID:     itemID,
		background: map[string]struct{}{},
		outputs:    map[string]struct{}{},
		directUses: map[string]struct{}{},
		readPaths:  map[string]string{},
	}
}

// scan reads one transcript's bytes and reports whether a receipt for itemID
// is recorded at or after floor. State (background starts and the output files
// they name) carries across scan calls, so a chain of transcripts is scanned
// in order.
func (s *pollReceiptScanner) scan(raw []byte, floor time.Time) bool {
	found := false
	walkTranscriptLines(raw, func(line []byte) {
		if found {
			return
		}
		if !bytes.Contains(line, []byte(`"tool_use"`)) &&
			!bytes.Contains(line, []byte(`"tool_result"`)) {
			return
		}
		var record transcriptJSONLine
		if err := json.Unmarshal(line, &record); err != nil ||
			len(record.Message.Content) == 0 {
			return
		}
		var blocks []transcriptJSONBlock
		if err := json.Unmarshal(record.Message.Content, &blocks); err != nil {
			return
		}
		ts, _ := time.Parse(time.RFC3339Nano, record.Timestamp)
		for _, block := range blocks {
			switch block.Type {
			case "tool_use":
				s.recordUse(block)
			case "tool_result":
				if s.resultProves(block, ts, floor) {
					found = true
					return
				}
			}
		}
	})
	return found
}

// recordUse remembers a tool_use that polls itemID, starts a background task,
// or reads a background task's output file.
func (s *pollReceiptScanner) recordUse(block transcriptJSONBlock) {
	if block.ID == "" {
		return
	}
	if transcriptPollCommandNames(block.Input, s.itemID) {
		s.directUses[block.ID] = struct{}{}
	}
	if toolUseRunsInBackground(block) {
		s.background[block.ID] = struct{}{}
		return
	}
	if path := toolUseReadsOutput(block, s.outputs); path != "" {
		s.readPaths[block.ID] = path
	}
}

// resultProves reports whether a tool_result is the receipt: a background
// start names its output file (recorded, not a receipt), a direct poll's
// result holds an ANSWERED line, or a read of a background output file holds
// an ANSWERED line belonging to itemID.
//
// ⚠️ A result that is an error, recorded before floor, holding only OPEN /
// DECLINED / NOT_OPERATOR_ANSWERED, or the background launch or completion
// notice alone is not a receipt.
func (s *pollReceiptScanner) resultProves(
	block transcriptJSONBlock,
	ts time.Time,
	floor time.Time,
) bool {
	if block.IsError {
		return false
	}
	text := transcriptToolResultText(block.Content)
	if _, ok := s.background[block.ToolUseID]; ok {
		if path := backgroundOutputPath(text); path != "" {
			s.outputs[path] = struct{}{}
		}
		return false
	}
	if ts.IsZero() || ts.Before(floor) {
		return false
	}
	if _, ok := s.directUses[block.ToolUseID]; ok {
		return transcriptHoldsAnsweredLine(text)
	}
	if _, ok := s.readPaths[block.ToolUseID]; ok {
		return transcriptHoldsAnsweredLine(text) &&
			answeredLineBelongsToItem(text, s.itemID)
	}
	return false
}

// toolUseRunsInBackground reports whether a tool_use is a Bash call started in
// the background (`run_in_background: true`), whose result is the launch
// notice naming the task's output file.
func toolUseRunsInBackground(block transcriptJSONBlock) bool {
	if block.Name != "Bash" {
		return false
	}
	var payload struct {
		RunInBackground bool `json:"run_in_background"`
	}
	if err := json.Unmarshal(block.Input, &payload); err != nil {
		return false
	}
	return payload.RunInBackground
}

// toolUseReadsOutput returns the background output file path a tool_use reads,
// or "" when it reads none: the Read tool with file_path equal to the path, or
// a Bash command naming the path as a whole token.
func toolUseReadsOutput(block transcriptJSONBlock, outputs map[string]struct{}) string {
	if len(outputs) == 0 {
		return ""
	}
	switch block.Name {
	case "Read":
		var payload struct {
			FilePath string `json:"file_path"`
		}
		if err := json.Unmarshal(block.Input, &payload); err != nil {
			return ""
		}
		if _, ok := outputs[payload.FilePath]; ok {
			return payload.FilePath
		}
	case "Bash":
		var payload struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(block.Input, &payload); err != nil {
			return ""
		}
		for path := range outputs {
			if commandReadsPath(payload.Command, path) {
				return path
			}
		}
	}
	return ""
}

// backgroundOutputPattern matches the output file a background task's launch
// notice names: "Command running in background with ID: <id>. Output is being
// written to: <path>. You will be notified when it completes …".
var backgroundOutputPattern = regexp.MustCompile(`Output is being written to: (\S+)`)

// backgroundOutputPath returns the output file a background task launch notice
// names, or "" when text is not that notice.
func backgroundOutputPath(text string) string {
	match := backgroundOutputPattern.FindStringSubmatch(text)
	if len(match) < 2 {
		return ""
	}
	return strings.TrimSuffix(match[1], ".")
}

// commandReadsPath reports whether a Bash command names path as a whole token:
// the path bounded by a delimiter (whitespace, quote, redirection, separator or
// parenthesis) or by the ends of the command.
func commandReadsPath(command string, path string) bool {
	if path == "" {
		return false
	}
	rest := command
	for {
		idx := strings.Index(rest, path)
		if idx < 0 {
			return false
		}
		before := byte(' ')
		if idx > 0 {
			before = rest[idx-1]
		}
		after := byte(' ')
		if end := idx + len(path); end < len(rest) {
			after = rest[end]
		}
		if isPathDelimiter(before) && isPathDelimiter(after) {
			return true
		}
		rest = rest[idx+1:]
	}
}

func isPathDelimiter(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '"', '\'', ';', '|', '&', '(', ')', '`', '<', '>', '=':
		return true
	}
	return false
}

// hex32Pattern matches a 32-char lowercase hex id as a whole token.
var hex32Pattern = regexp.MustCompile(`\b[0-9a-f]{32}\b`)

// answeredLineBelongsToItem reports whether text holds an ANSWERED line that
// belongs to itemID. The line directly above an ANSWERED line in a task's
// output names the item the script polled (`TERMINAL: <name> 0` / `<id>` /
// `ANSWERED: …`); when several items were polled, only an ANSWERED line whose
// id line names itemID counts. A text with no id line above the ANSWERED line
// counts only when it names itemID and no other 32-char hex id.
func answeredLineBelongsToItem(text string, itemID string) bool {
	want := strings.ToLower(itemID)
	lines := strings.Split(text, "\n")
	ids := hex32Pattern.FindAllString(strings.ToLower(text), -1)
	onlyWant := len(ids) == 1 && ids[0] == want
	for i, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), "ANSWERED:") {
			continue
		}
		owner := ""
		for j := i - 1; j >= 0; j-- {
			trimmed := strings.TrimSpace(lines[j])
			if trimmed == "" {
				continue
			}
			if isHex32(trimmed) {
				owner = strings.ToLower(trimmed)
			}
			break
		}
		if owner != "" {
			if owner == want {
				return true
			}
			continue
		}
		if onlyWant {
			return true
		}
	}
	return false
}

func isHex32(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, r := range value {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return true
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
