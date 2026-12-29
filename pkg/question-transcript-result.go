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

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

//counterfeiter:generate -o ../mocks/question-ended-checker.go --fake-name QuestionEndedChecker . QuestionEndedChecker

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
	questionMatchBefore = 5 * time.Second
	questionMatchAfter  = 5 * time.Second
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
func (c *questionTranscriptChecker) QuestionEnded(
	ctx context.Context,
	item Item,
) (CloseReason, bool) {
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
	if reason, ended := c.transcriptResult(item, sessionID); ended {
		return reason, true
	}
	// A session positively gone (SessionEnd, or a hard kill that wrote none)
	// closes its question cards. IsLive fails open on an unreadable registry, so
	// false is only ever a positive gone answer — and an unclear continuation
	// chain is NOT a positive gone answer: the question stays open.
	if sessionGone(ctx, c.liveness, c.transcripts, sessionID) {
		return QuestionSessionEndedCloseReason, true
	}
	return "", false
}

// sessionGone reports whether the session is PROVABLY gone, following its
// continuation chain: a live session is not gone; a dead session with no
// continuation is gone; a live newest session on a clear chain is not gone; an
// unclear chain — a loop, an unreadable or missing continued transcript,
// several successors — is not provable and reads as NOT gone, so nothing is
// closed or refused on a guess. A nil liveness checker or an empty session id
// is not gone. The card's normal expiry (classifyForRead/isExpired in
// attention-store-impl.go) is the upper limit for a card kept open.
//
// ⚠️ One rule for every caller: the question-ended check and the held-card
// ended wait (askingSessionGone) both decide "gone" here.
func sessionGone(
	ctx context.Context,
	liveness SessionLivenessChecker,
	transcripts TranscriptReader,
	sessionID string,
) bool {
	if liveness == nil || sessionID == "" {
		return false
	}
	if liveness.IsLive(ctx, sessionID) {
		return false
	}
	reader, ok := transcripts.(continuationChainReader)
	if !ok {
		// No chain read: the single-session answer stands — the session is gone.
		return true
	}
	chain := reader.ContinuationChain(sessionID)
	if !chain.Clear {
		return false
	}
	if len(chain.Segments) == 0 {
		return true
	}
	newest := chain.Segments[len(chain.Segments)-1]
	if newest.SessionID == sessionID {
		// No continuation: the session really ended.
		return true
	}
	return !liveness.IsLive(ctx, newest.SessionID)
}

// transcriptResult reads the session's transcript and returns the reason when
// it holds a tool_result for the card's AskUserQuestion call. A missing or
// unreadable transcript proves nothing: it logs and returns false so the card
// stays open.
//
// ⚠️ A session continued under a new id keeps the conversation in the new
// session's transcript; the old transcript ends with the `continued-in`
// record. The result is therefore searched in the chain's transcripts, newest
// first — never in an unclear chain, so another conversation's result is never
// attributed to this card.
func (c *questionTranscriptChecker) transcriptResult(
	item Item,
	sessionID string,
) (CloseReason, bool) {
	if c.transcripts == nil {
		return "", false
	}
	paths := c.transcriptPaths(sessionID)
	if len(paths) == 0 {
		glog.V(2).Infof(
			"question-transcript: no transcript for session %s item %s (keeping open)",
			sessionID,
			item.ItemID,
		)
		return "", false
	}
	for _, path := range paths {
		result, ok, err := c.scanner.lookup(path, item)
		if err != nil {
			glog.Warningf(
				"question-transcript: read %s failed for item %s: %v (keeping open)",
				path,
				item.ItemID,
				err,
			)
			continue
		}
		if !ok {
			continue
		}
		return questionResultReason(result), true
	}
	return "", false
}

// transcriptPaths returns the transcripts to search: the session's own, then
// every session that continued it, newest first. A chain that could not be
// followed unambiguously is not walked — only the session's own transcript is
// searched, so an unclear chain never attributes another conversation's result.
func (c *questionTranscriptChecker) transcriptPaths(sessionID string) []string {
	if paths := c.continuationPaths(sessionID); len(paths) > 0 {
		return paths
	}
	if own := c.transcripts.Paths()[sessionID]; own != "" {
		return []string{own}
	}
	return nil
}

