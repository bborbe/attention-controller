// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/attnlog"
)

// gateTestStore builds a real in-memory attention store with a controllable
// clock.
func gateTestStore() (AttentionStore, libtime.CurrentDateTime, func()) {
	ctx := context.Background()
	db, err := libboltkv.OpenTemp(ctx)
	Expect(err).NotTo(HaveOccurred())
	clock := libtime.NewCurrentDateTime()
	store := NewAttentionStore(
		db,
		NewItemIDGenerator(),
		alwaysLiveChecker{},
		clock,
		libtime.Duration(15*60*1e9),
	)
	return store, clock, func() { _ = db.Close() }
}

// gateTestProber is a scripted wrapper probe whose session question can be
// swapped as the earlier park ends and the queued prompt registers.
type gateTestProber struct {
	mu       sync.Mutex
	mode     string
	state    WrapperProbeState
	question *WrapperQuestion
	calls    int
}

func (p *gateTestProber) Probe(
	_ context.Context,
	_ string,
) (WrapperProbeState, *WrapperSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	state := p.state
	if state == "" {
		state = WrapperProbeOK
	}
	if state != WrapperProbeOK {
		return state, nil
	}
	session := &WrapperSession{Mode: p.mode}
	if p.question != nil {
		copied := *p.question
		session.Question = &copied
	}
	return state, session
}

func (p *gateTestProber) set(question *WrapperQuestion) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.question = question
}

func (p *gateTestProber) setState(state WrapperProbeState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state = state
}

// gateTestWrapper is the wrapper half the headless permission arm needs.
type gateTestWrapper struct {
	mu       sync.Mutex
	question *WrapperQuestion
	answers  []string
}

func (w *gateTestWrapper) Probe(
	_ context.Context,
	_ string,
) (WrapperProbeState, *WrapperSession) {
	w.mu.Lock()
	defer w.mu.Unlock()
	session := &WrapperSession{Mode: "headless"}
	if w.question != nil {
		copied := *w.question
		session.Question = &copied
	}
	return WrapperProbeOK, session
}

func (w *gateTestWrapper) AnswerViaWrapper(
	_ context.Context,
	_ string,
	decision string,
	expectRequestID *string,
	_ string,
) (DeliveryVerdict, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	expected := ""
	if expectRequestID != nil {
		expected = *expectRequestID
	}
	w.answers = append(w.answers, decision+"|"+expected)
	return DeliveryOK, "answered " + decision + " for request " + expected
}

func (w *gateTestWrapper) AwaitRelease(_ context.Context, _ string, _ string) bool {
	return true
}

func (w *gateTestWrapper) DeliverMessage(
	_ context.Context,
	_ string,
	_ ResumeCwdFunc,
	_ string,
) (DeliveryVerdict, string) {
	return DeliveryOK, "message turn sent"
}

type gateTestContexts struct{}

func (gateTestContexts) AnswerContext(_ context.Context, _ Item) AnswerContext {
	return AnswerContext{Cwd: "/tmp/ws"}
}

// writeGateTranscript writes a transcript file under a temp root and returns a
// locator resolving the session to its main path (the agent path is derived
// from it when agentID is set).
func writeGateTranscript(sessionID, agentID string, lines ...string) *fixedTranscriptLocator {
	root := GinkgoT().TempDir()
	mainPath := filepath.Join(root, "project", sessionID+".jsonl")
	path := mainPath
	if agentID != "" {
		path = filepath.Join(
			root, "project", sessionID, "subagents", "agent-"+agentID+".jsonl",
		)
	}
	Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
	Expect(os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)).To(Succeed())
	if agentID != "" {
		Expect(os.WriteFile(mainPath, nil, 0o600)).To(Succeed())
	}
	return &fixedTranscriptLocator{path: mainPath}
}

type fixedTranscriptLocator struct{ path string }

func (l *fixedTranscriptLocator) Path(_ string) string { return l.path }

func toolUseLine(id, name, input string) string {
	return `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` +
		id + `","name":"` + name + `","input":` + input + `}]}}`
}

// toolUseLineAt is toolUseLine with the assistant record's own timestamp — the
// field the completed-call join reads.
func toolUseLineAt(id, name, input string, at time.Time) string {
	return `{"type":"assistant","timestamp":"` + at.UTC().Format(time.RFC3339Nano) +
		`","message":{"content":[{"type":"tool_use","id":"` +
		id + `","name":"` + name + `","input":` + input + `}]}}`
}

func toolResultLine(id string) string {
	return `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` +
		id + `"}]}}`
}

// gateEvent builds an open permission event whose ask is old enough to skip
// the creation-time bind retry, while still inside the item's expiry.
func gateEvent(sessionID, itemID, detail string, raw string) EventIngestRecord {
	ts := float64(time.Now().Add(-60 * time.Second).Unix())
	return EventIngestRecord{
		ItemID:    itemID,
		SessionID: sessionID,
		Kind:      "permission",
		TS:        &ts,
		Open:      true,
		Detail:    detail,
		Raw:       []byte(raw),
	}
}

var _ = Describe("GateWaiting and board answerability", func() {
	headlessUnbound := func() Item {
		return Item{
			ItemID:          "i1",
			AnswerMechanism: PermissionAnswerMechanism,
			State:           OpenState,
			WorkerMode:      HeadlessWorkerMode,
			QuestionID:      "tu-1",
			Payload:         "Bash: ls",
		}
	}

	It("holds an unbound headless permission card", func() {
		item := headlessUnbound()
		Expect(item.GateWaiting()).To(BeTrue())
		Expect(item.AnswerDeliverableByBoard(false)).To(BeFalse())
		Expect(
			item.GateHoldReason(),
		).To(ContainSubstring("waiting behind another permission prompt"))
	})

	It("is not waiting once a request id is bound", func() {
		item := headlessUnbound()
		item.RequestID = "req-1"
		Expect(item.GateWaiting()).To(BeFalse())
		Expect(item.AnswerDeliverableByBoard(false)).To(BeTrue())
		Expect(item.GateHoldReason()).To(BeEmpty())
	})

	It("does not hold a legacy card", func() {
		item := headlessUnbound()
		item.WorkerMode = ""
		Expect(item.GateWaiting()).To(BeFalse())
		Expect(item.AnswerDeliverableByBoard(false)).To(BeTrue())
	})

	It("does not hold an interactive card with a live claim", func() {
		item := headlessUnbound()
		item.WorkerMode = InteractiveWorkerMode
		Expect(item.GateWaiting()).To(BeFalse())
		Expect(item.AnswerDeliverableByBoard(true)).To(BeTrue())
	})

	It("does not offer a held card even while a claim is live", func() {
		item := headlessUnbound()
		Expect(item.GateWaiting()).To(BeTrue())
		Expect(item.AnswerDeliverableByBoard(true)).To(BeFalse())
	})
})

