// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// writeTranscript writes a transcript for sessionID under root/project/.
func writeTranscript(root string, sessionID string, content string) string {
	dir := filepath.Join(root, "project-"+sessionID[:8])
	Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
	path := filepath.Join(dir, sessionID+".jsonl")
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	return path
}

var _ = Describe("transcript reader", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	var root string
	var reader TranscriptReader

	BeforeEach(func() {
		root = GinkgoT().TempDir()
		reader = NewTranscriptReader(root)
	})

	Describe("Path and Offset", func() {
		It("returns the transcript path and its byte length", func() {
			path := writeTranscript(root, sessionID, "{\"type\":\"user\"}\n")
			Expect(reader.Path(sessionID)).To(Equal(path))
			offset, ok := reader.Offset(sessionID)
			Expect(ok).To(BeTrue())
			Expect(offset).To(Equal(int64(len("{\"type\":\"user\"}\n"))))
		})

		It("returns empty and false for an unknown session", func() {
			Expect(reader.Path("99999999-9999-9999-9999-999999999999")).To(BeEmpty())
			_, ok := reader.Offset("99999999-9999-9999-9999-999999999999")
			Expect(ok).To(BeFalse())
		})
	})

	Describe("Paths", func() {
		It("returns every session's newest transcript from one pass", func() {
			older := writeTranscript(root, sessionID, "{}\n")
			otherID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			other := writeTranscript(root, otherID, "{}\n")

			// A second, strictly NEWER transcript for the same session in another
			// project directory — Paths must pick the newest, as Path does.
			rotatedDir := filepath.Join(root, "project-rotated")
			Expect(os.MkdirAll(rotatedDir, 0o750)).To(Succeed())
			newer := filepath.Join(rotatedDir, sessionID+".jsonl")
			Expect(os.WriteFile(newer, []byte("{}\n"), 0o600)).To(Succeed())
			future := time.Now().Add(time.Minute)
			Expect(os.Chtimes(newer, future, future)).To(Succeed())

			paths := reader.Paths()
			Expect(paths[sessionID]).To(Equal(newer))
			Expect(paths[sessionID]).NotTo(Equal(older))
			Expect(paths[otherID]).To(Equal(other))
		})

		It("returns an empty map for an empty root rather than globbing the cwd", func() {
			Expect(NewTranscriptReader("").Paths()).To(BeEmpty())
		})
	})

	Describe("HoldsLine", func() {
		It("finds a delivered line in a user record", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"content":"Operator answer, via attention board: allow [abc]"}}`+"\n",
			)
			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: allow [abc]",
					nil,
				),
			).
				To(BeTrue())
		})

		It("finds a delivered line carried inside an api-request-blob text block", func() {
			writeTranscript(root, sessionID,
				`{"type":"api-request-blob","message":{"content":[{"type":"text",`+
					`"text":"The user sent a new message while you were working: Operator answer, via attention board: deny [xyz]"}]}}`+"\n")
			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: deny [xyz]",
					nil,
				),
			).
				To(BeTrue())
		})

		// ⚠️ A line submitted into a BUSY session is queued, not taken as a turn:
		// the harness records only a queue-operation enqueue until the turn ends.
		// Captured shape from session ba3e6222, 2026-12-05.
		It("finds a delivered line queued into a busy session", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-05T09:13:56.783Z",`+
					`"sessionId":"`+sessionID+`","content":"Operator answer, via attention board: restart it [a0c24bcf]"}`+"\n",
			)
			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: restart it [a0c24bcf]",
					nil,
				),
			).
				To(BeTrue())
		})

		It("does not treat an enqueue of a different line as delivery", func() {
			writeTranscript(root, sessionID,
				`{"type":"queue-operation","operation":"enqueue",`+
					`"content":"Operator answer, via attention board: not now [a0c24bcf]"}`+"\n")
			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: restart it [a0c24bcf]",
					nil,
				),
			).
				To(BeFalse())
		})

		It("does not treat a queue-operation without content as delivery", func() {
			writeTranscript(root, sessionID,
				`{"type":"queue-operation","operation":"dequeue","sessionId":"`+sessionID+`"}`+"\n")
			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: restart it [a0c24bcf]",
					nil,
				),
			).
				To(BeFalse())
		})

		It("counts only enqueue, not a remove that quotes the line", func() {
			writeTranscript(root, sessionID,
				`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn",`+
					`"content":"Operator answer, via attention board: restart it [a0c24bcf]"}`+"\n")
			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: restart it [a0c24bcf]",
					nil,
				),
			).
				To(BeFalse())
		})

		It("ignores an assistant record that merely quotes the line", func() {
			writeTranscript(root, sessionID,
				`{"type":"assistant","message":{"content":[{"type":"text",`+
					`"text":"I will deliver Operator answer, via attention board: allow [abc]"}]}}`+"\n")
			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: allow [abc]",
					nil,
				),
			).
				To(BeFalse())
		})

		It("reports false for an empty line rather than matching everything", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"content":"anything"}}`+"\n",
			)
			Expect(reader.HoldsLine(sessionID, "   ", nil)).To(BeFalse())
		})

		It("reports false when the transcript is absent", func() {
			Expect(reader.HoldsLine("99999999-9999-9999-9999-999999999999", "anything", nil)).
				To(BeFalse())
		})
	})

	Describe("negative cache", func() {
		// countingWindow wraps the real read and records how many scans the
		// reader actually performed, so a spec can prove an unchanged
		// transcript is not re-read on every call.
		countScans := func(concrete *transcriptReader, scans *int) {
			real := concrete.readWindow
			concrete.readWindow = func(path string, since *int64) ([]byte, bool) {
				*scans++
				return real(path, since)
			}
		}

		It("scans an unchanged transcript once across repeated misses", func() {
			writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":"something else"}}`+"\n")
			concrete, ok := reader.(*transcriptReader)
			Expect(ok).To(BeTrue())
			scans := 0
			countScans(concrete, &scans)

			for i := 0; i < 5; i++ {
				Expect(
					reader.HoldsLine(
						sessionID,
						"Operator answer, via attention board: allow [abc]",
						nil,
					),
				).
					To(BeFalse())
			}
			Expect(scans).To(Equal(1))
		})

		It("keeps one line's proof without evicting a sibling line's", func() {
			writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":"something else"}}`+"\n")
			concrete, ok := reader.(*transcriptReader)
			Expect(ok).To(BeTrue())
			scans := 0
			countScans(concrete, &scans)

			Expect(reader.HoldsLine(sessionID, "allow [aaa]", nil)).To(BeFalse())
			Expect(reader.HoldsLine(sessionID, "deny [bbb]", nil)).To(BeFalse())
			Expect(scans).To(Equal(2))

			// Both proofs survive: two cards on one session must not thrash.
			Expect(reader.HoldsLine(sessionID, "allow [aaa]", nil)).To(BeFalse())
			Expect(reader.HoldsLine(sessionID, "deny [bbb]", nil)).To(BeFalse())
			Expect(scans).To(Equal(2))
		})

		It("does not mask a line appended after the miss", func() {
			path := writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":"something else"}}`+"\n")
			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: allow [abc]",
					nil,
				),
			).
				To(BeFalse())

			// Append the delivered line: the size changes, so the earlier miss
			// must not answer for the new file state.
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			Expect(err).NotTo(HaveOccurred())
			_, err = file.WriteString(
				`{"type":"user","message":{"content":"Operator answer, via attention board: allow [abc]"}}` + "\n",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(file.Close()).To(Succeed())

			Expect(
				reader.HoldsLine(
					sessionID,
					"Operator answer, via attention board: allow [abc]",
					nil,
				),
			).
				To(BeTrue())
		})

		It("drops a proof when the transcript disappears", func() {
			path := writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":"something else"}}`+"\n")
			Expect(reader.HoldsLine(sessionID, "allow [abc]", nil)).To(BeFalse())
			concrete, ok := reader.(*transcriptReader)
			Expect(ok).To(BeTrue())
			Expect(concrete.cache).To(HaveLen(1))
			Expect(os.Remove(path)).To(Succeed())
			Expect(reader.HoldsLine(sessionID, "allow [abc]", nil)).To(BeFalse())
			Expect(concrete.cache).To(BeEmpty())
		})
	})

	Describe("readTranscriptWindow", func() {
		It("reads the tail window, not the 16 MiB scan cap", func() {
			padding := strings.Repeat(`{"type":"user","message":{"content":"pad"}}`+"\n", 20000)
			path := writeTranscript(root, sessionID, padding)
			raw, ok := readTranscriptWindow(path, nil)
			Expect(ok).To(BeTrue())
			Expect(len(raw)).To(Equal(transcriptReaderTailBytes))
		})

		It("still finds a line that sits inside the tail", func() {
			padding := strings.Repeat(`{"type":"user","message":{"content":"pad"}}`+"\n", 20000)
			path := writeTranscript(root, sessionID,
				padding+`{"type":"user","message":{"content":"allow [abc]"}}`+"\n")
			Expect(reader.HoldsLine(sessionID, "allow [abc]", nil)).To(BeTrue())
			raw, ok := readTranscriptWindow(path, nil)
			Expect(ok).To(BeTrue())
			Expect(len(raw)).To(Equal(transcriptReaderTailBytes))
		})
	})

	Describe("TurnEnded", func() {
		It("is true when the last timestamped record is a turn-end", func() {
			writeTranscript(root, sessionID,
				`{"type":"assistant","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"system","subtype":"stop_hook_summary","timestamp":"2026-11-13T10:00:01Z"}`+"\n")
			Expect(reader.TurnEnded(sessionID)).To(BeTrue())
		})

		It("is false when the last timestamped record is an assistant turn", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"assistant","timestamp":"2026-11-13T10:00:01Z"}`+"\n",
			)
			Expect(reader.TurnEnded(sessionID)).To(BeFalse())
		})

		It("skips untimed bookkeeping lines after the turn-end", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"file-history-snapshot"}`+"\n",
			)
			Expect(reader.TurnEnded(sessionID)).To(BeTrue())
		})

		It("is false when the transcript is absent", func() {
			Expect(reader.TurnEnded("99999999-9999-9999-9999-999999999999")).To(BeFalse())
		})
	})

	Describe("CompactionBoundaries", func() {
		It("counts only records that DECLARE the subtype", func() {
			// ⚠️ The marker string also occurs inside tool results and message text
			// that merely quote a compaction. Counting those fabricates the boundary
			// `post-compact` waits for, so only a TOP-LEVEL subtype counts.
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"compact_boundary","compactMetadata":{"preTokens":100}}`+"\n"+
					`{"type":"user","message":{"content":"we saw compact_boundary earlier"}}`+"\n"+
					`{"type":"user","toolUseResult":{"note":"compact_boundary"}}`+"\n"+
					`{"type":"system","subtype":"compact_boundary","compactMetadata":{"preTokens":200}}`+"\n",
			)
			count, ok := reader.CompactionBoundaries(sessionID)
			Expect(ok).To(BeTrue())
			Expect(count).To(Equal(2))
		})

		It("re-reads only when the file changed", func() {
			path := writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"compact_boundary"}`+"\n",
			)
			first, ok := reader.CompactionBoundaries(sessionID)
			Expect(ok).To(BeTrue())
			Expect(first).To(Equal(1))

			// An append moves size and mtime, so the cached count is invalidated.
			Expect(os.WriteFile(
				path,
				[]byte(`{"type":"system","subtype":"compact_boundary"}`+"\n"+
					`{"type":"system","subtype":"compact_boundary"}`+"\n"),
				0o600,
			)).To(Succeed())
			second, ok := reader.CompactionBoundaries(sessionID)
			Expect(ok).To(BeTrue())
			Expect(second).To(Equal(2))
		})

		It("is false when the transcript is absent", func() {
			_, ok := reader.CompactionBoundaries("99999999-9999-9999-9999-999999999999")
			Expect(ok).To(BeFalse())
		})
	})

	Describe("LastAssistantText", func() {
		It("TestTranscriptReaderLastAssistantText", func() {
			// ⚠️ The last assistant record is frequently NOT the last record in the
			// file: a `user` tool-result record follows it.
			writeTranscript(
				root,
				sessionID,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"closing: pick"}]}}`+"\n"+
					`{"type":"user","message":{"content":[{"type":"tool_result",`+
					`"tool_use_id":"tu-9","content":"ok"}]}}`+"\n",
			)
			text, ok := reader.LastAssistantText(sessionID)
			Expect(ok).To(BeTrue())
			Expect(text).To(Equal("closing: pick"))

			// Two assistant text blocks: the LAST one wins, not the first.
			writeTranscript(
				root,
				sessionID,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"first"}]}}`+"\n"+
					`{"type":"assistant","message":{"content":[{"type":"text","text":"second"}]}}`+"\n",
			)
			text, ok = reader.LastAssistantText(sessionID)
			Expect(ok).To(BeTrue())
			Expect(text).To(Equal("second"))

			// No assistant text at all is ("", false), never ("", true): an empty
			// result must not be readable as "the last block carries no closer".
			writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"content":"anything"}}`+"\n",
			)
			text, ok = reader.LastAssistantText(sessionID)
			Expect(ok).To(BeFalse())
			Expect(text).To(BeEmpty())

			text, ok = reader.LastAssistantText("99999999-9999-9999-9999-999999999999")
			Expect(ok).To(BeFalse())
			Expect(text).To(BeEmpty())
		})
	})

	Describe("PendingToolCall", func() {
		It("TestTranscriptReaderPendingToolCall", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"assistant","message":{"content":[{"type":"tool_use",`+
					`"id":"tu-1","name":"AskUserQuestion"}]}}`+"\n",
			)
			name, ok := reader.PendingToolCall(sessionID)
			Expect(ok).To(BeTrue())
			Expect(name).To(Equal("AskUserQuestion"))

			// A tool_result for the same call closes it.
			writeTranscript(
				root,
				sessionID,
				`{"type":"assistant","message":{"content":[{"type":"tool_use",`+
					`"id":"tu-1","name":"AskUserQuestion"}]}}`+"\n"+
					`{"type":"user","message":{"content":[{"type":"tool_result",`+
					`"tool_use_id":"tu-1"}]}}`+"\n",
			)
			name, ok = reader.PendingToolCall(sessionID)
			Expect(ok).To(BeFalse())
			Expect(name).To(BeEmpty())

			// ⚠️ An OLDER call's result must not clear a newer pending call.
			writeTranscript(
				root,
				sessionID,
				`{"type":"assistant","message":{"content":[{"type":"tool_use",`+
					`"id":"tu-1","name":"Bash"}]}}`+"\n"+
					`{"type":"assistant","message":{"content":[{"type":"tool_use",`+
					`"id":"tu-2","name":"AskUserQuestion"}]}}`+"\n"+
					`{"type":"user","message":{"content":[{"type":"tool_result",`+
					`"tool_use_id":"tu-1"}]}}`+"\n",
			)
			name, ok = reader.PendingToolCall(sessionID)
			Expect(ok).To(BeTrue())
			Expect(name).To(Equal("AskUserQuestion"))

			name, ok = reader.PendingToolCall("99999999-9999-9999-9999-999999999999")
			Expect(ok).To(BeFalse())
			Expect(name).To(BeEmpty())
		})
	})
})

