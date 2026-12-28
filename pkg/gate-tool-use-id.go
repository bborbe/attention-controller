// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/attention-controller/pkg/attnlog"
)

// eventIngestTranscriptLocator resolves a session's newest transcript path by
// session id — never the hook event's own `transcript` path, which can carry
// the pre-migration vault directory.
type eventIngestTranscriptLocator interface {
	Path(sessionID string) string
}

// eventIngestToolUseIDResolver resolves the harness tool_use_id of the tool
// call a permission hook event describes, from the session transcript. It is a
// seam so a spec can script the lookup.
type eventIngestToolUseIDResolver func(
	ctx context.Context,
	record EventIngestRecord,
) (string, bool)

const (
	// gateToolUseLookupAttempts is how many times the transcript lookup is
	// retried before the card is held — the transcript line can land a moment
	// after the hook event.
	gateToolUseLookupAttempts = 3
	// gateToolUseLookupInterval is the pause between transcript lookup attempts.
	gateToolUseLookupInterval = 100 * time.Millisecond
)

// resolveGateToolUseIDWithRetry looks the tool_use_id up a few times within a
// short bound, then gives up (the card is held with no id and closes at its
// bound). It also returns the call's full detail when the event id proves it.
func (s *StoreEventSink) resolveGateToolUseIDWithRetry(
	ctx context.Context,
	record EventIngestRecord,
) (string, string) {
	for attempt := 1; attempt <= gateToolUseLookupAttempts; attempt++ {
		if id, full, ok := s.resolveGateToolUseID(ctx, record); ok && id != "" {
			return id, full
		}
		if attempt == gateToolUseLookupAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return "", ""
		case <-time.After(gateToolUseLookupInterval):
		}
	}
	return "", ""
}

// resolveGateToolUseID runs the scripted resolver, the transcript lookup, then
// the session-record tie-break for an ambiguous transcript match.
func (s *StoreEventSink) resolveGateToolUseID(
	ctx context.Context,
	record EventIngestRecord,
) (string, string, bool) {
	if s.toolUseIDs != nil {
		id, ok := s.toolUseIDs(ctx, record)
		return id, "", ok
	}
	if id, full, ok := toolUseFromTranscript(s.transcripts, record); ok {
		// ⚠️ A question id belongs to ONE card: the same ask presented twice (a
		// second open line for the same tool call) must not stamp the first
		// card's id onto a second card of the session.
		if s.questionIDAlreadyCarried(ctx, record.SessionID, id) {
			return "", "", false
		}
		return id, full, true
	}
	return s.toolUseIDFromRecord(ctx, record)
}

// toolUseIDFromRecord resolves a card's question id from the session record when
// the transcript match was ambiguous — the same Edit on one file emitted twice
// inside the ask window.
//
// ⚠️ The record's id is accepted ONLY when it is certainly this ask's:
//   - the record is a HEADLESS session (a tab record's question id is the hook
//     item id, not a tool_use id),
//   - the record names the question (open with OpenedAt, or the last closed one),
//   - EXACTLY ONE transcript block matching this event's detail was emitted AT
//     this ask (block timestamp within `gateAskSkew` either side of the ask),
//     and the record's id is that block — a matching block from an EARLIER ask
//     is not this card's id, and two identical parallel blocks leave the id
//     empty because nothing tells them apart,
//   - an open question's OpenedAt sits inside this ask's window, and
//   - no other card of the session already carries the id.
//
// Otherwise the card stays with no id: a wrong id is worse than an empty one.
func (s *StoreEventSink) toolUseIDFromRecord(
	ctx context.Context,
	record EventIngestRecord,
) (string, string, bool) {
	if s.sessionRecords == nil || record.SessionID == "" || record.TS == nil {
		return "", "", false
	}
	rec, found, err := s.sessionRecords.Get(ctx, record.SessionID)
	if err != nil || !found || rec.SessionType != HeadlessSessionRecordSessionType {
		return "", "", false
	}
	ask := askTimeOf(record)
	id, ok := recordQuestionIDForAsk(rec, ask)
	if !ok {
		return "", "", false
	}
	candidates := toolUseBlocksAtAsk(s.transcripts, record)
	if len(candidates) != 1 || candidates[0] != id {
		return "", "", false
	}
	if s.questionIDAlreadyCarried(ctx, record.SessionID, id) {
		return "", "", false
	}
	return id, "", true
}