var _ = Describe("gateCommandMatches", func() {
	It("accepts the Python hook's json.dumps rendering of the input", func() {
		Expect(gateCommandMatches(
			`Skill: {"skill": "playwright-cli"}`,
			json.RawMessage(`{"skill":"playwright-cli"}`),
		)).To(BeTrue())
	})

	It("still accepts the Go hook's compact JSON rendering", func() {
		Expect(gateCommandMatches(
			`Skill: {"skill":"playwright-cli"}`,
			json.RawMessage(`{"skill":"playwright-cli"}`),
		)).To(BeTrue())
	})

	It("refuses a truncated Python json.dumps rendering shared by two calls", func() {
		prefix := strings.Repeat("p", 150)
		first := `{"skill":"x","args":"` + prefix + `-first"}`
		second := `{"skill":"x","args":"` + prefix + `-second"}`
		cut, ok := pythonHookJSON(json.RawMessage(first))
		Expect(ok).To(BeTrue())
		Expect(len([]rune(cut))).To(Equal(pythonHookFallbackLimit))
		Expect(gateCommandMatches("Skill: "+cut, json.RawMessage(first))).To(BeFalse())
		Expect(gateCommandMatches("Skill: "+cut, json.RawMessage(second))).To(BeFalse())
	})
})

var _ = Describe("gateHeldCardMatches", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	It("proves a Python-format detail by the event id", func() {
		raw := `Skill: {"skill": "playwright-cli"}`
		item := Item{
			DedupKey:   DedupKey(attnlog.EventItemID(sessionID, "permission", raw)),
			ProducerID: ProducerID(sessionID),
			Payload:    Payload("other payload"),
		}
		question := &WrapperQuestion{
			ToolName: "Skill",
			Input:    json.RawMessage(`{"skill":"playwright-cli"}`),
		}
		Expect(gateHeldCardMatches(item, question)).To(BeTrue())
	})

	It("refuses a cut Python fallback detail", func() {
		long := `{"x":"` + strings.Repeat("a", 200) + `"}`
		cut, ok := pythonHookJSON(json.RawMessage(long))
		Expect(ok).To(BeTrue())
		raw := "Custom: " + cut
		item := Item{
			DedupKey:   DedupKey(attnlog.EventItemID(sessionID, "permission", raw)),
			ProducerID: ProducerID(sessionID),
			Payload:    Payload("other payload"),
		}
		question := &WrapperQuestion{
			ToolName: "Custom",
			Input:    json.RawMessage(long),
		}
		Expect(gateHeldCardMatches(item, question)).To(BeFalse())
	})
})

var _ = Describe("gateParkMatches with long Python-fallback details", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	longInput := func(suffix string) string {
		return `{"skill":"x","args":"` + strings.Repeat("p", 150) + `-` + suffix + `"}`
	}

	It("does not bind a park for either of two calls sharing the first 120 characters", func() {
		first := longInput("first")
		cut, ok := pythonHookJSON(json.RawMessage(first))
		Expect(ok).To(BeTrue())
		detail := "Skill: " + cut
		record := EventIngestRecord{
			ItemID:    attnlog.EventItemID(sessionID, "permission", detail),
			SessionID: sessionID,
			Kind:      "permission",
			Open:      true,
			Detail:    detail,
		}
		for _, input := range []string{first, longInput("second")} {
			question := &WrapperQuestion{
				Kind:     "permission",
				ToolName: "Skill",
				Input:    json.RawMessage(input),
			}
			Expect(gateCommandMatches(record.Detail, question.Input)).To(BeFalse())
			Expect(gateParkMatches(record, question)).To(BeFalse())
		}
	})

	It("still binds a short Python-fallback detail", func() {
		detail := `Skill: {"skill": "playwright-cli"}`
		record := EventIngestRecord{
			ItemID:    attnlog.EventItemID(sessionID, "permission", detail),
			SessionID: sessionID,
			Kind:      "permission",
			Open:      true,
			Detail:    detail,
		}
		question := &WrapperQuestion{
			Kind:     "permission",
			ToolName: "Skill",
			Input:    json.RawMessage(`{"skill":"playwright-cli"}`),
		}
		Expect(gateParkMatches(record, question)).To(BeTrue())
	})
})

var _ = Describe("gateFullInputMatches", func() {
	question := func(toolName, input string) *WrapperQuestion {
		return &WrapperQuestion{
			ToolName: toolName,
			Input:    json.RawMessage(input),
		}
	}

	It("accepts the full input value equal to the stored detail", func() {
		Expect(gateFullInputMatches(
			"Bash: ls -la", question("Bash", `{"command":"ls -la","description":"list"}`),
		)).To(BeTrue())
	})

	It("accepts the Python hook's json.dumps rendering of the input", func() {
		Expect(gateFullInputMatches(
			`Skill: {"skill": "playwright-cli"}`,
			question("Skill", `{"skill":"playwright-cli"}`),
		)).To(BeTrue())
	})

	It("refuses a cut Python fallback detail", func() {
		long := `{"x":"` + strings.Repeat("a", 200) + `"}`
		cut, ok := pythonHookJSON(json.RawMessage(long))
		Expect(ok).To(BeTrue())
		Expect(gateFullInputMatches("Custom: "+cut, question("Custom", long))).To(BeFalse())
	})

	It("refuses a mismatched input", func() {
		Expect(gateFullInputMatches(
			"Bash: ls -la", question("Bash", `{"command":"ls -l"}`),
		)).To(BeFalse())
	})

	It("refuses a mismatched tool name", func() {
		Expect(gateFullInputMatches(
			"Bash: ls -la", question("Read", `{"command":"ls -la"}`),
		)).To(BeFalse())
	})

	It("refuses a detail that may have been cut", func() {
		long := "Bash: " + strings.Repeat("x", eventIngestPayloadLimit)
		Expect(gateFullInputMatches(
			long,
			question("Bash", `{"command":"`+strings.Repeat("x", eventIngestPayloadLimit)+`"}`),
		)).To(BeFalse())
	})

	It("refuses a scrubbed detail whose full equality cannot be shown", func() {
		Expect(gateFullInputMatches(
			"Bash: curl -H 'Authorization: [REDACTED]'",
			question("Bash", `{"command":"curl -H 'Authorization: Bearer secret'"}`),
		)).To(BeFalse())
	})

	It("refuses an input with no full-value subject", func() {
		Expect(gateFullInputMatches(
			"Bash: something", question("Bash", `{"timeout":1000}`),
		)).To(BeFalse())
	})

	It("matches the hook's url, path, pattern, query and prompt keys", func() {
		Expect(gateFullInputMatches(
			"WebFetch: https://example.test/page",
			question("WebFetch", `{"url":"https://example.test/page"}`),
		)).To(BeTrue())
		Expect(gateFullInputMatches(
			"Read: /tmp/example.txt",
			question("Read", `{"path":"/tmp/example.txt"}`),
		)).To(BeTrue())
		Expect(gateFullInputMatches(
			"Grep: needle",
			question("Grep", `{"pattern":"needle"}`),
		)).To(BeTrue())
		Expect(gateFullInputMatches(
			"Search: lookup",
			question("Search", `{"query":"lookup"}`),
		)).To(BeTrue())
		Expect(gateFullInputMatches(
			"Task: explain this",
			question("Task", `{"prompt":"explain this"}`),
		)).To(BeTrue())
	})

	It("uses the hook's key order when several keys are present", func() {
		// path precedes url and pattern; description and prompt come last.
		Expect(gateFullInputMatches(
			"Read: /tmp/example.txt",
			question("Read", `{"path":"/tmp/example.txt","url":"https://example.test"}`),
		)).To(BeTrue())
		Expect(gateFullInputMatches(
			"Read: https://example.test",
			question("Read", `{"path":"/tmp/example.txt","url":"https://example.test"}`),
		)).To(BeFalse())
		Expect(gateFullInputMatches(
			"Bash: list files",
			question("Bash", `{"description":"list files","prompt":"do it"}`),
		)).To(BeTrue())
	})

	It("matches the hook's compact JSON fallback for custom input", func() {
		Expect(gateFullInputMatches(
			`Custom: {"a":1,"b":2}`,
			question("Custom", `{"b":2,"a":1}`),
		)).To(BeTrue())
	})
})

