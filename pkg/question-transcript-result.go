// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the evidence that an AskUserQuestion menu is OVER even when
// the harness fired no hook event for its end. A menu refused by a PreToolUse
// hook, cancelled with Esc or Ctrl+C, or timed out by a wrapper gate emits no
// PostToolUse and no PostToolUseFailure — measured on Claude Code 2.1.357:
// refusal emits PreToolUse then Stop, Esc/Ctrl+C emit nothing after
// PermissionRequest. The one record the harness always writes is the
// `tool_result` for the AskUserQuestion `tool_use` in the session transcript:
// a refusal, a cancel, a timeout and a normal answer all produce one, while a
// still-open menu has none. The existence of that result is the close
// decision; its text only picks the close reason.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
)

// QuestionEndedChecker reports whether a question card's question has provably
// ended, and the close reason that names how.
//
// It is an interface so the reconciler and the answer path share one decision,
// and a spec can drive either against a fake without a transcript tree.
type QuestionEndedChecker interface {
	// QuestionEnded returns the close reason and true when the question is
	// provably over. False means "no evidence yet" — a still-open menu, an
	// unreadable transcript, or an unreadable registry — and the card MUST stay
	// open.
	QuestionEnded(ctx context.Context, item Item) (CloseReason, bool)
}

// questionMatchBefore and questionMatchAfter bound how far an AskUserQuestion
// tool_use may sit from the card's asked_at when the card carries no
// tool_use_id (a tab card written by the Python hook, whose open line has no
// `tool_use_id`). They only DISAMBIGUATE the question text; the close decision
// still rests on the tool_result existing, never on the timestamp.
const (
	questionMatchBefore = 120 * time.Second
	questionMatchAfter  = 15 * time.Second
)

// questionTranscriptMaxEntries caps the per-transcript scan cache. Only
// sessions holding an open question card are ever read, so the working set is
// a handful; the cap stops a long-lived process retaining every path it saw.
const questionTranscriptMaxEntries = 128

// NewQuestionTranscriptChecker builds the transcript-backed question-ended
// checker. transcripts resolves a session id to its transcript path; liveness
// positively proves a session gone (nil skips the session-gone arm).
func NewQuestionTranscriptChecker(
	transcripts TranscriptReader,
	liveness SessionLivenessChecker,
) QuestionEndedChecker {
	return &questionTranscriptChecker{
		transcripts: transcripts,
		liveness:    liveness,
		scanner:     newQuestionTranscriptScanner(),
	}
}

type questionTranscriptChecker struct {
	transcripts TranscriptReader
	liveness    SessionLivenessChecker
	scanner     *questionTranscriptScanner
}

// QuestionEnded implements QuestionEndedChecker.
func (c *questionTranscriptChecker) QuestionEnded(ctx context.Context, item Item) (CloseReason, bool) {
	if item.AskTool != AskUserQuestionTool {
		return "", false
	}
	sessionID := sessionIDFromRef(string(item.LivenessRef))
	if sessionID == "" {
		sessionID = string(item.ProducerID)
	}
	if sessionID == "" {
		return "", false
	}
	if c.transcripts != nil {
		path := c.transcripts.Paths()[sessionID]
		if path == "" {
			glog.V(2).Infof(
				"question-transcript: no transcript for session %s item %s (keeping open)",
				sessionID,
				item.ItemID,
			)
		} else {
			entry, err := c.scanner.read(path)
			if err != nil {
				// An unreadable transcript proves nothing: keep the card open and
				// say so, never treat the read failure as "no result".
				glog.Warningf(
					"question-transcript: read %s failed for item %s: %v (keeping open)",
					path,
					item.ItemID,
					err,
				)
			} else if result, ok := entry.lookup(item); ok {
				return questionResultReason(result), true
			}
		}
	}
	// A session positively gone (SessionEnd, or a hard kill that wrote none)
	// closes its question cards. IsLive fails open on an unreadable registry, so
	// false is only ever a positive gone answer.
	if c.liveness != nil && !c.liveness.IsLive(ctx, sessionID) {
		return QuestionSessionEndedCloseReason, true
	}
	return "", false
}