// continuationPaths returns the chain's transcripts, newest first, on a clear
// chain; nil when the chain cannot be followed or holds no readable path.
func (c *questionTranscriptChecker) continuationPaths(sessionID string) []string {
	reader, ok := c.transcripts.(continuationChainReader)
	if !ok {
		return nil
	}
	chain := reader.ContinuationChain(sessionID)
	if !chain.Clear {
		return nil
	}
	paths := make([]string, 0, len(chain.Segments))
	for i := len(chain.Segments) - 1; i >= 0; i-- {
		if chain.Segments[i].Path != "" {
			paths = append(paths, chain.Segments[i].Path)
		}
	}
	return paths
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

// lookup reads any lines appended to path since the last call and resolves
// item against the entry, all under the scanner mutex. The entry is never
// returned: a caller that read it after the lock was released would race a
// concurrent reader that is appending to its maps.
func (s *questionTranscriptScanner) lookup(
	path string,
	item Item,
) (questionTranscriptResult, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return questionTranscriptResult{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entryFor(path, info.Size())
	if !entry.isFresh(info.Size(), info.ModTime()) {
		if err := entry.readMore(path); err != nil {
			return questionTranscriptResult{}, false, err
		}
		entry.statSize = info.Size()
		entry.mtime = info.ModTime()
	}
	result, ok := entry.lookup(item)
	return result, ok, nil
}

// entryFor returns the cached entry for path, creating it and evicting an
// unrelated entry when the cap is reached, or resetting it when the transcript
// shrank (rewritten or compacted). Caller holds s.mu.
func (s *questionTranscriptScanner) entryFor(path string, size int64) *questionTranscriptEntry {
	entry := s.entries[path]
	if entry == nil {
		entry = newQuestionTranscriptEntry()
		if len(s.entries) >= questionTranscriptMaxEntries {
			s.evictOne(path)
		}
		s.entries[path] = entry
	}
	if size < entry.offset {
		*entry = *newQuestionTranscriptEntry()
	}
	return entry
}

// evictOne drops one cached entry other than keep. Caller holds s.mu.
func (s *questionTranscriptScanner) evictOne(keep string) {
	for existing := range s.entries {
		if existing != keep {
			delete(s.entries, existing)
			return
		}
	}
}

// isFresh reports whether the entry already covers this file state.
func (e *questionTranscriptEntry) isFresh(size int64, mtime time.Time) bool {
	return size == e.statSize && mtime.Equal(e.mtime) && e.offset >= e.statSize
}

// readMore consumes the complete lines appended since the last read.
func (e *questionTranscriptEntry) readMore(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Seek(e.offset, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(file, 256*1024)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			e.consumeLine(line)
			e.offset += int64(len(line))
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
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
			e.recordToolUse(block, ts)
		case "tool_result":
			e.recordToolResult(block, ts)
		}
	}
}

func (e *questionTranscriptEntry) recordToolUse(block transcriptJSONBlock, ts time.Time) {
	if block.Name != AskUserQuestionTool || block.ID == "" {
		return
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
}

func (e *questionTranscriptEntry) recordToolResult(block transcriptJSONBlock, ts time.Time) {
	if block.ToolUseID == "" {
		return
	}
	if _, ok := e.uses[block.ToolUseID]; !ok {
		return
	}
	e.results[block.ToolUseID] = questionTranscriptResult{
		Text:      transcriptToolResultText(block.Content),
		IsError:   block.IsError,
		Timestamp: ts,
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
	if result, decided, ok := e.directLookup(item.QuestionID); decided {
		return result, ok
	}
	texts := questionTextsForItem(item)
	if len(texts) == 0 {
		return questionTranscriptResult{}, false
	}
	chosen, matches := e.chooseUse(item, texts)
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

// directLookup resolves a card that carries its own tool_use_id. decided
// reports whether the id was seen in the transcript at all; ok whether it has a
// result yet.
func (e *questionTranscriptEntry) directLookup(
	questionID string,
) (questionTranscriptResult, bool, bool) {
	if questionID == "" {
		return questionTranscriptResult{}, false, false
	}
	if result, ok := e.results[questionID]; ok {
		return result, true, true
	}
	if _, ok := e.uses[questionID]; ok {
		return questionTranscriptResult{}, true, false
	}
	return questionTranscriptResult{}, false, false
}

// chooseUse picks the AskUserQuestion call matching the card's question texts,
// preferring the one closest before the card's ask time. It also reports how
// many calls matched the texts.
func (e *questionTranscriptEntry) chooseUse(
	item Item,
	texts []string,
) (*questionTranscriptToolUse, int) {
	var chosen *questionTranscriptToolUse
	matches := 0
	for _, id := range e.order {
		use := e.uses[id]
		if !useMatchesQuestionTexts(use, texts) {
			continue
		}
		matches++
		if !useMatchesAskTime(use, item.AskedAt) {
			continue
		}
		if chosen == nil || use.Timestamp.After(chosen.Timestamp) {
			chosen = use
		}
	}
	return chosen, matches
}

// useMatchesAskTime reports whether the call sits inside the ask-time window.
// A card with no ask time accepts any call (the caller then requires a unique
// text match).
func useMatchesAskTime(use *questionTranscriptToolUse, askedAt *libtime.DateTime) bool {
	if askedAt == nil {
		return true
	}
	asked := askedAt.Time()
	return !use.Timestamp.Before(asked.Add(-questionMatchBefore)) &&
		!use.Timestamp.After(asked.Add(questionMatchAfter))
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