// transcriptAskSettled reports whether every transcript block matching the
// event's detail at the ask already carries its tool_result — the call ran (or
// was refused), so the permission prompt is over and no card is needed. False
// when the transcript is unreadable, no matching block sits at the ask (within
// gateAskSkew either side), or any matching block is still unresolved.
func transcriptAskSettled(
	locator eventIngestTranscriptLocator,
	record EventIngestRecord,
) bool {
	if record.SessionID == "" || record.Detail == "" {
		return false
	}
	path, ok := transcriptPathFor(locator, record)
	if !ok {
		return false
	}
	toolName, body, ok := splitDetailTool(record.Detail)
	if !ok {
		return false
	}
	blocks, ok := transcriptToolUseBlocks(path)
	if !ok {
		return false
	}
	ask := askTimeOf(record)
	if ask.IsZero() {
		return false
	}
	cut := len([]rune(record.Detail)) >= attnlog.DetailLimit
	fitting := 0
	for _, block := range blocks {
		if block.name != toolName || block.id == "" || block.at.IsZero() {
			continue
		}
		if block.at.Before(ask.Add(-gateAskSkew)) || block.at.After(ask.Add(gateAskSkew)) {
			continue
		}
		if _, ok := blockMatchesDetail(record, block, body, cut); !ok {
			continue
		}
		if !block.resolved {
			return false
		}
		fitting++
	}
	return fitting > 0
}

// questionRefusalSettleWindow is how long after its ask a question event may
// wait for the transcript to gain the tool_result that ends its AskUserQuestion
// call.
//
// ⚠️ The manager-menu guard is a sibling PreToolUse hook: it decides in the
// same round as the hook that writes the question's open line, and the harness
// writes the refusal tool_result only when the guard returns. Measured
// 2026-12-28 on two refused menus: the refusal tool_result landed 22 ms before
// and 306 ms after the hook's open line. The guard's hook timeout is 5 s, and
// its slowest rule probes the attention store with a 1 s timeout, so one second
// from the ask covers the decision without holding a genuinely open menu's
// card: the pre-fix ask→card lag was 0.70–4.18 s (p50 1.72 s, n=37).
var questionRefusalSettleWindow = time.Second

// questionRefusalPollInterval is the pause between transcript re-reads while a
// fresh question's AskUserQuestion block is still unresolved.
var questionRefusalPollInterval = 100 * time.Millisecond

// questionAskSettled reports whether the AskUserQuestion call a question event
// describes has already ended: every transcript AskUserQuestion block matching
// the event's question text at the ask already carries its tool_result.
//
// The harness writes that tool_result when the call ends — a normal answer, an
// Esc cancel, a gate timeout, and a refusal by a PreToolUse hook (the
// manager-menu guard) alike — while a still-open menu has none. A refused menu
// therefore leaves a settled block in the transcript even though no
// PostToolUse event was ever emitted, and no card may be created for it.
//
// ⚠️ Positive proof only, like transcriptAskSettled: an unreadable transcript,
// no matching block at the ask, or any matching block still unresolved keeps
// the card. While the matching block is unresolved and the ask is fresh the
// read repeats for questionRefusalSettleWindow — the open line can be written
// before the guard's refusal tool_result lands.
func questionAskSettled(
	ctx context.Context,
	locator eventIngestTranscriptLocator,
	record EventIngestRecord,
	now func() time.Time,
) bool {
	if record.SessionID == "" || record.Detail == "" || record.TS == nil {
		return false
	}
	deadline := time.Unix(0, int64(*record.TS*float64(time.Second))).
		Add(questionRefusalSettleWindow)
	for {
		select {
		case <-ctx.Done():
			return false
		default:
		}
		settled, pending := questionBlocksAtAsk(ctx, locator, record)
		if settled {
			return true
		}
		if !pending || now == nil || !now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(questionRefusalPollInterval):
		}
	}
}

// questionBlocksAtAsk reports whether the AskUserQuestion blocks matching the
// event's question text at the ask are settled (every fitting block already
// carries its tool_result) or still pending (at least one has none).
func questionBlocksAtAsk(
	ctx context.Context,
	locator eventIngestTranscriptLocator,
	record EventIngestRecord,
) (settled bool, pending bool) {
	path, ok := transcriptPathFor(locator, record)
	if !ok {
		return false, false
	}
	blocks, ok := transcriptToolUseBlocks(path)
	if !ok {
		return false, false
	}
	ask := askTimeOf(record)
	if ask.IsZero() {
		return false, false
	}
	fitting := 0
	for _, block := range blocks {
		select {
		case <-ctx.Done():
			return false, false
		default:
		}
		if block.name != AskUserQuestionTool || block.id == "" || block.at.IsZero() {
			continue
		}
		if block.at.Before(ask.Add(-gateAskSkew)) || block.at.After(ask.Add(gateAskSkew)) {
			continue
		}
		if !blockMatchesQuestion(record.Detail, block.input) {
			continue
		}
		fitting++
		if !block.resolved {
			return false, true
		}
	}
	return fitting > 0, false
}