// questionResultReason names the close reason from a tool_result's text. The
// decision to close already rests on the result EXISTING; unknown text gets the
// neutral reason so a wording change in a later Claude Code version cannot
// leave a card open.
func questionResultReason(result questionTranscriptResult) CloseReason {
	text := result.Text
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(text, "Manager answer, via supervisor:"),
		strings.Contains(text, "Operator answer, via supervisor:"):
		return QuestionAnsweredElsewhereCloseReason
	case strings.Contains(text, "Your questions have been answered"):
		return QuestionClosedCloseReason
	case strings.Contains(lower, "not answered in time"):
		return QuestionTimedOutCloseReason
	case strings.Contains(text, "doesn't want to proceed"),
		strings.Contains(lower, "user rejected tool use"),
		strings.Contains(lower, "request interrupted by user"):
		return QuestionCancelledCloseReason
	case strings.Contains(text, "PreToolUse:AskUserQuestion hook error"),
		strings.Contains(lower, "denied:"):
		return QuestionRefusedCloseReason
	default:
		return QuestionEndedCloseReason
	}
}

// questionTranscriptScanner incrementally parses the transcripts it reads and
// keeps the AskUserQuestion tool_use calls and their tool_results.
type questionTranscriptScanner struct {
	mu      sync.Mutex
	entries map[string]*questionTranscriptEntry
}

func newQuestionTranscriptScanner() *questionTranscriptScanner {
	return &questionTranscriptScanner{entries: map[string]*questionTranscriptEntry{}}
}

type questionTranscriptToolUse struct {
	ID        string
	Questions []string
	Timestamp time.Time
}

type questionTranscriptResult struct {
	Text      string
	IsError   bool
	Timestamp time.Time
}

type questionTranscriptEntry struct {
	offset   int64
	statSize int64
	mtime    time.Time
	uses     map[string]*questionTranscriptToolUse
	order    []string
	results  map[string]questionTranscriptResult
}

func newQuestionTranscriptEntry() *questionTranscriptEntry {
	return &questionTranscriptEntry{
		uses:    map[string]*questionTranscriptToolUse{},
		results: map[string]questionTranscriptResult{},
	}
}

