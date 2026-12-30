// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A session that runs its wait in a background Bash call and reads the task's
// output later with `cat <task>.output` proves the read through the output
// file: the background start's result names the file, the read names exactly
// that file, and the read's non-error result at or after the answer time holds
// an ANSWERED line belonging to this item.

var _ = Describe("a background poll's output read proves the answer", func() {
	const (
		itemID        = "abcdef0123456789abcdef0123456789"
		otherID       = "0123456789abcdef0123456789abcdef"
		taskPath      = "/tmp/attention-spec/tasks/task-a.output"
		otherTaskPath = "/tmp/attention-spec/tasks/task-b.output"
		oldID         = "aaaaaaaa-1111-4222-8333-444444444444"
		newID         = "bbbbbbbb-1111-4222-8333-444444444444"
	)
	at := func(value string) time.Time {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		Expect(err).To(BeNil())
		return parsed
	}
	bgToolUseBash := func(id, command string, background bool, ts string) string {
		encoded, err := json.Marshal(command)
		Expect(err).To(BeNil())
		bg := ""
		if background {
			bg = `,"run_in_background":true`
		}
		return `{"type":"assistant","timestamp":"` + ts +
			`","message":{"role":"assistant","content":[{"type":"tool_use","id":"` + id +
			`","name":"Bash","input":{"command":` + string(encoded) + bg + `}}]}}`
	}
	bgToolUseRead := func(id, path, ts string) string {
		encoded, err := json.Marshal(path)
		Expect(err).To(BeNil())
		return `{"type":"assistant","timestamp":"` + ts +
			`","message":{"role":"assistant","content":[{"type":"tool_use","id":"` + id +
			`","name":"Read","input":{"file_path":` + string(encoded) + `}}]}}`
	}
	bgToolResult := func(id, text, ts string) string {
		encoded, err := json.Marshal(text)
		Expect(err).To(BeNil())
		return `{"type":"user","timestamp":"` + ts +
			`","message":{"role":"user","content":[{"tool_use_id":"` + id +
			`","type":"tool_result","content":` + string(encoded) + `,"is_error":false}]}}`
	}
	bgToolResultError := func(id, text, ts string) string {
		encoded, err := json.Marshal(text)
		Expect(err).To(BeNil())
		return `{"type":"user","timestamp":"` + ts +
			`","message":{"role":"user","content":[{"tool_use_id":"` + id +
			`","type":"tool_result","content":` + string(encoded) + `,"is_error":true}]}}`
	}
	bgLines := func(parts ...string) []byte {
		return []byte(strings.Join(parts, "\n") + "\n")
	}
	launchNotice := func(path string) string {
		return "Command running in background with ID: task-a. Output is being written to: " +
			path + ". You will be notified when it completes — do not poll."
	}
	answered := func(id string) string {
		return "TERMINAL: four spots 0\n" + id + "\nANSWERED: option: TEST yes\nANSWERED_BY: operator"
	}
	since := at("2026-01-02T10:15:20Z")
	// The real shape: a background Bash task runs a wrapper that polls the id
	// file, then the session reads the task's output with cat.
	realStart := func() []string {
		return []string{
			bgToolUseBash(
				"tool-bg",
				"sleep 45; /tmp/attention-spec/watch-card.sh /tmp/attention-spec/card.id four",
				true,
				"2026-01-02T10:10:00.000Z",
			),
			bgToolResult("tool-bg", launchNotice(taskPath), "2026-01-02T10:10:00.100Z"),
		}
	}

	It("matches a background task's output file read with cat after the answer time", func() {
		raw := bgLines(append(
			realStart(),
			bgToolUseBash(
				"tool-cat",
				"cat "+taskPath+"; ls -lt /tmp",
				false,
				"2026-01-02T10:21:30.000Z",
			),
			bgToolResult("tool-cat", answered(itemID), "2026-01-02T10:21:30.200Z"),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeTrue())
	})

	It("matches when the background output is read with the Read tool", func() {
		raw := bgLines(append(realStart(),
			bgToolUseRead("tool-read", taskPath, "2026-01-02T10:21:30.000Z"),
			bgToolResult("tool-read", answered(itemID), "2026-01-02T10:21:30.200Z"),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeTrue())
	})

	It("does not match when the read reads another task's output file", func() {
		raw := bgLines(append(realStart(),
			bgToolUseBash("tool-cat", "cat "+otherTaskPath, false, "2026-01-02T10:21:30.000Z"),
			bgToolResult("tool-cat", answered(itemID), "2026-01-02T10:21:30.200Z"),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeFalse(),
			"only the file the background start named is this task's output")
	})

	It("does not match when the read reads a path that only extends the output file", func() {
		raw := bgLines(append(realStart(),
			bgToolUseBash("tool-cat", "cat "+taskPath+".copy", false, "2026-01-02T10:21:30.000Z"),
			bgToolResult("tool-cat", answered(itemID), "2026-01-02T10:21:30.200Z"),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeFalse())
	})

	It("does not match a read recorded before the answer time", func() {
		raw := bgLines(append(realStart(),
			bgToolUseBash("tool-cat", "cat "+taskPath, false, "2026-01-02T10:10:01.000Z"),
			bgToolResult("tool-cat", answered(itemID), "2026-01-02T10:10:01.200Z"),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeFalse(),
			"a read from before the answer generation cannot settle the card")
	})

	It("does not match a read whose result is only OPEN", func() {
		raw := bgLines(append(
			realStart(),
			bgToolUseBash("tool-cat", "cat "+taskPath, false, "2026-01-02T10:21:30.000Z"),
			bgToolResult(
				"tool-cat",
				"TERMINAL: four spots 1\n"+itemID+"\nOPEN",
				"2026-01-02T10:21:30.200Z",
			),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeFalse())
	})

	It("does not match an error result that holds ANSWERED", func() {
		raw := bgLines(append(realStart(),
			bgToolUseBash("tool-cat", "cat "+taskPath, false, "2026-01-02T10:21:30.000Z"),
			bgToolResultError("tool-cat", answered(itemID), "2026-01-02T10:21:30.200Z"),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeFalse())
	})

	It("does not match the background launch notice alone", func() {
		raw := bgLines(realStart()...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeFalse(),
			"the launch notice names the output file but holds no answer")
	})

	It("does not match when the ANSWERED line belongs to another item in the same read", func() {
		raw := bgLines(append(
			realStart(),
			bgToolUseBash(
				"tool-cat",
				"cat "+taskPath+" "+otherTaskPath,
				false,
				"2026-01-02T10:21:30.000Z",
			),
			bgToolResult("tool-cat", answered(otherID), "2026-01-02T10:21:30.200Z"),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeFalse())
	})

	It(
		"matches when the same read holds ANSWERED lines for two items and one is this item",
		func() {
			raw := bgLines(append(
				realStart(),
				bgToolUseBash(
					"tool-cat",
					"cat "+taskPath+" "+otherTaskPath,
					false,
					"2026-01-02T10:21:30.000Z",
				),
				bgToolResult(
					"tool-cat",
					answered(otherID)+"\n"+answered(itemID),
					"2026-01-02T10:21:30.200Z",
				),
			)...)

			Expect(transcriptPollAnswered(raw, itemID, since)).To(BeTrue())
		},
	)

	It("does not match a read result that only mentions the item id", func() {
		raw := bgLines(append(realStart(),
			bgToolUseBash("tool-cat", "cat "+taskPath, false, "2026-01-02T10:21:30.000Z"),
			bgToolResult("tool-cat", "pointer for "+itemID+": attention-ask poll "+itemID,
				"2026-01-02T10:21:30.200Z"),
		)...)

		Expect(transcriptPollAnswered(raw, itemID, since)).To(BeFalse())
	})

	Describe("across a continuation", func() {
		var root string
		BeforeEach(func() {
			root = GinkgoT().TempDir()
		})
		write := func(sessionID, content string) {
			dir := filepath.Join(root, "project")
			Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(dir, sessionID+".jsonl"), []byte(content), 0o600,
			)).To(Succeed())
		}
		continuedIn := func(ts, next string) string {
			return `{"type":"continued-in","timestamp":"` + ts + `","sessionId":"` + oldID +
				`","continuedInSessionId":"` + next + `"}` + "\n"
		}

		It(
			"matches when the background poll started in the old transcript and was read in the new one",
			func() {
				write(
					oldID,
					strings.Join(realStart(), "\n")+"\n"+continuedIn("2026-01-02T10:00:00Z", newID),
				)
				write(newID, string(bgLines(
					bgToolUseBash("tool-cat", "cat "+taskPath, false, "2026-01-02T10:21:30.000Z"),
					bgToolResult("tool-cat", answered(itemID), "2026-01-02T10:21:30.200Z"),
				)))
				reader := NewTranscriptReader(root)
				proof, ok := reader.(continuationProofReader)
				Expect(ok).To(BeTrue())
				single, ok := reader.(pollAnsweredReader)
				Expect(ok).To(BeTrue())

				Expect(single.PollAnswered(oldID, itemID, since)).To(BeFalse())
				Expect(proof.PollAnsweredAcrossContinuation(oldID, itemID, since)).To(BeTrue())
			},
		)

		It("does not match a read recorded before the continuation time", func() {
			write(
				oldID,
				strings.Join(realStart(), "\n")+"\n"+continuedIn("2026-01-02T10:30:00Z", newID),
			)
			write(newID, string(bgLines(
				bgToolUseBash("tool-cat", "cat "+taskPath, false, "2026-01-02T10:21:30.000Z"),
				bgToolResult("tool-cat", answered(itemID), "2026-01-02T10:21:30.200Z"),
			)))
			reader := NewTranscriptReader(root)
			proof, ok := reader.(continuationProofReader)
			Expect(ok).To(BeTrue())

			Expect(proof.PollAnsweredAcrossContinuation(oldID, itemID, since)).To(BeFalse())
		})
	})
})