// blockMatchesQuestion reports whether an AskUserQuestion block's input
// describes the question text the event's detail carries.
//
// The two hooks render the detail differently: the Python hook writes the
// first question's text, the Go hook joins every question payload with a
// newline. A block fits when its first question matches the detail, or — for
// a multi-question ask — when the joined questions match it.
func blockMatchesQuestion(detail string, input json.RawMessage) bool {
	questions := transcriptToolUseQuestions(input)
	if len(questions) == 0 {
		return false
	}
	if questionTextMatches(detail, questions[0]) {
		return true
	}
	return len(questions) > 1 && questionTextMatches(detail, strings.Join(questions, "\n"))
}

// recordQuestionIDForAsk returns the question id the session record names for
// this ask: the open question whose OpenedAt is inside the ask window, else the
// last closed question (the park's tool_use_id — the transcript block join
// proves it is this ask's).
func recordQuestionIDForAsk(rec SessionRecord, ask time.Time) (string, bool) {
	if q := rec.Question; q != nil && q.IsOpen() && q.ID != "" && q.OpenedAt != nil {
		opened := q.OpenedAt.Time()
		if !opened.Before(ask.Add(-gateAskSkew)) && !opened.After(ask.Add(gateAskLag)) {
			return q.ID, true
		}
	}
	if rec.Closed != nil && rec.Closed.QuestionID != "" {
		return rec.Closed.QuestionID, true
	}
	return "", false
}

// toolUseBlocksAtAsk returns the ids of transcript blocks matching the event's
// detail whose own record timestamp sits at the ask (within gateAskSkew either
// side) — the candidates a record's question id may name.
func toolUseBlocksAtAsk(
	locator eventIngestTranscriptLocator,
	record EventIngestRecord,
) []string {
	if record.SessionID == "" || record.Detail == "" {
		return nil
	}
	path, ok := transcriptPathFor(locator, record)
	if !ok {
		return nil
	}
	toolName, body, ok := splitDetailTool(record.Detail)
	if !ok {
		return nil
	}
	blocks, ok := transcriptToolUseBlocks(path)
	if !ok {
		return nil
	}
	ask := askTimeOf(record)
	if ask.IsZero() {
		return nil
	}
	cut := len([]rune(record.Detail)) >= attnlog.DetailLimit
	ids := make([]string, 0)
	for _, block := range blocks {
		if block.name != toolName || block.id == "" || block.at.IsZero() {
			continue
		}
		if block.at.Before(ask.Add(-gateAskSkew)) || block.at.After(ask.Add(gateAskSkew)) {
			continue
		}
		if _, ok := blockMatchesDetail(record, block, body, cut); !ok {
			continue
		}
		ids = append(ids, block.id)
	}
	return ids
}

// fullDetailFromInput rebuilds the uncut detail of a tool call and returns it,
// masked as the hook masked it, when the event's id is the hash of exactly that
// text.
func fullDetailFromInput(
	record EventIngestRecord,
	toolName string,
	input json.RawMessage,
) (string, bool) {
	if record.Kind != "permission" || toolName == "" {
		return "", false
	}
	for _, subject := range toolInputSubjects(input) {
		if full, ok := attnlog.FullDetailForItem(
			record.ItemID, record.SessionID, record.Kind, toolName+": "+subject,
		); ok {
			return full, true
		}
	}
	return "", false
}

// proveFullPayload carries the proven whole command to the permission-tier
// classifier when the hook cut the event's detail. A detail that was not cut
// already reached the classifier whole.
func (r *PushRequest) proveFullPayload(record EventIngestRecord, full string) {
	if full == "" || len([]rune(record.Detail)) < attnlog.DetailLimit {
		return
	}
	r.fullPayload = Payload(full)
	r.fullPayloadProven = true
}

// transcriptToolUseBlock is one assistant tool_use block.
type transcriptToolUseBlock struct {
	id    string
	name  string
	input json.RawMessage
	// resolved reports whether a tool_result for this block is already in the
	// transcript — the call has run (or been refused) by the time the card is
	// created.
	resolved bool
	// at is the assistant record's own timestamp: when the model emitted the
	// call. Zero when the transcript line carries none.
	at time.Time
}