// read returns the parsed entry for path, reading only lines appended since
// the last call. An unreadable file returns an error and never a partial entry
// presented as complete.
func (s *questionTranscriptScanner) read(path string) (*questionTranscriptEntry, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[path]
	if entry == nil {
		entry = newQuestionTranscriptEntry()
		if len(s.entries) >= questionTranscriptMaxEntries {
			for existing := range s.entries {
				if existing != path {
					delete(s.entries, existing)
					break
				}
			}
		}
		s.entries[path] = entry
	}
	if info.Size() < entry.offset {
		// The transcript shrank (rewritten or compacted): start over.
		*entry = *newQuestionTranscriptEntry()
	}
	if info.Size() == entry.statSize &&
		info.ModTime().Equal(entry.mtime) &&
		entry.offset >= entry.statSize {
		return entry, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Seek(entry.offset, io.SeekStart); err != nil {
		return nil, err
	}
	reader := bufio.NewReaderSize(file, 256*1024)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			entry.consumeLine(line)
			entry.offset += int64(len(line))
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	entry.statSize = info.Size()
	entry.mtime = info.ModTime()
	return entry, nil
}

// consumeLine parses one transcript JSON line, keeping only AskUserQuestion
// tool_use calls and the tool_results that answer them.
func (e *questionTranscriptEntry) consumeLine(line []byte) {
	isToolUse := bytes.Contains(line, []byte(`"tool_use"`)) &&
		bytes.Contains(line, []byte(`"AskUserQuestion"`))
	isToolResult := bytes.Contains(line, []byte(`"tool_result"`))
	if !isToolUse && !isToolResult {
		return
	}
	var raw transcriptJSONLine
	if err := json.Unmarshal(line, &raw); err != nil {
		return
	}
	ts, _ := time.Parse(time.RFC3339Nano, raw.Timestamp)
	var blocks []transcriptJSONBlock
	if len(raw.Message.Content) == 0 {
		return
	}
	if err := json.Unmarshal(raw.Message.Content, &blocks); err != nil {
		return
	}
	for _, block := range blocks {
		switch block.Type {
		case "tool_use":
			if block.Name != AskUserQuestionTool || block.ID == "" {
				continue
			}
			use := &questionTranscriptToolUse{
				ID:        block.ID,
				Questions: transcriptToolUseQuestions(block.Input),
				Timestamp: ts,
			}
			if _, exists := e.uses[use.ID]; !exists {
				e.order = append(e.order, use.ID)
			}
			e.uses[use.ID] = use
		case "tool_result":
			if block.ToolUseID == "" {
				continue
			}
			if _, ok := e.uses[block.ToolUseID]; !ok {
				continue
			}
			e.results[block.ToolUseID] = questionTranscriptResult{
				Text:      transcriptToolResultText(block.Content),
				IsError:   block.IsError,
				Timestamp: ts,
			}
		}
	}
}

type transcriptJSONLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type transcriptJSONBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func transcriptToolUseQuestions(input json.RawMessage) []string {
	var payload struct {
		Questions []struct {
			Question string `json:"question"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(input, &payload); err != nil {
		return nil
	}
	out := make([]string, 0, len(payload.Questions))
	for _, question := range payload.Questions {
		out = append(out, question.Question)
	}
	return out
}

func transcriptToolResultText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(content, &text); err == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(content, &blocks); err == nil {
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(content)
}

// lookup returns the tool_result for the card's AskUserQuestion call, if one
// exists. A card carrying its own tool_use_id matches it directly; a card
// whose question_id is the hook open-line id matches by question text and the
// ask timestamp.
func (e *questionTranscriptEntry) lookup(item Item) (questionTranscriptResult, bool) {
	if item.QuestionID != "" {
		if result, ok := e.results[item.QuestionID]; ok {
			return result, true
		}
		if _, ok := e.uses[item.QuestionID]; ok {
			// The call is recorded and has no result yet: the menu is still open.
			return questionTranscriptResult{}, false
		}
	}
	texts := questionTextsForItem(item)
	if len(texts) == 0 {
		return questionTranscriptResult{}, false
	}
	var chosen *questionTranscriptToolUse
	matches := 0
	for _, id := range e.order {
		use := e.uses[id]
		if !useMatchesQuestionTexts(use, texts) {
			continue
		}
		matches++
		if item.AskedAt != nil {
			asked := item.AskedAt.Time()
			if use.Timestamp.Before(asked.Add(-questionMatchBefore)) ||
				use.Timestamp.After(asked.Add(questionMatchAfter)) {
				continue
			}
			if chosen == nil || use.Timestamp.After(chosen.Timestamp) {
				chosen = use
			}
			continue
		}
		if chosen == nil {
			chosen = use
		}
	}
	if chosen == nil {
		return questionTranscriptResult{}, false
	}
	if item.AskedAt == nil && matches != 1 {
		// Without an ask time a repeated question is ambiguous: leave it open.
		return questionTranscriptResult{}, false
	}
	result, ok := e.results[chosen.ID]
	return result, ok
}

func questionTextsForItem(item Item) []string {
	if len(item.Questions) > 0 {
		out := make([]string, 0, len(item.Questions))
		for _, question := range item.Questions {
			if text := strings.TrimSpace(string(question.Payload)); text != "" {
				out = append(out, text)
			}
		}
		return out
	}
	text := strings.TrimSpace(string(item.Payload))
	text = strings.TrimSpace(strings.TrimPrefix(text, questionCardPayloadPrefix))
	if text == "" {
		return nil
	}
	return []string{text}
}

func useMatchesQuestionTexts(use *questionTranscriptToolUse, texts []string) bool {
	if len(use.Questions) == 0 {
		return false
	}
	matched := 0
	for _, want := range texts {
		for _, got := range use.Questions {
			if questionTextMatches(want, got) {
				matched++
				break
			}
		}
	}
	return matched == len(texts)
}

// questionTextMatches compares a card's stored question text with the
// transcript's. The store truncates long payloads, so either side may be a
// prefix of the other.
func questionTextMatches(want, got string) bool {
	a := strings.TrimSpace(want)
	b := strings.TrimSpace(got)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if len(a) <= len(b) {
		return strings.HasPrefix(b, a)
	}
	return strings.HasPrefix(a, b)
}
