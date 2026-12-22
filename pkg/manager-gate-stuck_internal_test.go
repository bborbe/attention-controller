// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// managerStuckTestBase is the clock every fixture's record stamps hang off, so
// the windowed cause is reproducible rather than dependent on the test's own
// wall clock.
var managerStuckTestBase = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

const (
	managerStuckTestClosedBody = "Tool permission request failed: AbortError: Stream closed"
	managerStuckTestDeniedBody = "Tool permission request failed: denied"
)

// managerStuckStamp renders one record timestamp at an offset from the base.
func managerStuckStamp(offset time.Duration) string {
	return managerStuckTestBase.Add(offset).Format(time.RFC3339Nano)
}

// managerStuckJSON renders one transcript record as a line.
func managerStuckJSON(record map[string]any) string {
	raw, err := json.Marshal(record)
	Expect(err).NotTo(HaveOccurred())
	return string(raw) + "\n"
}

// managerStuckAssistant renders one assistant record carrying a text block.
func managerStuckAssistant(stamp string, text string) string {
	return managerStuckJSON(map[string]any{
		"type":      "assistant",
		"timestamp": stamp,
		"message": map[string]any{
			"content": []any{map[string]any{"type": "text", "text": text}},
		},
	})
}

// managerStuckToolResult renders one user record carrying a tool_result block.
func managerStuckToolResult(stamp string, content string, isError bool) string {
	block := map[string]any{"type": "tool_result", "content": content}
	if isError {
		block["is_error"] = true
	}
	return managerStuckJSON(map[string]any{
		"type":      "user",
		"timestamp": stamp,
		"message":   map[string]any{"content": []any{block}},
	})
}

// expectStuckCausePerFixture derives each of the four causes from transcript
// bytes, with no fixture supplying a cause string.
func expectStuckCausePerFixture() {
	By("deriving stream-closed from a trailing closed channel")
	streamClosed := []byte(
		managerStuckAssistant(managerStuckStamp(0), "working") +
			managerStuckToolResult(
				managerStuckStamp(time.Minute),
				managerStuckTestClosedBody,
				true,
			),
	)
	Expect(managerStuckReason("", streamClosed, streamClosed)).
		To(Equal(managerStuckCauseStreamClosed))

	By("deriving permission-channel from three aborts inside the window")
	channel := []byte(
		managerStuckToolResult(managerStuckStamp(0), managerStuckTestClosedBody, true) +
			managerStuckToolResult(
				managerStuckStamp(time.Minute),
				managerStuckTestClosedBody,
				true,
			) +
			managerStuckToolResult(
				managerStuckStamp(2*time.Minute),
				managerStuckTestClosedBody,
				true,
			) +
			managerStuckToolResult(managerStuckStamp(3*time.Minute), "ok", false),
	)
	Expect(managerStuckReason("", channel, channel)).
		To(Equal(managerStuckCausePermissionChannel))

	By("deriving blocked-closer from a blocked panel nobody can answer")
	Expect(managerStuckReason("🔴 BLOCKED — cannot proceed\n👤 You: nothing", nil, nil)).
		To(Equal(managerStuckCauseBlockedCloser))

	By("deriving permission-failures from a trailing run without a closed channel")
	failures := []byte(
		managerStuckToolResult(managerStuckStamp(0), managerStuckTestDeniedBody, true) +
			managerStuckToolResult(
				managerStuckStamp(time.Minute),
				managerStuckTestDeniedBody,
				true,
			) +
			managerStuckToolResult(
				managerStuckStamp(2*time.Minute),
				managerStuckTestDeniedBody,
				true,
			),
	)
	Expect(managerStuckReason("", failures, failures)).
		To(Equal(managerStuckCausePermissionFailures))
}

// expectStuckCauseOrder proves the most specific cause wins.
func expectStuckCauseOrder() {
	By("naming the cause rather than the symptom when both fire")
	both := []byte(
		managerStuckToolResult(managerStuckStamp(0), managerStuckTestClosedBody, true) +
			managerStuckToolResult(
				managerStuckStamp(time.Minute),
				managerStuckTestClosedBody,
				true,
			) +
			managerStuckToolResult(
				managerStuckStamp(2*time.Minute),
				managerStuckTestClosedBody,
				true,
			),
	)
	Expect(managerStuckReason("", both, both)).To(Equal(managerStuckCauseStreamClosed))
}