// toolUseFromTranscript finds the harness tool_use_id of the tool call the
// permission event describes.
//
// ⚠️ The hook's PermissionRequest payload carries no tool_use_id in the common
// case, so the card cannot learn its id from the event. The assistant's
// tool_use block in the transcript carries the id AND the exact input the hook
// derived its detail from. The lookup accepts a block only when its name and
// input content match the event's detail (same scrub both sides), or when the
// event's id is the hash of the block's whole input (the only proof for a
// detail the hook cut), and only when EXACTLY ONE such block exists. Zero or an
// ambiguity leaves the card with no id, which is the held/closed direction, not
// a guess.
//
// ⚠️ A PENDING block (no tool_result yet) is the usual case, but the ingest can
// consume the open line 15–30 s after the ask — by then the gate has usually
// been answered and the tool has run, so the call's block already carries its
// tool_result. Measured 2026-12-24 (24 h SC5 reading, v0.176.0 window): 50
// empty-`question_id` cards, 36 of them `gate_held`; e.g. card 90d61f9f (ask
// 23:41:39.93Z, card 23:41:55.90Z) matched 4 subagent transcript blocks and all
// 4 already had a tool_result, so the pending-only lookup returned nothing. A
// completed block is therefore accepted too, but only when its own record
// timestamp sits in the ask window (`[ask − gateAskLag, ask + gateAskSkew]`) —
// the model emits the call just before the prompt appears, so the block's
// timestamp is at or a fraction of a second before the ask, while an older call
// with the same command (a repeated `ls`) is minutes away. Pending blocks are
// preferred; a completed block is used only when no pending match exists.
//
// The second result is the call's full detail when the event id proves it, else
// empty.
func toolUseFromTranscript(
	locator eventIngestTranscriptLocator,
	record EventIngestRecord,
) (string, string, bool) {
	if record.SessionID == "" || record.Detail == "" {
		return "", "", false
	}
	path, ok := transcriptPathFor(locator, record)
	if !ok {
		return "", "", false
	}
	toolName, body, ok := splitDetailTool(record.Detail)
	if !ok {
		return "", "", false
	}
	blocks, ok := transcriptToolUseBlocks(path)
	if !ok {
		return "", "", false
	}
	match := matchToolUseBlocks(record, blocks, toolName, body, askTimeOf(record))
	if len(match.pending) == 1 {
		return match.pending[0], match.pendingFull, true
	}
	if len(match.pending) == 0 && len(match.completed) == 1 {
		return match.completed[0], match.completedFull, true
	}
	return "", "", false
}

// transcriptPathFor resolves the transcript file the event's tool call lives in:
// the session's main transcript, or the subagent transcript when the event
// names an `agent_id`.
func transcriptPathFor(
	locator eventIngestTranscriptLocator,
	record EventIngestRecord,
) (string, bool) {
	var meta struct {
		Transcript string `json:"transcript"`
		AgentID    string `json:"agent_id"`
	}
	if len(record.Raw) > 0 {
		_ = json.Unmarshal(record.Raw, &meta)
	}
	mainPath := ""
	if locator != nil {
		mainPath = locator.Path(record.SessionID)
	}
	if mainPath == "" {
		mainPath = meta.Transcript
	}
	if mainPath == "" {
		return "", false
	}
	if meta.AgentID == "" {
		return mainPath, true
	}
	return filepath.Join(
		strings.TrimSuffix(mainPath, ".jsonl"), "subagents", "agent-"+meta.AgentID+".jsonl",
	), true
}

// askTimeOf returns the event's own ask time, or the zero time when the line
// carries none.
func askTimeOf(record EventIngestRecord) time.Time {
	if record.TS == nil {
		return time.Time{}
	}
	return time.Unix(int64(*record.TS), 0)
}

// toolUseMatch is the matching blocks of one event, split into the pending ones
// and the completed ones whose record timestamp is at the ask.
type toolUseMatch struct {
	pending       []string
	pendingFull   string
	completed     []string
	completedFull string
}

// matchToolUseBlocks collects the blocks whose tool name and input match the
// event's detail.
func matchToolUseBlocks(
	record EventIngestRecord,
	blocks []transcriptToolUseBlock,
	toolName string,
	body string,
	ask time.Time,
) toolUseMatch {
	// A cut detail cannot be shown equal to the full input; only the event id can
	// prove such a call.
	cut := len([]rune(record.Detail)) >= attnlog.DetailLimit
	var match toolUseMatch
	for _, block := range blocks {
		if block.name != toolName || block.id == "" {
			continue
		}
		full, ok := blockMatchesDetail(record, block, body, cut)
		if !ok {
			continue
		}
		switch {
		case !block.resolved:
			match.pending = append(match.pending, block.id)
			match.pendingFull = full
		case completedBlockAtAsk(block, ask):
			match.completed = append(match.completed, block.id)
			match.completedFull = full
		}
	}
	return match
}

