// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/attnlog"
)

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