// expectStuckWiderRead proves permission-channel fires only from the wider read.
func expectStuckWiderRead() {
	By("seeing the abort only through readRecentTail")
	path := filepath.Join(GinkgoT().TempDir(), "session.jsonl")
	var fixture strings.Builder
	for index := 0; index < 3; index++ {
		fixture.WriteString(managerStuckToolResult(
			managerStuckStamp(time.Duration(index)*time.Minute), managerStuckTestClosedBody, true,
		))
	}
	padding := strings.Repeat("x", 1000)
	for index := 0; index < 600; index++ {
		fixture.WriteString(managerStuckAssistant(
			managerStuckStamp(3*time.Minute+time.Duration(index)*time.Second), padding,
		))
	}
	content := fixture.String()
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())

	narrowStart := len(content) - 400*1024
	if narrowStart < 0 {
		narrowStart = 0
	}
	narrow := []byte(content[narrowStart:])
	Expect(string(narrow)).NotTo(ContainSubstring(managerStuckStreamClosedMark))

	wide, ok := readRecentTail(path, managerStuckPermChannelWindow)
	Expect(ok).To(BeTrue())
	Expect(string(wide)).To(ContainSubstring(managerStuckStreamClosedMark))

	Expect(managerStuckReason("", narrow, wide)).To(Equal(managerStuckCausePermissionChannel))
	Expect(managerStuckReason("", narrow, narrow)).To(BeEmpty())
}

// expectStuckBlockedCloserDiscriminator proves an answerable verb is a park.
func expectStuckBlockedCloserDiscriminator() {
	By("not firing blocked-closer on a verb-carrying closer")
	Expect(managerStuckReason("🔴 BLOCKED — cannot proceed\n👤 You: approve: run it", nil, nil)).
		To(BeEmpty())
	By("firing blocked-closer on a message with no panel at all")
	Expect(managerStuckReason("🔴 BLOCKED — cannot proceed", nil, nil)).
		To(Equal(managerStuckCauseBlockedCloser))
}

// expectStuckProseIsNotAFailure proves assistant prose quoting the wording is
// not a tool result.
func expectStuckProseIsNotAFailure() {
	By("ignoring prose that quotes the failure wording")
	prose := []byte(
		managerStuckAssistant(managerStuckStamp(0), "permission request failed: Stream closed") +
			managerStuckAssistant(
				managerStuckStamp(time.Minute),
				"permission request failed: Stream closed",
			) +
			managerStuckAssistant(
				managerStuckStamp(2*time.Minute),
				"permission request failed: Stream closed",
			),
	)
	Expect(managerPermissionOutcomes(prose)).To(BeEmpty())
	Expect(managerStuckReason("", prose, prose)).To(BeEmpty())
}

// expectStuckTrailingRunResets proves a tool that ran clears the run.
func expectStuckTrailingRunResets() {
	By("resetting the trailing run on a tool that ran")
	tail := []byte(
		managerStuckToolResult(managerStuckStamp(0), managerStuckTestDeniedBody, true) +
			managerStuckToolResult(
				managerStuckStamp(time.Minute),
				managerStuckTestDeniedBody,
				true,
			) +
			managerStuckToolResult(
				managerStuckStamp(2*time.Minute),
				managerStuckTestDeniedBody,
				true,
			) +
			managerStuckToolResult(managerStuckStamp(3*time.Minute), "ok", false),
	)
	Expect(managerTrailingFailures(managerPermissionOutcomes(tail))).To(Equal(0))
	Expect(managerStuckReason("", tail, tail)).To(BeEmpty())
}