// blockMatchesDetail reports whether the block's name and input are the call the
// event's detail describes, returning the call's full detail when the event id
// proves it.
func blockMatchesDetail(
	record EventIngestRecord,
	block transcriptToolUseBlock,
	body string,
	cut bool,
) (string, bool) {
	full, proven := fullDetailFromInput(record, block.name, block.input)
	if proven {
		return full, true
	}
	if cut {
		return "", false
	}
	for _, subject := range toolInputSubjects(block.input) {
		if body == attnlog.ScrubDetail(subject) {
			return "", true
		}
	}
	return "", false
}

// completedBlockAtAsk reports whether a completed block's record timestamp sits
// in the ask window: the model emits the call just before the prompt appears, so
// the block is at or a fraction of a second before the ask, while an older call
// with the same command is minutes away.
func completedBlockAtAsk(block transcriptToolUseBlock, ask time.Time) bool {
	if ask.IsZero() || block.at.IsZero() {
		return false
	}
	return !block.at.Before(ask.Add(-gateAskLag)) && !block.at.After(ask.Add(gateAskSkew))
}

// splitDetailTool splits a hook detail of the form `<tool>: <detail>`.
func splitDetailTool(detail string) (string, string, bool) {
	toolName, body, found := strings.Cut(detail, ": ")
	if !found || toolName == "" || body == "" {
		return "", "", false
	}
	return toolName, body, true
}

// toolInputSubject returns the first rendering the hooks' `toolDetail` can
// produce for a tool input — the Go hook's key order (command, file_path, path,
// url, pattern, query, description, prompt), else the compact JSON of the input.
func toolInputSubject(input json.RawMessage) (string, bool) {
	subjects := toolInputSubjects(input)
	if len(subjects) == 0 {
		return "", false
	}
	return subjects[0], true
}

// pythonHookFallbackLimit is how many characters the Python hook's
// `tool_detail()` keeps of its `json.dumps(tool_input)` fallback.
const pythonHookFallbackLimit = 120

// toolInputSubjects returns every rendering the two hooks' `toolDetail` can
// produce for a tool input, in the order the matcher prefers them:
//   - the Go hook's key order: command, file_path, path, url, pattern, query,
//     description, prompt — else compact JSON;
//   - the Python hook's (`attention-log.py` `tool_detail()`) key order:
//     command, description, file_path — else `json.dumps(input)` (default
//     separators ", " / ": ", ASCII-escaped strings, input key order) when the
//     whole rendering fits in 120 characters; a longer rendering is cut by the
//     hook and is NOT accepted (see below).
//
// ⚠️ The PermissionRequest hook on the Mac is the Python one, so a fallback
// detail (a tool with no command/description/file_path key — e.g. `Skill`)
// arrives as `json.dumps(input)[:120]` — `{"skill": "playwright-cli"}`, with a
// space after the colon — while the Go writer emits compact JSON
// `{"skill":"playwright-cli"}`. Matching only one rendering left every
// fallback-detail card with an empty `question_id` (4 mismatches in the
// 2026-12-27/28 SC5 reading: `Skill: {"skill": "playwright-cli"}`).
func toolInputSubjects(input json.RawMessage) []string {
	if len(input) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(input, &value); err != nil {
		return nil
	}
	object, isObject := value.(map[string]any)
	goKey, pythonKey := "", ""
	if isObject {
		goKey = firstStringValue(object, toolInputGoKeys)
		pythonKey = firstStringValue(object, toolInputPythonKeys)
	}
	subjects := make([]string, 0, 2)
	// Each hook renders ONE subject per input: its first priority key's value,
	// else its JSON fallback. A fallback rendering is therefore never a
	// candidate when that hook would have returned a key's value.
	if goKey != "" {
		addSubject(&subjects, goKey)
	} else if compact, ok := compactJSONForMatch(value); ok {
		addSubject(&subjects, compact)
	}
	// ⚠️ The Python rendering is accepted ONLY when it was not cut: the Python
	// hook hashes the detail AFTER cutting it at 120 characters, so a cut detail
	// is a prefix of every call sharing the first 120 characters — the hash proof
	// and the string match would both bind a park to the wrong call. A card whose
	// fallback detail was cut therefore stays without an id (fail-closed, as
	// before this change).
	if pythonKey != "" {
		addSubject(&subjects, pythonKey)
	} else if python, ok := pythonHookJSONFull(input); ok &&
		len([]rune(python)) <= pythonHookFallbackLimit {
		addSubject(&subjects, python)
	}
	return subjects
}