var _ = Describe("toolInputSubject", func() {
	It("renders the hook's keys in its order", func() {
		cases := []struct {
			input string
			want  string
		}{
			{`{"command":"ls","file_path":"/a","path":"/b"}`, "ls"},
			{`{"file_path":"/a","path":"/b","url":"https://x"}`, "/a"},
			{`{"path":"/b","url":"https://x","pattern":"p"}`, "/b"},
			{`{"url":"https://x","pattern":"p","query":"q"}`, "https://x"},
			{`{"pattern":"p","query":"q","description":"d"}`, "p"},
			{`{"query":"q","description":"d","prompt":"pr"}`, "q"},
			{`{"description":"d","prompt":"pr"}`, "d"},
			{`{"prompt":"pr"}`, "pr"},
			{`{"b":2,"a":1}`, `{"a":1,"b":2}`},
		}
		for _, c := range cases {
			subject, ok := toolInputSubject(json.RawMessage(c.input))
			Expect(ok).To(BeTrue(), c.input)
			Expect(subject).To(Equal(c.want), c.input)
		}
	})

	It("refuses empty or unparseable input", func() {
		_, ok := toolInputSubject(nil)
		Expect(ok).To(BeFalse())
		_, ok = toolInputSubject(json.RawMessage(`not-json`))
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("toolInputSubjects", func() {
	It("includes the Python hook's json.dumps fallback rendering", func() {
		subjects := toolInputSubjects(json.RawMessage(`{"skill":"playwright-cli"}`))
		Expect(subjects).To(ContainElement(`{"skill":"playwright-cli"}`))
		Expect(subjects).To(ContainElement(`{"skill": "playwright-cli"}`))
	})

	It("adds no fallback rendering when a hook priority key gives a value", func() {
		Expect(toolInputSubjects(json.RawMessage(`{"command":"ls -la","description":"list"}`))).
			To(Equal([]string{"ls -la"}))
		Expect(toolInputSubjects(json.RawMessage(`{"description":"d","prompt":"pr"}`))).
			To(Equal([]string{"d"}))
		Expect(toolInputSubjects(json.RawMessage(`{"path":"/b"}`))).
			To(Equal([]string{"/b", `{"path": "/b"}`}))
	})

	It("keeps the input's key order in the Python rendering", func() {
		rendered, ok := pythonHookJSON(json.RawMessage(`{"b":2,"a":1}`))
		Expect(ok).To(BeTrue())
		Expect(rendered).To(Equal(`{"b": 2, "a": 1}`))
	})

	It("escapes non-ASCII runes the way Python's ensure_ascii does", func() {
		rendered, ok := pythonHookJSON(json.RawMessage(`{"x":"ä"}`))
		Expect(ok).To(BeTrue())
		Expect(rendered).To(Equal(`{"x": "\u00e4"}`))
	})

	It("cuts the Python rendering at 120 characters", func() {
		long := strings.Repeat("a", 200)
		rendered, ok := pythonHookJSON(json.RawMessage(`{"x":"` + long + `"}`))
		Expect(ok).To(BeTrue())
		Expect(len([]rune(rendered))).To(Equal(pythonHookFallbackLimit))
		Expect(rendered).To(HavePrefix(`{"x": "`))
	})

	It("does not add a Python rendering that was cut at 120 characters", func() {
		long := `{"x":"` + strings.Repeat("a", 200) + `"}`
		cut, ok := pythonHookJSON(json.RawMessage(long))
		Expect(ok).To(BeTrue())
		subjects := toolInputSubjects(json.RawMessage(long))
		Expect(subjects).NotTo(ContainElement(cut))
		Expect(subjects).To(ContainElement(`{"x":"` + strings.Repeat("a", 200) + `"}`))
	})

	It("renders numbers the way Python's json.dumps does", func() {
		cases := []struct {
			input string
			want  string
		}{
			{`{"n":1000000.0}`, `{"n": 1000000.0}`},
			{`{"n":1.5}`, `{"n": 1.5}`},
			{`{"n":1e16}`, `{"n": 1e+16}`},
			{`{"n":1e-5}`, `{"n": 1e-05}`},
			{`{"n":0.0001}`, `{"n": 0.0001}`},
			{`{"n":-0}`, `{"n": 0}`},
			{`{"n":-0.0}`, `{"n": -0.0}`},
			{`{"n":0.0}`, `{"n": 0.0}`},
		}
		for _, c := range cases {
			rendered, ok := pythonHookJSON(json.RawMessage(c.input))
			Expect(ok).To(BeTrue(), c.input)
			Expect(rendered).To(Equal(c.want), c.input)
		}
	})

	It("renders nested values, booleans, null, escapes and duplicate keys like Python", func() {
		cases := []struct {
			input string
			want  string
		}{
			{`{"a":{"b":[1,2,{"c":true}]}}`, `{"a": {"b": [1, 2, {"c": true}]}}`},
			{`{"a":true,"b":false,"c":null}`, `{"a": true, "b": false, "c": null}`},
			{`{"x":"\u0001\u007f"}`, `{"x": "\u0001\u007f"}`},
			{`{"x":"😀"}`, `{"x": "\ud83d\ude00"}`},
			{`{"a":1,"a":2}`, `{"a": 2}`},
		}
		for _, c := range cases {
			rendered, ok := pythonHookJSON(json.RawMessage(c.input))
			Expect(ok).To(BeTrue(), c.input)
			Expect(rendered).To(Equal(c.want), c.input)
		}
	})
})

var _ = Describe("toolUseFromTranscript", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	record := func(detail, raw string) EventIngestRecord {
		rec := gateEvent(sessionID, "iid-1", detail, raw)
		return rec
	}

	It("returns the unique pending tool_use id whose input matches the detail", func() {
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-1", "Bash", `{"command":"ls -la"}`),
		)
		id, _, ok := toolUseFromTranscript(locator, record("Bash: ls -la", `{}`))
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-1"))
	})

	It("matches a Skill detail written by the Python hook's json.dumps fallback", func() {
		// Measured 2026-12-27/28 SC5 reading (v0.185.2 window): 4 empty-question_id
		// cards, payload `Skill: {"skill": "playwright-cli"}` — the Python hook's
		// `tool_detail()` renders the JSON fallback with json.dumps(ti)[:120] (a
		// space after the colon), while the transcript input is compact JSON.
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-skill", "Skill", `{"skill":"playwright-cli"}`),
		)
		id, _, ok := toolUseFromTranscript(
			locator, record(`Skill: {"skill": "playwright-cli"}`, `{}`),
		)
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-skill"))
	})

	It("still matches a Skill detail written by the Go hook's compact JSON fallback", func() {
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-skill", "Skill", `{"skill":"playwright-cli"}`),
		)
		id, _, ok := toolUseFromTranscript(
			locator, record(`Skill: {"skill":"playwright-cli"}`, `{}`),
		)
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-skill"))
	})

	It("proves the full detail by the Python hook's event id", func() {
		detail := `Skill: {"skill": "playwright-cli"}`
		rec := record(detail, `{}`)
		rec.ItemID = attnlog.EventItemID(sessionID, "permission", detail)
		full, ok := fullDetailFromInput(
			rec, "Skill", json.RawMessage(`{"skill":"playwright-cli"}`),
		)
		Expect(ok).To(BeTrue())
		Expect(full).To(Equal(detail))
	})

	It("leaves a Python-fallback detail cut at 120 characters without an id", func() {
		long := `{"x":"` + strings.Repeat("a", 200) + `"}`
		full, ok := pythonHookJSON(json.RawMessage(long))
		Expect(ok).To(BeTrue())
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-long", "Custom", long),
		)
		id, _, ok := toolUseFromTranscript(locator, record("Custom: "+full, `{}`))
		Expect(ok).To(BeFalse())
		Expect(id).To(BeEmpty())
	})

	It("ignores a resolved call and returns the pending one", func() {
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-old", "Bash", `{"command":"ls -la"}`),
			toolResultLine("tu-old"),
			toolUseLine("tu-new", "Bash", `{"command":"ls -la"}`),
		)
		id, _, ok := toolUseFromTranscript(locator, record("Bash: ls -la", `{}`))
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-new"))
	})

	It("returns a completed call's id when its record timestamp is at the ask", func() {
		// Measured 2026-12-24 (24 h SC5 reading, v0.176.0 window): the ingest can
		// consume the open line 15–30 s after the ask, by which time the gate has
		// been answered and the tool has run — the call's block already carries a
		// tool_result. Card 90d61f9f: ask 23:41:39.93Z, its matching subagent block
		// stamped 23:41:39.677Z (0.25 s before the ask).
		ask := time.Date(2026, 12, 23, 23, 41, 39, 930000000, time.UTC)
		ts := float64(ask.Unix())
		rec := EventIngestRecord{
			ItemID: "iid-1", SessionID: sessionID, Kind: "permission", TS: &ts, Open: true,
			Detail: "Bash: ls -la", Raw: []byte(`{}`),
		}
		locator := writeGateTranscript(
			sessionID,
			"",
			toolUseLineAt(
				"tu-done",
				"Bash",
				`{"command":"ls -la"}`,
				ask.Add(-250*time.Millisecond),
			),
			toolResultLine("tu-done"),
		)
		id, _, ok := toolUseFromTranscript(locator, rec)
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-done"))
	})

	It("takes the completed call at the ask over an older one with the same command", func() {
		ask := time.Date(2026, 12, 23, 23, 41, 39, 930000000, time.UTC)
		ts := float64(ask.Unix())
		rec := EventIngestRecord{
			ItemID: "iid-1", SessionID: sessionID, Kind: "permission", TS: &ts, Open: true,
			Detail: "Bash: ls -la", Raw: []byte(`{}`),
		}
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLineAt("tu-old", "Bash", `{"command":"ls -la"}`, ask.Add(-15*time.Minute)),
			toolResultLine("tu-old"),
			toolUseLineAt("tu-new", "Bash", `{"command":"ls -la"}`, ask.Add(-250*time.Millisecond)),
			toolResultLine("tu-new"),
		)
		id, _, ok := toolUseFromTranscript(locator, rec)
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-new"))
	})

	It("ignores a completed call whose record timestamp predates the ask window", func() {
		ask := time.Date(2026, 12, 23, 23, 41, 39, 930000000, time.UTC)
		ts := float64(ask.Unix())
		rec := EventIngestRecord{
			ItemID: "iid-1", SessionID: sessionID, Kind: "permission", TS: &ts, Open: true,
			Detail: "Bash: ls -la", Raw: []byte(`{}`),
		}
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLineAt("tu-old", "Bash", `{"command":"ls -la"}`, ask.Add(-15*time.Minute)),
			toolResultLine("tu-old"),
		)
		_, _, ok := toolUseFromTranscript(locator, rec)
		Expect(ok).To(BeFalse())
	})

	It("ignores a completed call whose record timestamp is after the ask window", func() {
		ask := time.Date(2026, 12, 23, 23, 41, 39, 930000000, time.UTC)
		ts := float64(ask.Unix())
		rec := EventIngestRecord{
			ItemID: "iid-1", SessionID: sessionID, Kind: "permission", TS: &ts, Open: true,
			Detail: "Bash: ls -la", Raw: []byte(`{}`),
		}
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLineAt("tu-later", "Bash", `{"command":"ls -la"}`, ask.Add(52*time.Second)),
			toolResultLine("tu-later"),
		)
		_, _, ok := toolUseFromTranscript(locator, rec)
		Expect(ok).To(BeFalse())
	})

	It("returns nothing when two identical commands are pending at once", func() {
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-1", "Bash", `{"command":"ls -la"}`),
			toolUseLine("tu-2", "Bash", `{"command":"ls -la"}`),
		)
		_, _, ok := toolUseFromTranscript(locator, record("Bash: ls -la", `{}`))
		Expect(ok).To(BeFalse())
	})

	It("may match an old pending call with the same command (its id binds nothing)", func() {
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-old", "Bash", `{"command":"ls -la"}`),
		)
		id, _, ok := toolUseFromTranscript(locator, record("Bash: ls -la", `{}`))
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-old"))
	})

	It("returns nothing when no pending call matches", func() {
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-1", "Bash", `{"command":"other"}`),
		)
		_, _, ok := toolUseFromTranscript(locator, record("Bash: ls -la", `{}`))
		Expect(ok).To(BeFalse())
	})

	It("reads the subagent transcript named by agent_id", func() {
		const agentID = "agent-a1b2c3d4e5"
		locator := writeGateTranscript(
			sessionID, agentID,
			toolUseLine("tu-sub", "Bash", `{"command":"ls -la"}`),
		)
		raw := `{"transcript":"` + locator.path + `","agent_id":"` + agentID + `"}`
		id, _, ok := toolUseFromTranscript(locator, record("Bash: ls -la", raw))
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-sub"))
	})

	It("refuses a cut detail", func() {
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-1", "Bash", `{"command":"ls -la"}`),
		)
		_, _, ok := toolUseFromTranscript(
			locator,
			record("Bash: "+strings.Repeat("x", 4000), `{}`),
		)
		Expect(ok).To(BeFalse())
	})

	It("matches a url detail and a custom-input JSON detail", func() {
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-url", "WebFetch", `{"url":"https://example.test/page"}`),
			toolUseLine("tu-custom", "Custom", `{"b":2,"a":1}`),
		)
		id, _, ok := toolUseFromTranscript(
			locator, record("WebFetch: https://example.test/page", `{}`),
		)
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-url"))
		id, _, ok = toolUseFromTranscript(
			locator, record(`Custom: {"a":1,"b":2}`, `{}`),
		)
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("tu-custom"))
	})
})