// expectStuckNilMessageSkipped proves a record with no message is skipped rather
// than dereferenced.
func expectStuckNilMessageSkipped() {
	By("skipping a record with no message instead of panicking")
	Expect(managerPermissionOutcomes([]byte(
		`{"type":"summary","summary":"x"}` + "\n" +
			`{"type":"system","subtype":"hook"}` + "\n" +
			`{"type":"file-history-snapshot"}` + "\n",
	))).To(BeEmpty())

	By("not letting a nil-message line break the trailing run")
	tail := []byte(
		managerStuckToolResult(managerStuckStamp(0), managerStuckTestDeniedBody, true) +
			`{"type":"summary","summary":"x","timestamp":"` + managerStuckStamp(time.Second) + `"}` + "\n" +
			managerStuckToolResult(
				managerStuckStamp(time.Minute),
				managerStuckTestDeniedBody,
				true,
			),
	)
	Expect(managerTrailingFailures(managerPermissionOutcomes(tail))).To(Equal(2))
}

// expectStuckGatePrefixes proves both prefixes are formed for every cause.
func expectStuckGatePrefixes() {
	By("forming both prefixes for every cause")
	Expect(managerStuckGateReason("", false)).To(BeEmpty())
	Expect(managerStuckGateReason("", true)).To(BeEmpty())
	for _, cause := range []string{
		managerStuckCauseStreamClosed,
		managerStuckCausePermissionChannel,
		managerStuckCauseBlockedCloser,
		managerStuckCausePermissionFailures,
	} {
		Expect(managerStuckGateReason(cause, false)).To(Equal("stuck:" + cause))
		Expect(managerStuckGateReason(cause, true)).To(Equal("stuck-tab:" + cause))
	}
}

// expectStuckAnchorMovesOnPlainRecords proves a record that is not an abort
// still moves the recency anchor, so the cheap stamp-only read cannot keep old
// aborts inside the window.
func expectStuckAnchorMovesOnPlainRecords() {
	aborts := managerStuckToolResult(managerStuckStamp(0), managerStuckTestClosedBody, true) +
		managerStuckToolResult(managerStuckStamp(time.Minute), managerStuckTestClosedBody, true) +
		managerStuckToolResult(managerStuckStamp(2*time.Minute), managerStuckTestClosedBody, true)

	By("counting aborts that sit inside the window of the tail's own time")
	Expect(managerChannelAborts([]byte(aborts), managerStuckPermChannelWindow)).To(Equal(3))

	By("counting only the aborts inside a narrower window")
	Expect(managerChannelAborts([]byte(aborts), 90*time.Second)).To(Equal(2))

	By("letting a later assistant record push them out of the window")
	later := managerStuckStamp(2*time.Minute + 2*managerStuckPermChannelWindow)
	Expect(managerChannelAborts(
		[]byte(aborts+managerStuckAssistant(later, "still working")),
		managerStuckPermChannelWindow,
	)).To(Equal(0))

	By("letting a later record with no message push them out too")
	Expect(managerChannelAborts(
		[]byte(aborts+`{"type":"summary","summary":"x","timestamp":"`+later+`"}`+"\n"),
		managerStuckPermChannelWindow,
	)).To(Equal(0))

	By("not counting a line that carries the wording outside a tool result")
	Expect(managerChannelAborts(
		[]byte(aborts+
			`{"type":"summary","summary":"Stream closed","timestamp":"`+
			managerStuckStamp(3*time.Minute)+`"}`+"\n"+
			`{"summary":"Stream closed"}`+"\n"+
			managerStuckAssistant(managerStuckStamp(4*time.Minute), "Stream closed")),
		managerStuckPermChannelWindow,
	)).To(Equal(3))

	By("ignoring an undated or malformed line for the anchor")
	Expect(managerChannelAborts(
		[]byte(aborts+`{"type":"summary","summary":"x"}`+"\n"+`{"timestamp":"`+later[:10]+"\n"),
		managerStuckPermChannelWindow,
	)).To(Equal(3))
}

// expectStuckDecodeSkipsPlainContent proves the two tail walks do not copy the
// content of records they cannot use: a tail of large assistant records is read
// while allocating far less than its own size.
func expectStuckDecodeSkipsPlainContent() {
	By("reading a tail of plain records without materialising their content")
	var fixture strings.Builder
	padding := strings.Repeat("x", 4000)
	for index := 0; index < 500; index++ {
		fixture.WriteString(managerStuckAssistant(
			managerStuckStamp(time.Duration(index)*time.Second), padding,
		))
	}
	tail := []byte(fixture.String())

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	Expect(managerChannelAborts(tail, managerStuckPermChannelWindow)).To(Equal(0))
	Expect(managerPermissionOutcomes(tail)).To(BeEmpty())
	runtime.ReadMemStats(&after)

	Expect(after.TotalAlloc - before.TotalAlloc).To(BeNumerically("<", uint64(len(tail)/2)))
}