var _ = Describe("recent tail cache", func() {
	const cacheSessionID = "22222222-3333-4444-5555-666666666666"

	var root string
	var concrete *transcriptReader

	BeforeEach(func() {
		root = GinkgoT().TempDir()
		cast, ok := NewTranscriptReader(root).(*transcriptReader)
		Expect(ok).To(BeTrue())
		concrete = cast
	})

	It("serves the same tail while the transcript is unchanged", func() {
		path := writeTranscript(root, cacheSessionID, "{\"type\":\"user\"}\n")

		first, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())
		second, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())

		Expect(second).To(Equal(first))
	})

	It("invalidates the cache when the transcript grows", func() {
		path := writeTranscript(root, cacheSessionID, "{\"type\":\"user\"}\n")
		_, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())

		Expect(os.WriteFile(
			path,
			[]byte("{\"type\":\"user\"}\n{\"type\":\"assistant\"}\n"),
			0o600,
		)).To(Succeed())

		grown, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())
		Expect(string(grown)).To(ContainSubstring(`"assistant"`))
	})

	It("keeps the cached tail a superset of a fresh read after the window rolls", func() {
		// ⚠️ readRecentTail stops on managerTailSpansWindow, so its result depends
		// on wall-clock as well as the file. The cache is safe only because a tail
		// read EARLIER spans a window that started earlier, making it a superset of
		// whatever a later read would return — which is what lets the window roll
		// without the cached answer going stale in the direction that matters.
		path := writeTranscript(
			root,
			cacheSessionID,
			"{\"type\":\"user\"}\n{\"type\":\"assistant\"}\n",
		)

		cached, ok := concrete.recentTail(path, 50*time.Millisecond)
		Expect(ok).To(BeTrue())

		// Let the window roll past the only records in the file.
		time.Sleep(150 * time.Millisecond)

		served, ok := concrete.recentTail(path, 50*time.Millisecond)
		Expect(ok).To(BeTrue())
		Expect(served).To(Equal(cached))

		fresh, ok := readRecentTail(path, 50*time.Millisecond)
		Expect(ok).To(BeTrue())
		// A fresh read at the rolled window is a SUFFIX of the cached one: the
		// cached tail still covers everything the window can still see, so serving
		// it cannot hide a record the caller would otherwise count.
		Expect(strings.HasSuffix(string(served), string(fresh))).To(BeTrue())
	})

	It("appends only the delta and equals a fresh read of the grown file", func() {
		path := writeTranscript(root, cacheSessionID, "{\"type\":\"user\"}\n")
		first, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())

		Expect(os.WriteFile(
			path,
			[]byte("{\"type\":\"user\"}\n{\"type\":\"assistant\"}\n"),
			0o600,
		)).To(Succeed())

		grown, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())
		fresh, ok := readRecentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())

		Expect(string(grown)).To(Equal(string(fresh)))
		Expect(len(grown)).To(BeNumerically(">", len(first)))
	})

	It("falls back to a full read when the transcript shrinks", func() {
		path := writeTranscript(
			root,
			cacheSessionID,
			"{\"type\":\"user\"}\n{\"type\":\"assistant\"}\n",
		)
		_, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())

		// A shrunk file is not an append: reading [cached.size, newSize) would be
		// nonsense, so the cache must fall back to a full read.
		Expect(os.WriteFile(path, []byte("{\"type\":\"user\"}\n"), 0o600)).To(Succeed())

		shrunk, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())
		Expect(string(shrunk)).NotTo(ContainSubstring("assistant"))
	})

	It("falls back to a full read when the file is rewritten larger in place", func() {
		// Growth alone is not proof of an append: an in-place rewrite keeps the
		// inode and can be larger. The boundary byte must still match, or the old
		// tail would be prepended to unrelated new bytes.
		path := writeTranscript(root, cacheSessionID, "aaaa\n")
		_, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())

		Expect(os.WriteFile(path, []byte("bbbbbbbbbb\n"), 0o600)).To(Succeed())

		rewritten, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())
		Expect(string(rewritten)).NotTo(ContainSubstring("aaaa"))
		Expect(string(rewritten)).To(ContainSubstring("bbbb"))
	})

	It("falls back to a full read when the file is replaced at the same path", func() {
		path := writeTranscript(root, cacheSessionID, "aaaa\n")
		_, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())

		// A rename installs a different inode at the same path.
		replacement := path + ".replacement"
		Expect(os.WriteFile(replacement, []byte("cccccccccc\n"), 0o600)).To(Succeed())
		Expect(os.Rename(replacement, path)).To(Succeed())

		replaced, ok := concrete.recentTail(path, managerStuckPermChannelWindow)
		Expect(ok).To(BeTrue())
		Expect(string(replaced)).NotTo(ContainSubstring("aaaa"))
		Expect(string(replaced)).To(ContainSubstring("cccc"))
	})
})