var _ = Describe("held permission cards", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		itemID    = "dedup-1"
		detail    = "Bash: ls -la"
	)

	It("holds an unbound headless permission card and refuses its answer", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-1", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		item := items[0]
		Expect(item.GateWaiting()).To(BeTrue())
		Expect(item.GateHeld).To(BeTrue())
		Expect(item.RequestID).To(BeEmpty())
		Expect(item.QuestionID).To(Equal("tu-1"))
		Expect(item.AnswerDeliverableByBoard(false)).To(BeFalse())
		Expect(
			item.GateHoldReason(),
		).To(ContainSubstring("waiting behind another permission prompt"))

		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(errors.Is(err, ErrGateHeld)).To(BeTrue(),
			"a held card's answer must be refused by the endpoint, not only hidden")

		_, err = store.Answer(
			ctx, item.ItemID, "telegram", "manager-1", DenyDecision, nil, nil, nil,
		)
		Expect(errors.Is(err, ErrGateHeld)).To(BeTrue(),
			"an arm answer naming its own session must also be refused on a held card")
	})

	It("binds the card on the exact tool_use_id and full input, then accepts the answer", func() {
		store, clock, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-1", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())
		items, _ := store.ReadBoard(ctx)
		item := items[0]

		prober.set(&WrapperQuestion{
			RequestID:   "req-queued",
			Kind:        "permission",
			ToolName:    "Bash",
			ToolUseID:   "tu-1",
			Input:       json.RawMessage(`{"command":"ls -la"}`),
			RequestedAt: time.Now(),
		})
		job := &gateBindJob{store: store, prober: prober, clock: clock}
		job.cycle(ctx)

		bound, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.RequestID).To(Equal("req-queued"))
		Expect(bound.GateHeld).To(BeFalse())
		Expect(bound.GateWaiting()).To(BeFalse())
		Expect(bound.AnswerDeliverableByBoard(false)).To(BeTrue())

		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).NotTo(HaveOccurred())
	})

	It("does not bind on a mismatched tool_use_id", func() {
		store, clock, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-old", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())
		items, _ := store.ReadBoard(ctx)
		item := items[0]

		// An old call with the same command matched the transcript; the queued
		// prompt's park carries a different id, so it never binds this card.
		prober.set(&WrapperQuestion{
			RequestID:   "req-queued",
			Kind:        "permission",
			ToolName:    "Bash",
			ToolUseID:   "tu-new",
			Input:       json.RawMessage(`{"command":"ls -la"}`),
			RequestedAt: time.Now(),
		})
		job := &gateBindJob{store: store, prober: prober, clock: clock}
		job.cycle(ctx)

		bound, _ := store.Get(ctx, item.ItemID)
		Expect(bound.RequestID).To(BeEmpty())
		Expect(bound.GateWaiting()).To(BeTrue())
	})

	It("does not bind on a matching tool_use_id with a mismatched input", func() {
		store, clock, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-1", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())
		items, _ := store.ReadBoard(ctx)
		item := items[0]

		prober.set(&WrapperQuestion{
			RequestID:   "req-queued",
			Kind:        "permission",
			ToolName:    "Bash",
			ToolUseID:   "tu-1",
			Input:       json.RawMessage(`{"command":"rm -rf /tmp/other"}`),
			RequestedAt: time.Now(),
		})
		job := &gateBindJob{store: store, prober: prober, clock: clock}
		job.cycle(ctx)

		bound, _ := store.Get(ctx, item.ItemID)
		Expect(bound.RequestID).To(BeEmpty())
		Expect(bound.GateWaiting()).To(BeTrue())
	})

	It("binds an expired held card whose park registered inside the last poll interval", func() {
		store, clock, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-1", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())
		items, _ := store.ReadBoard(ctx)
		item := items[0]

		// The park registered after the previous poll, right at the card's bound.
		prober.set(&WrapperQuestion{
			RequestID:   "req-late",
			Kind:        "permission",
			ToolName:    "Bash",
			ToolUseID:   "tu-1",
			Input:       json.RawMessage(`{"command":"ls -la"}`),
			RequestedAt: time.Now(),
		})
		clock.SetNow(item.ExpiresAt.Add(libtime.Duration(time.Second)))
		job := &gateBindJob{store: store, prober: prober, clock: clock}
		job.cycle(ctx)

		bound, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.RequestID).To(Equal("req-late"))
		Expect(bound.State).To(Equal(OpenState))
		Expect(bound.CloseReason).To(BeEmpty())
	})

	It("keeps an expired held card when the wrapper probe could not run", func() {
		store, clock, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-1", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())
		items, _ := store.ReadBoard(ctx)
		item := items[0]

		prober.setState(WrapperProbeUnreachable)
		clock.SetNow(item.ExpiresAt.Add(libtime.Duration(time.Second)))
		job := &gateBindJob{store: store, prober: prober, clock: clock}
		job.cycle(ctx)

		kept, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(kept.State).To(Equal(OpenState))
		Expect(kept.CloseReason).To(BeEmpty())
		Expect(kept.GateWaiting()).To(BeTrue())
	})

	It("keeps an expired held card when the bind write fails", func() {
		store, clock, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-1", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())
		items, _ := store.ReadBoard(ctx)
		item := items[0]

		prober.set(&WrapperQuestion{
			RequestID:   "req-queued",
			Kind:        "permission",
			ToolName:    "Bash",
			ToolUseID:   "tu-1",
			Input:       json.RawMessage(`{"command":"ls -la"}`),
			RequestedAt: time.Now(),
		})
		clock.SetNow(item.ExpiresAt.Add(libtime.Duration(time.Second)))
		job := &gateBindJob{
			store: &failingBindGateStore{
				GateBindStore: store,
				bindErr:       errors.New("write failed"),
			},
			prober: prober,
			clock:  clock,
		}
		job.cycle(ctx)

		kept, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(kept.State).To(Equal(OpenState))
		Expect(kept.CloseReason).To(BeEmpty())
		Expect(kept.GateWaiting()).To(BeTrue())
	})

	It("closes a held card with a reason when its park never appears within the bound", func() {
		store, clock, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-1", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())
		items, _ := store.ReadBoard(ctx)
		item := items[0]

		clock.SetNow(item.ExpiresAt.Add(libtime.Duration(time.Second)))
		job := &gateBindJob{store: store, prober: prober, clock: clock}
		job.cycle(ctx)

		closed, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(closed.State).To(Equal(ClosedState))
		Expect(closed.CloseReason).To(Equal(GateNeverRegisteredCloseReason))
	})

	It("closes a held card with a reason when its prompt ends", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "tu-1", true
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, detail, `{}`))).To(Succeed())
		items, _ := store.ReadBoard(ctx)
		item := items[0]

		Expect(sink.Close(ctx, EventIngestRecord{ItemID: itemID})).To(Succeed())
		closed, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(closed.State).To(Equal(ClosedState))
		Expect(closed.CloseReason).To(Equal(GateEndedCloseReason))
	})
})