// expectStuckOutcomesSkipPlainResults proves the outcome walk reads a tool that
// ran by its block type alone: a tail of large successful tool results yields
// one outcome per result while allocating far less than its own size.
func expectStuckOutcomesSkipPlainResults() {
	By("counting large successful tool results without copying their output")
	var fixture strings.Builder
	padding := strings.Repeat("y", 4000)
	for index := 0; index < 500; index++ {
		fixture.WriteString(managerStuckToolResult(
			managerStuckStamp(time.Duration(index)*time.Second), padding, false,
		))
	}
	tail := []byte(fixture.String())

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	outcomes := managerPermissionOutcomes(tail)
	runtime.ReadMemStats(&after)

	Expect(outcomes).To(HaveLen(500))
	Expect(managerTrailingFailures(outcomes)).To(Equal(0))
	Expect(after.TotalAlloc - before.TotalAlloc).To(BeNumerically("<", uint64(len(tail)/2)))
}

// expectStuckPlainPathAgreesWithDecode proves the block-type path yields what
// the full decode yields on every line shape it can be handed.
func expectStuckPlainPathAgreesWithDecode() {
	By("agreeing with the full decode on lines without the failure wording")
	twoResults := managerStuckJSON(map[string]any{
		"type": "user",
		"message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "content": "a"},
			map[string]any{"type": "text", "text": "tool_result"},
			map[string]any{"type": "tool_result", "content": []any{
				map[string]any{"type": "text", "text": "b"},
			}, "is_error": true},
		}},
	})
	for _, line := range []string{
		managerStuckToolResult(managerStuckStamp(0), "ok", false),
		managerStuckToolResult(managerStuckStamp(0), "denied for another reason", true),
		twoResults,
		managerStuckAssistant(managerStuckStamp(0), "the tool_result said ok"),
		`{"type":"user","message":{"content":"a tool_result in a bare string"}}` + "\n",
		`{"type":"summary","summary":"tool_result"}` + "\n",
		`{"type":"user","message":null,"x":"tool_result"}` + "\n",
		`{"type":"user","message":{"content":[{"type":"tool_result"` + "\n",
	} {
		Expect(appendManagerPlainOutcomes(nil, []byte(line))).
			To(Equal(managerFullDecodeOutcomes([]byte(line))), line)
	}
}

// managerFullDecodeOutcomes is the outcome walk without the block-type path —
// the reference the plain path must match.
func managerFullDecodeOutcomes(line []byte) []managerPermissionOutcome {
	var outcomes []managerPermissionOutcome
	record, ok := decodeTranscriptRecord(bytes.TrimRight(line, "\n"))
	if !ok || record.Message == nil {
		return outcomes
	}
	for _, block := range transcriptContentBlocks(record.Message.Content) {
		if block.Type != "tool_result" {
			continue
		}
		text := managerToolResultText(block.Content)
		failure := block.IsError && strings.Contains(text, managerPermFailureMark)
		outcomes = append(outcomes, managerPermissionOutcome{
			PermissionFailure: failure,
			StreamClosed:      failure && strings.Contains(text, managerStuckStreamClosedMark),
		})
	}
	return outcomes
}