// addSubject appends a non-empty rendering not already in the list.
func addSubject(subjects *[]string, text string) {
	if text == "" || containsString(*subjects, text) {
		return
	}
	*subjects = append(*subjects, text)
}

// toolInputGoKeys is the Go hook's `toolDetail` key priority.
var toolInputGoKeys = []string{
	"command", "file_path", "path", "url", "pattern", "query", "description", "prompt",
}

// toolInputPythonKeys is the Python hook's `tool_detail()` key priority.
var toolInputPythonKeys = []string{"command", "description", "file_path"}

// firstStringValue returns the first non-empty string value among the keys, in
// order.
func firstStringValue(object map[string]any, keys []string) string {
	for _, key := range keys {
		if text, ok := object[key].(string); ok && text != "" {
			return text
		}
	}
	return ""
}

// pythonHookJSON renders a tool input the way the Python hook's
// `json.dumps(tool_input)[:120]` does: default separators `, ` and `: `,
// ASCII-escaped strings, the input's own key order, cut at 120 characters.
func pythonHookJSON(input json.RawMessage) (string, bool) {
	full, ok := pythonHookJSONFull(input)
	if !ok {
		return "", false
	}
	runes := []rune(full)
	if len(runes) > pythonHookFallbackLimit {
		runes = runes[:pythonHookFallbackLimit]
	}
	return string(runes), true
}

// pythonHookJSONFull renders a tool input the way Python's `json.dumps` does,
// uncut — the whole rendering a 120-character-cut detail was taken from.
func pythonHookJSONFull(input json.RawMessage) (string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	value, ok := decodeOrderedJSON(decoder)
	if !ok {
		return "", false
	}
	var buffer strings.Builder
	if !writePythonJSON(&buffer, value) {
		return "", false
	}
	return buffer.String(), true
}

// orderedJSONMember is one key/value pair of an order-preserving JSON object.
type orderedJSONMember struct {
	key   string
	value any
}

// orderedJSONObject is a JSON object that keeps its own key order.
type orderedJSONObject []orderedJSONMember

// decodeOrderedJSON decodes one JSON value while keeping object key order.
func decodeOrderedJSON(decoder *json.Decoder) (any, bool) {
	token, err := decoder.Token()
	if err != nil {
		return nil, false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return token, true
	}
	switch delim {
	case '{':
		return decodeOrderedObject(decoder)
	case '[':
		return decodeOrderedArray(decoder)
	}
	return nil, false
}

// decodeOrderedObject decodes an object whose opening brace is already read.
func decodeOrderedObject(decoder *json.Decoder) (any, bool) {
	object := orderedJSONObject{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, false
		}
		value, ok := decodeOrderedJSON(decoder)
		if !ok {
			return nil, false
		}
		// Python's `json.loads` collapses duplicate keys: the first position
		// stays, the last value wins.
		replaced := false
		for i := range object {
			if object[i].key == key {
				object[i].value = value
				replaced = true
				break
			}
		}
		if !replaced {
			object = append(object, orderedJSONMember{key: key, value: value})
		}
	}
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	return object, true
}