// gateTestRecordReader serves one scripted session record.
type gateTestRecordReader struct {
	record SessionRecord
	found  bool
}

func (r *gateTestRecordReader) Get(
	_ context.Context,
	_ string,
) (SessionRecord, bool, error) {
	return r.record, r.found, nil
}

var _ = Describe("tab permission cards keep the session-record join", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		itemID    = "dedup-tab"
	)

	It("does not take the transcript tool_use_id over the tab record's question id", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "interactive"}
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-transcript", "Bash", `{"command":"ls -la"}`),
		)
		reader := &gateTestRecordReader{
			found: true,
			record: SessionRecord{
				SessionID:   sessionID,
				SessionType: TabSessionRecordSessionType,
				Question: &SessionRecordQuestion{
					ID:   itemID,
					Kind: PermissionSessionRecordQuestionKind,
				},
			},
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(prober),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, "Bash: ls -la", `{}`))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		item := items[0]
		Expect(item.QuestionID).To(Equal(itemID))
		Expect(item.GateHeld).To(BeFalse())
	})

	It("leaves an unmatched tab card with no transcript id", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "interactive"}
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-transcript", "Bash", `{"command":"ls -la"}`),
		)
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(prober),
			WithEventIngestTranscriptLocator(locator),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, "Bash: ls -la", `{}`))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(BeEmpty())
	})
})