// expectStuckTailReadAllocatesOncePerChunk pins the full tail read to ONE decode
// pass over the bytes it reads, plus a join sized up front.
//
// Measured on a synthetic 8 MB tail whose records all share one stamp, so the
// stamp range never spans the window and the walk reaches managerStuckReadMaxBytes:
// 146.54 MB allocated per read before the change — a full decode of the
// accumulated chunks once per step (20 steps over the same bytes), plus an
// append-grown join — and 16.16 MB after: one stamp-only pass and a join that
// allocates its destination once. The bar sits between the two, so a regression
// to either the per-step re-walk or the append-grown join clears it.
func expectStuckTailReadAllocatesOncePerChunk() {
	By("allocating one pass over the tail, not one per chunk step")
	path := filepath.Join(GinkgoT().TempDir(), "tail.jsonl")
	fh, err := os.Create(path)
	Expect(err).NotTo(HaveOccurred())
	payload := strings.Repeat("x", 1024)
	stamp := managerStuckStamp(0)
	for written := 0; written < 8<<20; {
		line := managerStuckToolResult(stamp, payload, false)
		_, err := fh.WriteString(line)
		Expect(err).NotTo(HaveOccurred())
		written += len(line)
	}
	Expect(fh.Close()).To(Succeed())

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	tail, _, ok := readRecentTailWithInfo(path, managerStuckPermChannelWindow)
	runtime.ReadMemStats(&after)
	Expect(ok).To(BeTrue())
	Expect(len(tail)).To(BeNumerically(">", 7<<20))

	const bar = 48 << 20
	Expect(after.TotalAlloc-before.TotalAlloc).To(
		BeNumerically("<", uint64(bar)),
		"one 8 MB tail read allocated %d bytes; it must decode each byte once",
		after.TotalAlloc-before.TotalAlloc,
	)
}

// expectStuckChannelAbortFactsReadAllocatesOneBuffer pins the channel-abort full
// scan to ONE buffer: the facts read holds the tail in a single allocation (no
// per-chunk slice, no join copy) and answers the same facts as the
// tail-then-scan pair it replaces.
func expectStuckChannelAbortFactsReadAllocatesOneBuffer() {
	By("reading the channel-abort facts in one buffer with no join copy")
	path := filepath.Join(GinkgoT().TempDir(), "facts.jsonl")
	fh, err := os.Create(path)
	Expect(err).NotTo(HaveOccurred())
	payload := strings.Repeat("x", 1024)
	stamp := managerStuckStamp(0)
	for written := 0; written < 8<<20; {
		line := managerStuckToolResult(stamp, payload, false)
		_, err := fh.WriteString(line)
		Expect(err).NotTo(HaveOccurred())
		written += len(line)
	}
	Expect(fh.Close()).To(Succeed())

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	facts, carry, info, ok := readRecentChannelAbortFacts(path, managerStuckPermChannelWindow)
	runtime.ReadMemStats(&after)
	Expect(ok).To(BeTrue())
	Expect(info).NotTo(BeNil())
	Expect(carry).To(BeNil())

	tail, _, ok := readRecentTailWithInfo(path, managerStuckPermChannelWindow)
	Expect(ok).To(BeTrue())
	expected, expectedCarry := managerScanChannelAborts(
		managerChannelAbortFacts{}, tail, managerStuckPermChannelWindow,
	)
	Expect(facts).To(Equal(expected))
	Expect(carry).To(Equal(expectedCarry))

	// The old pair allocated one slice per chunk plus the join copy (~16 MB for
	// this 8 MB tail); one buffer is ≤ maxBytes + one chunk (≈ 8.8 MB).
	const bar = 24 << 20
	Expect(after.TotalAlloc-before.TotalAlloc).To(
		BeNumerically("<", uint64(bar)),
		"one 8 MB facts read allocated %d bytes; it must hold the tail in one buffer",
		after.TotalAlloc-before.TotalAlloc,
	)
}

var _ = Describe("manager gate stuck", func() {
	It("StuckDecodeCost", func() {
		expectStuckAnchorMovesOnPlainRecords()
		expectStuckDecodeSkipsPlainContent()
		expectStuckOutcomesSkipPlainResults()
		expectStuckPlainPathAgreesWithDecode()
		expectStuckTailReadAllocatesOncePerChunk()
		expectStuckChannelAbortFactsReadAllocatesOneBuffer()
	})
	It("StuckReasonCauses", func() {
		expectStuckCausePerFixture()
		expectStuckCauseOrder()
		expectStuckWiderRead()
		expectStuckBlockedCloserDiscriminator()
		expectStuckProseIsNotAFailure()
		expectStuckTrailingRunResets()
		expectStuckNilMessageSkipped()
		expectStuckGatePrefixes()
	})
})