// decodeOrderedArray decodes an array whose opening bracket is already read.
func decodeOrderedArray(decoder *json.Decoder) (any, bool) {
	array := make([]any, 0)
	for decoder.More() {
		value, ok := decodeOrderedJSON(decoder)
		if !ok {
			return nil, false
		}
		array = append(array, value)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	return array, true
}

// writePythonJSON writes one decoded value in Python's `json.dumps` default
// formatting.
func writePythonJSON(buffer *strings.Builder, value any) bool {
	switch v := value.(type) {
	case nil:
		buffer.WriteString("null")
	case bool:
		if v {
			buffer.WriteString("true")
		} else {
			buffer.WriteString("false")
		}
	case string:
		buffer.WriteString(pythonJSONString(v))
	case json.Number:
		buffer.WriteString(pythonJSONNumber(v))
	case []any:
		return writePythonArray(buffer, v)
	case orderedJSONObject:
		return writePythonObject(buffer, v)
	default:
		return false
	}
	return true
}

// writePythonArray writes a JSON array in Python's default formatting.
func writePythonArray(buffer *strings.Builder, array []any) bool {
	buffer.WriteByte('[')
	for i, item := range array {
		if i > 0 {
			buffer.WriteString(", ")
		}
		if !writePythonJSON(buffer, item) {
			return false
		}
	}
	buffer.WriteByte(']')
	return true
}

// writePythonObject writes a JSON object in Python's default formatting.
func writePythonObject(buffer *strings.Builder, object orderedJSONObject) bool {
	buffer.WriteByte('{')
	for i, member := range object {
		if i > 0 {
			buffer.WriteString(", ")
		}
		buffer.WriteString(pythonJSONString(member.key))
		buffer.WriteString(": ")
		if !writePythonJSON(buffer, member.value) {
			return false
		}
	}
	buffer.WriteByte('}')
	return true
}

// pythonJSONString renders a string as Python's `json.dumps` does with
// `ensure_ascii=True`: control characters and every non-ASCII rune escaped,
// astral runes as a surrogate pair.
func pythonJSONString(text string) string {
	var buffer strings.Builder
	buffer.WriteByte('"')
	for _, r := range text {
		writePythonRune(&buffer, r)
	}
	buffer.WriteByte('"')
	return buffer.String()
}

// writePythonRune writes one rune escaped the way Python's `json.dumps` does
// with `ensure_ascii=True`.
func writePythonRune(buffer *strings.Builder, r rune) {
	switch r {
	case '"':
		buffer.WriteString(`\"`)
	case '\\':
		buffer.WriteString(`\\`)
	case '\b':
		buffer.WriteString(`\b`)
	case '\f':
		buffer.WriteString(`\f`)
	case '\n':
		buffer.WriteString(`\n`)
	case '\r':
		buffer.WriteString(`\r`)
	case '\t':
		buffer.WriteString(`\t`)
	default:
		switch {
		case r >= 0x20 && r < 0x7f:
			buffer.WriteRune(r)
		case r <= 0xffff:
			fmt.Fprintf(buffer, `\u%04x`, r)
		default:
			r -= 0x10000
			fmt.Fprintf(buffer, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		}
	}
}

// pythonJSONNumber renders a JSON number as Python's `json.dumps` does: an
// integer literal unchanged (Python parses it as an int — `-0` is `0`), a float
// in Python's shortest repr (fixed notation while -4 <= exponent < 16,
// scientific otherwise).
func pythonJSONNumber(number json.Number) string {
	raw := number.String()
	if !strings.ContainsAny(raw, ".eE") {
		if raw == "-0" {
			return "0"
		}
		return raw
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return raw
	}
	switch {
	case math.IsNaN(parsed):
		return "NaN"
	case math.IsInf(parsed, 1):
		return "Infinity"
	case math.IsInf(parsed, -1):
		return "-Infinity"
	}
	return formatPythonFloat(parsed)
}

// formatPythonFloat renders a float the way Python's `repr` does: the shortest
// round-trip digits, in fixed notation while the decimal exponent sits in
// [-4, 16) and scientific notation otherwise, with `.0` kept on whole numbers.
func formatPythonFloat(value float64) string {
	scientific := strconv.FormatFloat(value, 'e', -1, 64)
	mantissa, exponentText, found := strings.Cut(scientific, "e")
	if !found {
		return scientific
	}
	exponent, err := strconv.Atoi(exponentText)
	if err != nil {
		return scientific
	}
	negative := strings.HasPrefix(mantissa, "-")
	digits := strings.Replace(strings.TrimPrefix(mantissa, "-"), ".", "", 1)
	var text string
	if exponent >= -4 && exponent < 16 {
		text = formatPythonFixed(digits, exponent)
	} else {
		text = formatPythonScientific(digits, exponent)
	}
	if negative {
		return "-" + text
	}
	return text
}

// formatPythonFixed renders shortest digits in Python's fixed float notation.
func formatPythonFixed(digits string, exponent int) string {
	if exponent < 0 {
		return "0." + strings.Repeat("0", -exponent-1) + digits
	}
	if exponent+1 >= len(digits) {
		return digits + strings.Repeat("0", exponent+1-len(digits)) + ".0"
	}
	return digits[:exponent+1] + "." + digits[exponent+1:]
}

// formatPythonScientific renders shortest digits in Python's scientific float
// notation: one digit, then `.` and the rest when there are more digits, then
// `e±NN`.
func formatPythonScientific(digits string, exponent int) string {
	mantissa := digits[:1]
	if len(digits) > 1 {
		mantissa += "." + digits[1:]
	}
	sign := "+"
	if exponent < 0 {
		sign = "-"
		exponent = -exponent
	}
	return fmt.Sprintf("%se%s%02d", mantissa, sign, exponent)
}

// compactJSONForMatch renders a value the way the hook's compact JSON fallback
// does: HTML escaping disabled, map keys sorted (encoding/json sorts them), no
// trailing newline.
func compactJSONForMatch(value any) (string, bool) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", false
	}
	return strings.TrimRight(buffer.String(), "\n"), true
}

