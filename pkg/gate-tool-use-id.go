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
// bound).
func (s *StoreEventSink) resolveGateToolUseIDWithRetry(
	ctx context.Context,
	record EventIngestRecord,
) string {
	for attempt := 1; attempt <= gateToolUseLookupAttempts; attempt++ {
		if id, ok := s.resolveGateToolUseID(ctx, record); ok && id != "" {
			return id
		}
		if attempt == gateToolUseLookupAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(gateToolUseLookupInterval):
		}
	}
	return ""
}

// resolveGateToolUseID runs the scripted resolver or the transcript lookup.
func (s *StoreEventSink) resolveGateToolUseID(
	ctx context.Context,
	record EventIngestRecord,
) (string, bool) {
	if s.toolUseIDs != nil {
		return s.toolUseIDs(ctx, record)
	}
	return toolUseIDFromTranscript(s.transcripts, record)
}

// transcriptToolUseBlock is one assistant tool_use block.
type transcriptToolUseBlock struct {
	id    string
	name  string
	input json.RawMessage
}

// toolUseIDFromTranscript finds the harness tool_use_id of the tool call the
// permission event describes.
//
// ⚠️ The hook's PermissionRequest payload carries no tool_use_id in the common
// case, so the card cannot learn its id from the event. The assistant's
// tool_use block in the transcript carries the id AND the exact input the hook
// derived its detail from. The lookup accepts a block only when its name and
// input content match the event's detail (same scrub both sides) and it has no
// tool_result yet, and only when EXACTLY ONE such block exists — zero or an
// ambiguity leaves the card with no id, which is the held/closed direction, not
// a guess.
func toolUseIDFromTranscript(
	locator eventIngestTranscriptLocator,
	record EventIngestRecord,
) (string, bool) {
	if record.SessionID == "" || record.Detail == "" {
		return "", false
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
		return "", false
	}
	path := mainPath
	if meta.AgentID != "" {
		path = filepath.Join(
			strings.TrimSuffix(mainPath, ".jsonl"), "subagents", "agent-"+meta.AgentID+".jsonl",
		)
	}
	toolName, body, ok := splitDetailTool(record.Detail)
	if !ok {
		return "", false
	}
	if len([]rune(body)) >= attnlog.DetailLimit {
		// A cut detail cannot be shown equal to the full input.
		return "", false
	}
	blocks, ok := pendingToolUseBlocks(path)
	if !ok {
		return "", false
	}
	matches := make([]string, 0, 1)
	for _, block := range blocks {
		if block.name != toolName || block.id == "" {
			continue
		}
		subject, ok := toolInputSubject(block.input)
		if !ok {
			continue
		}
		if body != attnlog.ScrubDetail(subject) {
			continue
		}
		matches = append(matches, block.id)
	}
	if len(matches) != 1 {
		return "", false
	}
	return matches[0], true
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

// pendingToolUseBlocks returns every assistant tool_use block in the
// transcript tail that has no tool_result yet, in order.
func pendingToolUseBlocks(path string) ([]transcriptToolUseBlock, bool) {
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
		Message *message `json:"message"`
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
		for _, b := range rec.Message.Content {
			switch b.Type {
			case "tool_use":
				uses = append(uses, transcriptToolUseBlock{
					id:    b.ID,
					name:  b.Name,
					input: b.Input,
				})
			case "tool_result":
				if b.ToolUseID != "" {
					resolved[b.ToolUseID] = true
				}
			}
		}
	})
	out := make([]transcriptToolUseBlock, 0, len(uses))
	for _, use := range uses {
		if !resolved[use.id] {
			out = append(out, use)
		}
	}
	return out, true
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