// switchingRecordReader serves a scripted session record a spec can swap between
// cards, as the record writer moves on to the next question.
type switchingRecordReader struct {
	mu     sync.Mutex
	record SessionRecord
}

func (r *switchingRecordReader) Get(
	_ context.Context,
	_ string,
) (SessionRecord, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.record, true, nil
}

func (r *switchingRecordReader) set(record SessionRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.record = record
}

// gateEventAt builds an open permission event asked at an exact whole second.
func gateEventAt(
	sessionID, itemID, detail string,
	ask time.Time,
) EventIngestRecord {
	ts := float64(ask.Unix())
	return EventIngestRecord{
		ItemID:    itemID,
		SessionID: sessionID,
		Kind:      "permission",
		TS:        &ts,
		Open:      true,
		Detail:    detail,
		Raw:       []byte(`{}`),
	}
}

var _ = Describe("headless evidence when the wrapper probe failed", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		itemID    = "dedup-headless-probe-failed"
	)

	It("resolves the transcript id from a headless record when the probe failed", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{state: WrapperProbeUnreachable}
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-headless", "Bash", `{"command":"ls -la"}`),
		)
		reader := &gateTestRecordReader{
			found: true,
			record: SessionRecord{
				SessionID:   sessionID,
				SessionType: HeadlessSessionRecordSessionType,
			},
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(prober),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, "Bash: ls -la", `{}`))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(Equal("tu-headless"))
	})

	It("does not treat a tab session with a failed probe as headless", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{state: WrapperProbeUnreachable}
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLine("tu-transcript", "Bash", `{"command":"ls -la"}`),
		)
		reader := &gateTestRecordReader{
			found: true,
			record: SessionRecord{
				SessionID:   sessionID,
				SessionType: TabSessionRecordSessionType,
				Question: &SessionRecordQuestion{
					ID:   itemID,
					Kind: PermissionSessionRecordQuestionKind,
				},
			},
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(prober),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, itemID, "Bash: ls -la", `{}`))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(Equal(itemID))
		Expect(items[0].GateHeld).To(BeFalse())
	})
})