// transcriptToolUseBlocks returns every assistant tool_use block in the
// transcript tail, in order, each marked resolved when a tool_result for it is
// also in the tail and stamped with its assistant record's timestamp.
func transcriptToolUseBlocks(path string) ([]transcriptToolUseBlock, bool) {
	tail, ok := readTranscriptWindow(path, nil)
	if !ok {
		return nil, false
	}
	uses := make([]transcriptToolUseBlock, 0)
	resolved := map[string]bool{}
	walkTranscriptLines(tail, func(line []byte) {
		if !bytes.Contains(line, []byte(`"tool_use"`)) &&
			!bytes.Contains(line, []byte(`"tool_result"`)) {
			return
		}
		lineUses, lineResolved, ok := parseTranscriptBlocks(line)
		if !ok {
			return
		}
		uses = append(uses, lineUses...)
		for _, id := range lineResolved {
			resolved[id] = true
		}
	})
	for i := range uses {
		uses[i].resolved = resolved[uses[i].id]
	}
	return uses, true
}

// parseTranscriptBlocks decodes one transcript line into its tool_use blocks
// (stamped with the record's timestamp) and the tool_use_ids its tool_result
// blocks resolve.
func parseTranscriptBlocks(line []byte) ([]transcriptToolUseBlock, []string, bool) {
	type block struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		ToolUseID string          `json:"tool_use_id"`
		Input     json.RawMessage `json:"input"`
	}
	type message struct {
		Content []block `json:"content"`
	}
	type record struct {
		Timestamp string   `json:"timestamp"`
		Message   *message `json:"message"`
	}
	var rec record
	if err := json.Unmarshal(line, &rec); err != nil || rec.Message == nil {
		return nil, nil, false
	}
	at := parseTranscriptTime(rec.Timestamp)
	uses := make([]transcriptToolUseBlock, 0)
	resolved := make([]string, 0)
	for _, b := range rec.Message.Content {
		switch b.Type {
		case "tool_use":
			uses = append(uses, transcriptToolUseBlock{
				id:    b.ID,
				name:  b.Name,
				input: b.Input,
				at:    at,
			})
		case "tool_result":
			if b.ToolUseID != "" {
				resolved = append(resolved, b.ToolUseID)
			}
		}
	}
	return uses, resolved, true
}

// parseTranscriptTime parses a transcript record's RFC3339 timestamp, returning
// the zero time when it is absent or unreadable.
func parseTranscriptTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// gateHeldCardMatches reports whether the park is provably the call a held card
// describes: its stored detail equals the full input, or its dedup key — the
// event id — is the hash of the full input.
//
// ⚠️ The hash proof is refused when the input holds anything the hook would
// mask, the same strictness gateFullInputMatches applies: a masked value is not
// covered by the hash.
func gateHeldCardMatches(item Item, question *WrapperQuestion) bool {
	if gateFullInputMatches(string(item.Payload), question) {
		return true
	}
	if question == nil || question.ToolName == "" {
		return false
	}
	for _, subject := range toolInputSubjects(question.Input) {
		raw := question.ToolName + ": " + subject
		full, proven := attnlog.FullDetailForItem(
			string(item.DedupKey), string(item.ProducerID), "permission", raw,
		)
		if proven && full == raw {
			return true
		}
	}
	return false
}

// gateFullInputMatches reports whether the park is provably the call the card's
// stored detail describes: the tool name matches and the full input value
// equals the stored detail body, with no truncation and no scrubbing.
//
// ⚠️ This is the later bind's stricter join. The creation-time bind's windowed
// rule is not enough here: a card bound later must be proven by the card's own
// stored content, and if the detail was cut or redacted so full equality cannot
// be shown, the card is left held rather than bound.
func gateFullInputMatches(payload string, question *WrapperQuestion) bool {
	if question == nil || question.ToolName == "" {
		return false
	}
	if len([]rune(payload)) >= eventIngestPayloadLimit {
		return false
	}
	prefix := question.ToolName + ": "
	if !strings.HasPrefix(payload, prefix) {
		return false
	}
	body := strings.TrimPrefix(payload, prefix)
	// Raw equality: the stored detail was redacted by the hook, so a
	// credential-bearing command differs from the raw input and is refused.
	for _, subject := range toolInputSubjects(question.Input) {
		if body == subject {
			return true
		}
	}
	return false
}