var _ = Describe("tail delta helpers", func() {
	It("reads exactly the requested byte range", func() {
		delta, ok := readTailDeltaFrom(bytes.NewReader([]byte("abcdef")), 2, 5)
		Expect(ok).To(BeTrue())
		Expect(string(delta)).To(Equal("cde"))
	})

	It("refuses a non-positive range", func() {
		_, ok := readTailDeltaFrom(bytes.NewReader([]byte("abcdef")), 4, 4)
		Expect(ok).To(BeFalse())
	})

	It("refuses a short read rather than advancing past unstored bytes", func() {
		// ⚠️ A single Read may return fewer bytes than asked with no error. Treating
		// that as success advanced the cached size past bytes never stored — a
		// permanent gap in the wake gate's view. A short reader must fall back.
		_, ok := readTailDeltaFrom(shortReaderAt{data: []byte("abcdef"), limit: 1}, 0, 6)
		Expect(ok).To(BeFalse())
	})

	It("appends in place while the buffer has capacity", func() {
		buf := make([]byte, 0, 64)
		buf = append(buf, []byte("head\n")...)
		base := &buf[0]

		grown, start := appendTailDelta(buf, 0, []byte("tail\n"))
		Expect(start).To(Equal(0))
		Expect(string(grown)).To(Equal("head\ntail\n"))
		// The retained window was not copied: the same backing array served it.
		Expect(&grown[0] == base).To(BeTrue())
	})

	It("compacts into a fresh buffer when it must grow", func() {
		buf := make([]byte, 0, 4)
		buf = append(buf, []byte("abcd")...)
		base := &buf[0]

		grown, start := appendTailDelta(buf, 0, []byte("ef"))
		Expect(start).To(Equal(0))
		Expect(string(grown)).To(Equal("abcdef"))
		// A fresh buffer keeps a tail already handed to a caller valid.
		Expect(&grown[0] == base).To(BeFalse())
	})

	It("appends in place after a compaction rather than copying every pass", func() {
		// ⚠️ A compaction that sized its buffer to exactly the retained bytes left
		// no headroom, so the NEXT pass compacted again — copying the retained
		// window on every pass, the very shape this fix removes.
		buf := make([]byte, 0, 4)
		buf = append(buf, []byte("abcd")...)
		buf, start := appendTailDelta(buf, 0, []byte("ef"))
		base := &buf[0]

		buf, start = appendTailDelta(buf, start, []byte("gh"))
		Expect(string(buf[start:])).To(Equal("abcdefgh"))
		Expect(&buf[0] == base).To(BeTrue())
	})

	It("trims from the front past the retained bound", func() {
		big := bytes.Repeat([]byte("a"), int(managerStuckReadMaxBytes))
		buf, start := appendTailDelta(nil, 0, big)
		Expect(int64(len(buf) - start)).To(Equal(managerStuckReadMaxBytes))

		buf, start = appendTailDelta(buf, start, []byte("b"))
		Expect(int64(len(buf) - start)).To(Equal(managerStuckReadMaxBytes))
		Expect(buf[len(buf)-1]).To(Equal(byte('b')))
	})
})

// shortReaderAt returns at most limit bytes per ReadAt call and reports io.EOF on
// the call that cannot fill the buffer — the shape a short Read takes in practice.
type shortReaderAt struct {
	data  []byte
	limit int
}

func (s shortReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n := len(p)
	if n > s.limit {
		n = s.limit
	}
	if remaining := int64(len(s.data)) - off; int64(n) > remaining {
		n = int(remaining)
	}
	copy(p, s.data[off:off+int64(n)])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