var _ = Describe("session-record tie-break for an ambiguous transcript match", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		detail    = "Edit: /tmp/lock-switch-go.sh"
	)

	editBlockAt := func(id string, at time.Time) []string {
		return []string{
			toolUseLineAt(id, "Edit", `{"file_path":"/tmp/lock-switch-go.sh"}`, at),
			toolResultLine(id),
		}
	}

	headlessQuestion := func(id string, openedAt time.Time) SessionRecord {
		opened := libtime.DateTime(openedAt)
		return SessionRecord{
			SessionID:   sessionID,
			SessionType: HeadlessSessionRecordSessionType,
			Question: &SessionRecordQuestion{
				ID:       id,
				Kind:     PermissionSessionRecordQuestionKind,
				OpenedAt: &opened,
			},
		}
	}

	// otherPark is a wrapper park for a different tool, so the probe sees an
	// open park without binding this event — it blocks the transcript-settled
	// skip so the tie-break is exercised.
	otherPark := &WrapperQuestion{
		RequestID: "req-other",
		Kind:      "permission",
		ToolName:  "Bash",
		Input:     json.RawMessage(`{"command":"other"}`),
	}

	// ambiguousLines puts an earlier identical resolved block inside the loose
	// ask window (30 s) and one resolved block at this ask.
	ambiguousLines := func(ask time.Time) []string {
		return append(
			editBlockAt("tu-old", ask.Add(-20*time.Second)),
			editBlockAt("tu-a", ask.Add(-300*time.Millisecond))...,
		)
	}

	It("takes the record's open question id when its block was emitted at the ask", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(sessionID, "", ambiguousLines(ask)...)
		reader := &gateTestRecordReader{
			found:  true,
			record: headlessQuestion("tu-a", ask.Add(-time.Second)),
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-tiebreak-open", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(Equal("tu-a"))
	})

	It("takes the record's closed question id when its block was emitted at the ask", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(sessionID, "", ambiguousLines(ask)...)
		reader := &gateTestRecordReader{
			found: true,
			record: SessionRecord{
				SessionID:   sessionID,
				SessionType: HeadlessSessionRecordSessionType,
				Closed:      &SessionRecordClosed{QuestionID: "tu-a", By: "answer"},
			},
		}
		prober := &gateTestProber{mode: "headless", question: otherPark}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(prober),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-tiebreak-closed", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(Equal("tu-a"))
	})

	It("refuses a record id whose matching block was emitted at an earlier ask", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		lines := append(
			editBlockAt("tu-old", ask.Add(-20*time.Second)),
			editBlockAt("tu-older", ask.Add(-25*time.Second))...,
		)
		locator := writeGateTranscript(sessionID, "", lines...)
		reader := &gateTestRecordReader{
			found: true,
			record: SessionRecord{
				SessionID:   sessionID,
				SessionType: HeadlessSessionRecordSessionType,
				Closed:      &SessionRecordClosed{QuestionID: "tu-old", By: "answer"},
			},
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-tiebreak-old", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(BeEmpty())
	})

	It("refuses an open record question whose OpenedAt is outside the ask window", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(sessionID, "", ambiguousLines(ask)...)
		reader := &gateTestRecordReader{
			found:  true,
			record: headlessQuestion("tu-a", ask.Add(-20*time.Second)),
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-tiebreak-window", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(BeEmpty())
	})

	It("leaves the id empty when two parallel twin blocks fit the ask", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		lines := append(
			editBlockAt("tu-a", ask.Add(-300*time.Millisecond)),
			editBlockAt("tu-b", ask.Add(50*time.Millisecond))...,
		)
		locator := writeGateTranscript(sessionID, "", lines...)
		reader := &gateTestRecordReader{
			found:  true,
			record: headlessQuestion("tu-a", ask.Add(-time.Second)),
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-tiebreak-twins", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(BeEmpty())
	})

	It("never swaps the ids of two parallel Edits on one file", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask1 := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		ask2 := ask1.Add(20 * time.Second)
		lines := append(
			append(
				editBlockAt("tu-x", ask1.Add(-20*time.Second)),
				editBlockAt("tu-a", ask1.Add(-300*time.Millisecond))...,
			),
			editBlockAt("tu-c", ask2.Add(-300*time.Millisecond))...,
		)
		locator := writeGateTranscript(sessionID, "", lines...)
		reader := &switchingRecordReader{
			record: headlessQuestion("tu-a", ask1.Add(-time.Second)),
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-par-1", detail, ask1))).To(Succeed())
		reader.set(headlessQuestion("tu-c", ask2.Add(-time.Second)))
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-par-2", detail, ask2))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(2))
		byDedup := map[string]string{}
		for _, item := range items {
			byDedup[item.DedupKey.String()] = item.QuestionID
		}
		Expect(byDedup["dedup-par-1"]).To(Equal("tu-a"))
		Expect(byDedup["dedup-par-2"]).To(Equal("tu-c"))
		Expect(byDedup["dedup-par-1"]).NotTo(Equal(byDedup["dedup-par-2"]))
	})

	It("never gives two cards of one session the same id", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask1 := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		ask2 := ask1.Add(2 * time.Second)
		lines := editBlockAt("tu-a", ask1.Add(-300*time.Millisecond))
		locator := writeGateTranscript(sessionID, "", lines...)
		reader := &switchingRecordReader{
			record: headlessQuestion("tu-a", ask1.Add(-time.Second)),
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-same-1", detail, ask1))).To(Succeed())
		reader.set(headlessQuestion("tu-a", ask2.Add(-time.Second)))
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-same-2", detail, ask2))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(2))
		byDedup := map[string]string{}
		for _, item := range items {
			byDedup[item.DedupKey.String()] = item.QuestionID
		}
		Expect(byDedup["dedup-same-1"]).To(Equal("tu-a"))
		Expect(byDedup["dedup-same-2"]).To(BeEmpty())
	})
})

var _ = Describe("permission cards settled by the transcript", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		detail    = "Edit: /tmp/lock-switch-go.sh"
	)

	answeredTwins := func(ask time.Time) []string {
		return []string{
			toolUseLineAt(
				"tu-a",
				"Edit",
				`{"file_path":"/tmp/lock-switch-go.sh"}`,
				ask.Add(-300*time.Millisecond),
			),
			toolResultLine("tu-a"),
			toolUseLineAt(
				"tu-b",
				"Edit",
				`{"file_path":"/tmp/lock-switch-go.sh"}`,
				ask.Add(50*time.Millisecond),
			),
			toolResultLine("tu-b"),
		}
	}

	headlessRecord := SessionRecord{
		SessionID:   sessionID,
		SessionType: HeadlessSessionRecordSessionType,
	}

	It("does not create a card when both twin blocks are answered", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(sessionID, "", answeredTwins(ask)...)
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-settled-both", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(BeEmpty())
	})

	It("creates a card when one twin block is still open", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		lines := []string{
			toolUseLineAt(
				"tu-a",
				"Edit",
				`{"file_path":"/tmp/lock-switch-go.sh"}`,
				ask.Add(-300*time.Millisecond),
			),
			toolResultLine("tu-a"),
			toolUseLineAt(
				"tu-b",
				"Edit",
				`{"file_path":"/tmp/lock-switch-go.sh"}`,
				ask.Add(50*time.Millisecond),
			),
		}
		locator := writeGateTranscript(sessionID, "", lines...)
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-settled-one", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].QuestionID).To(Equal("tu-b"))
	})

	It("creates a card when the transcript cannot be read", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := &fixedTranscriptLocator{
			path: filepath.Join(GinkgoT().TempDir(), "missing.jsonl"),
		}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-settled-unreadable", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
	})

	It("keeps the card when the record names an open question", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(sessionID, "", answeredTwins(ask)...)
		opened := libtime.DateTime(ask.Add(-time.Second))
		reader := &gateTestRecordReader{
			found: true,
			record: SessionRecord{
				SessionID:   sessionID,
				SessionType: HeadlessSessionRecordSessionType,
				Question: &SessionRecordQuestion{
					ID:       "tu-a",
					Kind:     PermissionSessionRecordQuestionKind,
					OpenedAt: &opened,
				},
			},
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(&gateTestProber{mode: "headless"}),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-settled-open-record", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
	})

	It("keeps the card when the wrapper probe sees a park", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(sessionID, "", answeredTwins(ask)...)
		prober := &gateTestProber{
			mode: "headless",
			question: &WrapperQuestion{
				RequestID: "req-other",
				Kind:      "permission",
				ToolName:  "Bash",
				Input:     json.RawMessage(`{"command":"other"}`),
			},
		}
		sink := NewStoreEventSink(
			store,
			nil,
			WithEventIngestGateProber(prober),
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEventAt(sessionID, "dedup-settled-park", detail, ask))).
			To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
	})
})

var _ = Describe("resolveGateToolUseIDWithRetry", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	record := gateEvent(sessionID, "iid-1", "Bash: ls -la", `{}`)

	It("retries until the transcript lookup finds the id", func() {
		calls := 0
		sink := &StoreEventSink{toolUseIDs: func(
			context.Context, EventIngestRecord,
		) (string, bool) {
			calls++
			if calls < 3 {
				return "", false
			}
			return "tu-3", true
		}}
		id, _ := sink.resolveGateToolUseIDWithRetry(context.Background(), record)
		Expect(id).To(Equal("tu-3"))
		Expect(calls).To(Equal(3))
	})

	It("gives up after the attempts and leaves the card held with no id", func() {
		calls := 0
		sink := &StoreEventSink{toolUseIDs: func(
			context.Context, EventIngestRecord,
		) (string, bool) {
			calls++
			return "", false
		}}
		id, _ := sink.resolveGateToolUseIDWithRetry(context.Background(), record)
		Expect(id).To(BeEmpty())
		Expect(calls).To(Equal(gateToolUseLookupAttempts))
	})

	It("leaves an exhausted lookup held without a question id", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		prober := &gateTestProber{mode: "headless"}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(prober),
			WithEventIngestToolUseIDResolver(
				func(context.Context, EventIngestRecord) (string, bool) {
					return "", false
				},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, gateEvent(sessionID, "dedup-exhausted", "Bash: ls -la", `{}`))).
			To(Succeed())
		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].GateWaiting()).To(BeTrue())
		Expect(items[0].QuestionID).To(BeEmpty())
		Expect(items[0].GateHoldReason()).To(
			ContainSubstring("waiting for its permission prompt to be matched"),
		)
	})
})

