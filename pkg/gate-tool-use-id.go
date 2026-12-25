// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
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

// resolveGateToolUseID runs the scripted resolver or the transcript lookup.
func (s *StoreEventSink) resolveGateToolUseID(
	ctx context.Context,
	record EventIngestRecord,
) (string, string, bool) {
	if s.toolUseIDs != nil {
		id, ok := s.toolUseIDs(ctx, record)
		return id, "", ok
	}
	return toolUseFromTranscript(s.transcripts, record)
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
	subject, ok := toolInputSubject(input)
	if !ok {
		return "", false
	}
	return attnlog.FullDetailForItem(
		record.ItemID, record.SessionID, record.Kind, toolName+": "+subject,
	)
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
		return "", "", false
	}
	path := mainPath
	if meta.AgentID != "" {
		path = filepath.Join(
			strings.TrimSuffix(mainPath, ".jsonl"), "subagents", "agent-"+meta.AgentID+".jsonl",
		)
	}
	toolName, body, ok := splitDetailTool(record.Detail)
	if !ok {
		return "", "", false
	}
	// A cut detail cannot be shown equal to the full input; only the event id can
	// prove such a call.
	cut := len([]rune(record.Detail)) >= attnlog.DetailLimit
	blocks, ok := transcriptToolUseBlocks(path)
	if !ok {
		return "", "", false
	}
	var ask time.Time
	if record.TS != nil {
		ask = time.Unix(int64(*record.TS), 0)
	}
	pending := make([]string, 0, 1)
	completed := make([]string, 0, 1)
	pendingFull := ""
	completedFull := ""
	for _, block := range blocks {
		if block.name != toolName || block.id == "" {
			continue
		}
		full, proven := fullDetailFromInput(record, block.name, block.input)
		if !proven {
			subject, ok := toolInputSubject(block.input)
			if !ok || cut || body != attnlog.ScrubDetail(subject) {
				continue
			}
		}
		if !block.resolved {
			pending = append(pending, block.id)
			pendingFull = full
			continue
		}
		if ask.IsZero() || block.at.IsZero() {
			continue
		}
		if block.at.Before(ask.Add(-gateAskLag)) || block.at.After(ask.Add(gateAskSkew)) {
			continue
		}
		completed = append(completed, block.id)
		completedFull = full
	}
	if len(pending) == 1 {
		return pending[0], pendingFull, true
	}
	if len(pending) == 0 && len(completed) == 1 {
		return completed[0], completedFull, true
	}
	return "", "", false
}

// splitDetailTool splits a hook detail of the form `<tool>: <detail>`.
func splitDetailTool(detail string) (string, string, bool) {
	toolName, body, found := strings.Cut(detail, ": ")
	if !found || toolName == "" || body == "" {
		return "", "", false
	}
	return toolName, body, true
}

// toolInputSubject returns the value the hook's `toolDetail` renders for a tool
// input, in the same key order the hook reads: command, file_path, path, url,
// pattern, query, description, prompt — else the compact JSON of the input.
func toolInputSubject(input json.RawMessage) (string, bool) {
	if len(input) == 0 {
		return "", false
	}
	var value any
	if err := json.Unmarshal(input, &value); err != nil {
		return "", false
	}
	object, ok := value.(map[string]any)
	if !ok {
		return compactJSONForMatch(value)
	}
	for _, key := range []string{
		"command", "file_path", "path", "url", "pattern", "query", "description", "prompt",
	} {
		if text, ok := object[key].(string); ok && text != "" {
			return text, true
		}
	}
	return compactJSONForMatch(object)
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
	uses := make([]transcriptToolUseBlock, 0)
	resolved := map[string]bool{}
	walkTranscriptLines(tail, func(line []byte) {
		if !bytes.Contains(line, []byte(`"tool_use"`)) &&
			!bytes.Contains(line, []byte(`"tool_result"`)) {
			return
		}
		var rec record
		if err := json.Unmarshal(line, &rec); err != nil || rec.Message == nil {
			return
		}
		var at time.Time
		if rec.Timestamp != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, rec.Timestamp); err == nil {
				at = parsed
			}
		}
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
					resolved[b.ToolUseID] = true
				}
			}
		}
	})
	for i := range uses {
		uses[i].resolved = resolved[uses[i].id]
	}
	return uses, true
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
	subject, ok := toolInputSubject(question.Input)
	if !ok {
		return false
	}
	raw := question.ToolName + ": " + subject
	full, proven := attnlog.FullDetailForItem(
		string(item.DedupKey), string(item.ProducerID), "permission", raw,
	)
	return proven && full == raw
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
	subject, ok := toolInputSubject(question.Input)
	if !ok {
		return false
	}
	// Raw equality: the stored detail was redacted by the hook, so a
	// credential-bearing command differs from the raw input and is refused.
	return body == subject
}