// noopGateBindStore returns a nil item from every write, which is how the store
// reports a compare-and-set that changed nothing.
type noopGateBindStore struct{}

func (s *noopGateBindStore) ReadBoard(context.Context) (Items, error) {
	return nil, nil
}

func (s *noopGateBindStore) BindGate(context.Context, ItemID, string) (*Item, error) {
	return nil, nil
}

func (s *noopGateBindStore) CloseWithReason(
	context.Context, ItemID, CloseReason,
) (*Item, error) {
	return nil, nil
}

// failingBindGateStore wraps a real GateBindStore and fails every BindGate write.
type failingBindGateStore struct {
	GateBindStore
	bindErr error
}

func (s *failingBindGateStore) BindGate(
	_ context.Context,
	_ ItemID,
	_ string,
) (*Item, error) {
	return nil, s.bindErr
}

var _ = Describe("gate bind job no-op writes", func() {
	held := Item{
		ItemID:          "i1",
		ProducerID:      "session-a",
		AnswerMechanism: PermissionAnswerMechanism,
		State:           OpenState,
		WorkerMode:      HeadlessWorkerMode,
		QuestionID:      "tu-1",
		Payload:         "Bash: ls -la",
	}

	It("does not count a nil CloseWithReason as closed", func() {
		clock := libtime.NewCurrentDateTime()
		job := &gateBindJob{store: &noopGateBindStore{}, clock: clock}
		Expect(job.closeExpired(context.Background(), held)).To(BeFalse())
	})

	It("does not count a nil BindGate as bound", func() {
		prober := &gateTestProber{
			mode: "headless",
			question: &WrapperQuestion{
				RequestID: "req-1",
				Kind:      "permission",
				ToolName:  "Bash",
				ToolUseID: "tu-1",
				Input:     json.RawMessage(`{"command":"ls -la"}`),
			},
		}
		clock := libtime.NewCurrentDateTime()
		job := &gateBindJob{store: &noopGateBindStore{}, prober: prober, clock: clock}
		Expect(job.bindHeld(
			context.Background(), held, map[ProducerID]gateProbeResult{},
		)).To(Equal(gateBindNoMatch))
	})
})

var _ = Describe("replayed queued-prompt event sequences", func() {
	const sessionID = "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb"

	type fixture struct {
		name      string
		agentID   string
		toolUseID string
		command   string
		oldPark   *WrapperQuestion
	}

	fixtures := []fixture{
		{
			name:      "queued-a",
			agentID:   "agent-a1b2c3d4e5",
			toolUseID: "toolu-queued-a",
			command:   "echo fixture-command-a",
			oldPark: &WrapperQuestion{
				RequestID:   "req-old-a",
				Kind:        "permission",
				ToolName:    "Bash",
				ToolUseID:   "toolu-old-a",
				Input:       json.RawMessage(`{"command":"echo old-command-a"}`),
				RequestedAt: time.Now().Add(-4 * time.Minute),
			},
		},
		{
			name:      "queued-b",
			agentID:   "",
			toolUseID: "toolu-queued-b",
			command:   "echo fixture-command-b",
			oldPark: &WrapperQuestion{
				RequestID:   "req-old-b",
				Kind:        "permission",
				ToolName:    "Bash",
				ToolUseID:   "toolu-old-b",
				Input:       json.RawMessage(`{"command":"echo old-command-b"}`),
				RequestedAt: time.Now().Add(-13 * time.Minute),
			},
		},
	}

	for _, f := range fixtures {
		f := f
		It(
			"holds "+f.name+" behind the earlier park, binds it on the exact tool_use_id, and delivers the answer",
			func() {
				store, clock, cleanup := gateTestStore()
				defer cleanup()
				ctx := context.Background()

				locator := writeGateTranscript(
					sessionID, f.agentID,
					toolUseLine(f.toolUseID, "Bash", `{"command":"`+f.command+`"}`),
				)
				prober := &gateTestProber{mode: "headless", question: f.oldPark}
				sink := NewStoreEventSink(
					store, nil,
					WithEventIngestGateProber(prober),
					WithEventIngestTranscriptLocator(locator),
				)
				raw := `{"transcript":"` + locator.path + `","agent_id":"` + f.agentID + `"}`
				Expect(sink.Open(ctx, gateEvent(
					sessionID, "dedup-"+f.name, "Bash: "+f.command, raw,
				))).To(Succeed())

				// Held: no answer controls, the endpoint refuses an answer.
				items, err := store.ReadBoard(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(items).To(HaveLen(1))
				item := items[0]
				Expect(item.GateWaiting()).To(BeTrue())
				Expect(item.QuestionID).To(Equal(f.toolUseID))
				Expect(item.RequestID).To(BeEmpty())
				Expect(item.AnswerDeliverableByBoard(false)).To(BeFalse())
				_, err = store.Answer(
					ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
				)
				Expect(errors.Is(err, ErrGateHeld)).To(BeTrue())

				// The earlier park ends and the queued prompt registers.
				queued := &WrapperQuestion{
					RequestID:   "req-" + f.name,
					Kind:        "permission",
					ToolName:    "Bash",
					ToolUseID:   f.toolUseID,
					Input:       json.RawMessage(`{"command":"` + f.command + `"}`),
					RequestedAt: time.Now(),
				}
				prober.set(queued)
				(&gateBindJob{store: store, prober: prober, clock: clock}).cycle(ctx)

				bound, err := store.Get(ctx, item.ItemID)
				Expect(err).NotTo(HaveOccurred())
				Expect(bound.RequestID).To(Equal("req-" + f.name))
				Expect(bound.GateWaiting()).To(BeFalse())
				Expect(bound.AnswerDeliverableByBoard(false)).To(BeTrue())

				// The operator answers; the headless arm delivers to the bound gate.
				answered, err := store.Answer(
					ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
				)
				Expect(err).NotTo(HaveOccurred())
				wrapper := &gateTestWrapper{question: queued}
				delivery := NewHeadlessAnswerDelivery(
					store, wrapper, gateTestContexts{}, clock,
				)
				result := delivery.DeliverHeadless(ctx, *answered)
				Expect(result.Delivered()).To(BeTrue())

				report, err := store.Delivery(ctx, item.ItemID)
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Status).To(Equal(DeliveredStatus))
				Expect(report.Outcome).To(Equal(DeliveredOutcome))
				Expect(wrapper.answers).To(Equal([]string{"allow|req-" + f.name}))
			},
		)
	}
})
