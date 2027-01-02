// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// writeTranscript writes a transcript for sessionID under root/project/.
func writeTranscript(root string, sessionID string, content string) string {
	dir := filepath.Join(root, "project-"+sessionID[:8])
	Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
	path := filepath.Join(dir, sessionID+".jsonl")
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	stampModTime(dir)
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

	Describe("Path through the cached Paths map", func() {
		It("lists the project folders once across repeated Path and ModifiedAt calls", func() {
			// ⚠️ The compact trio's 2 s gate calls ModifiedAt, which calls Path. A
			// per-call glob listed every project folder on every tick — 0.66 s in
			// the 2026-12-26 60 s profile while a compact-trio sequence was live.
			// Path must answer from the cached Paths set, so the project-folder
			// listing happens once and never again while the tree is unchanged.
			path := writeTranscript(root, sessionID, "{}\n")
			concrete, ok := reader.(*transcriptReader)
			Expect(ok).To(BeTrue())
			listings := 0
			realGlob := concrete.globPaths
			concrete.globPaths = func(pattern string) ([]string, error) {
				listings++
				return realGlob(pattern)
			}

			for i := 0; i < 5; i++ {
				Expect(reader.Path(sessionID)).To(Equal(path))
				modified, modifiedOK := reader.ModifiedAt(sessionID)
				Expect(modifiedOK).To(BeTrue())
				Expect(modified).NotTo(BeZero())
			}
			Expect(listings).To(Equal(1),
				"repeated Path/ModifiedAt calls must list the project folders once, not per call")
		})

		It("finds a transcript created after the cache was warmed", func() {
			first := writeTranscript(root, sessionID, "{}\n")
			Expect(reader.Path(sessionID)).To(Equal(first))

			// A NEW session in the SAME project directory: only the directory's
			// mtime moves, not the root's.
			otherID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			sameDir := filepath.Join(filepath.Dir(first), otherID+".jsonl")
			Expect(os.WriteFile(sameDir, []byte("{}\n"), 0o600)).To(Succeed())
			Expect(reader.Path(otherID)).To(Equal(sameDir))

			// A session in a NEW project directory.
			thirdID := "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
			third := writeTranscript(root, thirdID, "{}\n")
			Expect(reader.Path(thirdID)).To(Equal(third))
		})

		It("reports a missing transcript as missing and drops a removed one", func() {
			missing := "99999999-9999-9999-9999-999999999999"
			Expect(reader.Path(missing)).To(BeEmpty())
			_, ok := reader.ModifiedAt(missing)
			Expect(ok).To(BeFalse())

			path := writeTranscript(root, sessionID, "{}\n")
			Expect(reader.Path(sessionID)).To(Equal(path))
			Expect(os.Remove(path)).To(Succeed())
			Expect(reader.Path(sessionID)).To(BeEmpty())
			_, ok = reader.ModifiedAt(sessionID)
			Expect(ok).To(BeFalse())
		})

		It("reads the modified time fresh after the transcript changes", func() {
			path := writeTranscript(root, sessionID, "{}\n")
			first, ok := reader.ModifiedAt(sessionID)
			Expect(ok).To(BeTrue())

			later := time.Now().Add(5 * time.Minute).Truncate(time.Second)
			Expect(os.Chtimes(path, later, later)).To(Succeed())

			second, ok := reader.ModifiedAt(sessionID)
			Expect(ok).To(BeTrue())
			Expect(second).To(BeTemporally("==", later))
			Expect(second.After(first)).To(BeTrue())
		})

		It("picks the newest transcript when a session has two", func() {
			older := writeTranscript(root, sessionID, "{}\n")
			rotatedDir := filepath.Join(root, "project-rotated")
			Expect(os.MkdirAll(rotatedDir, 0o750)).To(Succeed())
			newer := filepath.Join(rotatedDir, sessionID+".jsonl")
			Expect(os.WriteFile(newer, []byte("{}\n"), 0o600)).To(Succeed())
			future := time.Now().Add(time.Minute)
			Expect(os.Chtimes(newer, future, future)).To(Succeed())

			Expect(reader.Path(sessionID)).To(Equal(newer))
			Expect(reader.Path(sessionID)).NotTo(Equal(older))
		})

		It("re-picks the newest of two transcripts after an in-place mtime change", func() {
			// ⚠️ An in-place mtime change moves no project-directory mtime, so the
			// cached winner alone would stay stale. Path must re-rank the cached
			// candidate paths on fresh mtimes.
			older := writeTranscript(root, sessionID, "{}\n")
			rotatedDir := filepath.Join(root, "project-rotated")
			Expect(os.MkdirAll(rotatedDir, 0o750)).To(Succeed())
			newer := filepath.Join(rotatedDir, sessionID+".jsonl")
			Expect(os.WriteFile(newer, []byte("{}\n"), 0o600)).To(Succeed())
			future := time.Now().Add(time.Minute)
			Expect(os.Chtimes(newer, future, future)).To(Succeed())
			Expect(reader.Path(sessionID)).To(Equal(newer))

			later := time.Now().Add(2 * time.Minute).Truncate(time.Second)
			Expect(os.Chtimes(older, later, later)).To(Succeed())
			Expect(reader.Path(sessionID)).To(Equal(older))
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

		It("answers an unchanged project-directory set from the cache, without re-walking", func() {
			writeTranscript(root, sessionID, "{}\n")
			_, walksBefore := transcriptPathsCacheCounts()
			hitsBefore, _ := transcriptPathsCacheCounts()

			first := reader.Paths()
			_, walksAfterFirst := transcriptPathsCacheCounts()
			Expect(walksAfterFirst-walksBefore).To(Equal(int64(1)), "the first call must walk")

			second := reader.Paths()
			hitsAfterSecond, walksAfterSecond := transcriptPathsCacheCounts()
			Expect(
				walksAfterSecond,
			).To(Equal(walksAfterFirst), "an unchanged tree must not re-glob")
			Expect(hitsAfterSecond-hitsBefore).To(Equal(int64(1)), "the second call must be a hit")
			Expect(second).To(Equal(first))
		})

		It("returns a session created inside an EXISTING project directory", func() {
			existing := writeTranscript(root, sessionID, "{}\n")
			Expect(reader.Paths()[sessionID]).To(Equal(existing))
			_, walksBefore := transcriptPathsCacheCounts()

			// ⚠️ A NEW session in the SAME project directory. The root's mtime does
			// not move for this — only the directory's does — which is exactly why a
			// root-mtime cache would drop it.
			otherID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			other := filepath.Join(filepath.Dir(existing), otherID+".jsonl")
			Expect(os.WriteFile(other, []byte("{}\n"), 0o600)).To(Succeed())

			paths := reader.Paths()
			Expect(paths[otherID]).To(
				Equal(other),
				"a new session in an existing project must not be dropped",
			)
			_, walksAfter := transcriptPathsCacheCounts()
			Expect(walksAfter-walksBefore).To(Equal(int64(1)), "the new entry must force a walk")
		})

		It("drops a session whose transcript was removed from a project directory", func() {
			path := writeTranscript(root, sessionID, "{}\n")
			Expect(reader.Paths()[sessionID]).To(Equal(path))
			Expect(os.Remove(path)).To(Succeed())
			Expect(reader.Paths()).NotTo(HaveKey(sessionID))
		})

		It("does not cache a walk over a missing root", func() {
			missingRoot := filepath.Join(root, "absent")
			missingReader := NewTranscriptReader(missingRoot)
			Expect(missingReader.Paths()).To(BeEmpty())

			projectDir := filepath.Join(missingRoot, "project")
			Expect(os.MkdirAll(projectDir, 0o750)).To(Succeed())
			Expect(
				os.WriteFile(filepath.Join(projectDir, sessionID+".jsonl"), []byte("{}\n"), 0o600),
			).To(Succeed())

			Expect(missingReader.Paths()).To(HaveKey(sessionID))
		})

		It(
			"serves the cached path set within the stat-cache TTL and re-validates after it",
			func() {
				now := libtime.DateTime(time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC))
				clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
					return now
				})
				cachedReader := NewTranscriptReaderWithStatCache(root, clock)
				first := writeTranscript(root, sessionID, "{}\n")
				Expect(cachedReader.Paths()[sessionID]).To(Equal(first))

				otherID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
				other := filepath.Join(filepath.Dir(first), otherID+".jsonl")
				Expect(os.WriteFile(other, []byte("{}\n"), 0o600)).To(Succeed())
				Expect(cachedReader.Paths()).NotTo(
					HaveKey(otherID),
					"the TTL must serve the cached path set inside the window",
				)

				now = now.Add(libtime.Duration(3 * time.Second))
				Expect(cachedReader.Paths()[otherID]).To(
					Equal(other),
					"the path set must re-validate after the TTL",
				)
			},
		)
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

		// ⚠️ The bare text `/compact` also occurs in prose — the prepare-compact
		// prompt says "Pre-`/compact` checkpoint" — so a plain substring match
		// proved a `/compact` that was never typed. Measured 2026-12-29: 16 runs
		// logged `action=send command=/compact` with no `/compact` command record
		// in the transcript.
		It("does not treat prose quoting a slash command as delivery", func() {
			writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":[{"type":"text",`+
					`"text":"Pre-`+"`"+`/compact`+"`"+` checkpoint. Syncs vault progress"}]}}`+"\n")
			Expect(reader.HoldsLine(sessionID, "/compact", nil)).To(BeFalse())
		})

		It("finds a slash command's own command record as delivery", func() {
			writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":"<command-name>/compact</command-name>\n`+
					`            <command-message>compact</command-message>"}}`+"\n")
			Expect(reader.HoldsLine(sessionID, "/compact", nil)).To(BeTrue())
		})

		It("scans an already-resolved path directly without re-resolving it", func() {
			path := writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"content":"Operator answer, via attention board: allow [abc]"}}`+"\n",
			)
			cast, ok := reader.(*transcriptReader)
			Expect(ok).To(BeTrue())
			zero := int64(0)
			Expect(
				cast.HoldsLineAt(path, "Operator answer, via attention board: allow [abc]", &zero),
			).To(BeTrue())
			Expect(cast.HoldsLineAt(path, "a line that is not there", &zero)).To(BeFalse())
			Expect(cast.HoldsLineAt("", "anything", &zero)).To(BeFalse())
			Expect(
				cast.HoldsLineAt(filepath.Join(root, "missing.jsonl"), "anything", &zero),
			).To(BeFalse())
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

	Describe("CommandTurnCompleted", func() {
		It("accepts a compact_boundary as /compact's completion record", func() {
			// `/compact` is a local command and emits no turn_duration: the
			// compact_boundary is its completion record (9b4cdc8c: /compact
			// 00:58:16Z, compact_boundary 00:59:07Z, no turn_duration).
			writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`+"\n"+
					`{"type":"system","subtype":"compact_boundary"}`+"\n",
			)
			Expect(reader.CommandTurnCompleted(sessionID, "/compact", nil)).To(BeTrue())
		})

		It("finds the completion record when the turn is larger than the scan cap", func() {
			// The command record sits at the start of the turn and the completion
			// 17 MiB later: a fixed window over the turn would drop one of them.
			pad := strings.Repeat("x", 17*1024*1024)
			prefix := `{"type":"user"}` + "\n"
			writeTranscript(root, sessionID,
				prefix+
					`{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}`+"\n"+
					`{"type":"assistant","message":{"content":[{"type":"text","text":"`+pad+`"}]}}`+"\n"+
					`{"type":"system","subtype":"turn_duration"}`+"\n")
			mark := int64(len(prefix))
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", &mark),
			).To(BeTrue())
		})

		It("reads only the bytes appended since the last poll", func() {
			path := writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}`+"\n",
			)
			cast, ok := reader.(*transcriptReader)
			Expect(ok).To(BeTrue())
			var read int64
			real := cast.readDelta
			cast.readDelta = func(path string, from, to int64) ([]byte, bool) {
				read += to - from
				return real(path, from, to)
			}
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", nil),
			).To(BeFalse())
			first := read
			Expect(first).To(BeNumerically(">", 0))

			// An unchanged transcript is not read again.
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", nil),
			).To(BeFalse())
			Expect(read).To(Equal(first))

			// The completion is found from the appended bytes alone.
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			Expect(err).NotTo(HaveOccurred())
			_, err = file.WriteString("{\"type\":\"system\",\"subtype\":\"turn_duration\"}\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(file.Close()).To(Succeed())
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", nil),
			).To(BeTrue())
			Expect(read - first).To(BeNumerically("<", 1024))
		})

		It("accepts a compact_boundary only for /compact", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}`+"\n"+
					`{"type":"system","subtype":"compact_boundary"}`+"\n",
			)
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", nil),
			).To(BeFalse())
		})

		It("reads the narrow tail when the transcript shrank below the mark", func() {
			// The transcript was replaced or rotated: the mark belongs to another
			// file, so the narrow tail is read instead of an empty window.
			writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}`+"\n"+
					`{"type":"system","subtype":"turn_duration"}`+"\n",
			)
			mark := int64(1 << 20)
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", &mark),
			).To(BeTrue())
		})

		It("does not count a command turn recorded before the byte mark", func() {
			// The earlier attempt's command record and turn_duration sit just
			// before the mark; the read must start AT the mark, not in the 4 KiB
			// backup window, or that earlier turn would satisfy this gate.
			before := `{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}` + "\n" +
				`{"type":"system","subtype":"turn_duration"}` + "\n"
			after := `{"type":"system","subtype":"turn_duration"}` + "\n"
			writeTranscript(root, sessionID, before+after)
			mark := int64(len(before))
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", &mark),
			).To(BeFalse())
		})

		It("counts a command turn recorded after the byte mark", func() {
			before := `{"type":"user"}` + "\n"
			after := `{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}` + "\n" +
				`{"type":"system","subtype":"turn_duration"}` + "\n"
			writeTranscript(root, sessionID, before+after)
			mark := int64(len(before))
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", &mark),
			).To(BeTrue())
		})

		It("reports false while the command's turn is still running", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}`+"\n",
			)
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", nil),
			).To(BeFalse())
		})

		It("reports true once the command's own turn has ended", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}`+"\n"+
					`{"type":"assistant","message":{"content":[{"type":"text","text":"working"}]}}`+"\n"+
					`{"type":"system","subtype":"turn_duration"}`+"\n",
			)
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", nil),
			).To(BeTrue())
		})

		It("does not count a turn end that precedes the command's own record", func() {
			writeTranscript(root, sessionID,
				`{"type":"system","subtype":"turn_duration"}`+"\n"+
					`{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}`+"\n")
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", nil),
			).To(BeFalse())
		})

		It("ignores the command's name quoted inside a tool result", func() {
			writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":[{"type":"tool_result",`+
					`"content":"<command-name>/vault-cli:prepare-compact</command-name>"}]}}`+"\n"+
					`{"type":"system","subtype":"turn_duration"}`+"\n")
			Expect(
				reader.CommandTurnCompleted(sessionID, "/vault-cli:prepare-compact", nil),
			).To(BeFalse())
		})

		It("reports false when the transcript is absent", func() {
			Expect(
				reader.CommandTurnCompleted(
					"99999999-9999-9999-9999-999999999999", "/compact", nil,
				),
			).To(BeFalse())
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

		It("scans an unchanged transcript once across repeated gate-evidence reads", func() {
			// ⚠️ The wake pass calls GateEvidence once per manager per pass. Measured
			// 2026-12-09 on v0.133.0: gatereads_s was 99.9 % of the transcript arm and
			// 88.2 % of a 2.467 s pass, and every pass re-read the tail. This spec is
			// the proof that an unchanged transcript now costs a Stat, not a read.
			writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":"something else"}}`+"\n")
			concrete, ok := reader.(*transcriptReader)
			Expect(ok).To(BeTrue())
			scans := 0
			countScans(concrete, &scans)
			path := concrete.Path(sessionID)
			Expect(path).NotTo(BeEmpty())

			for i := 0; i < 5; i++ {
				Expect(reader.GateEvidence(path)).NotTo(BeZero())
			}
			Expect(scans).To(Equal(1))
		})

		It("re-reads gate evidence once the transcript grows", func() {
			// The cache is keyed on (size, mtime); an append must invalidate it or a
			// closer that arrived after the last pass would never be seen.
			writeTranscript(root, sessionID,
				`{"type":"user","message":{"content":"first"}}`+"\n")
			concrete, ok := reader.(*transcriptReader)
			Expect(ok).To(BeTrue())
			scans := 0
			countScans(concrete, &scans)
			path := concrete.Path(sessionID)

			first := reader.GateEvidence(path)
			Expect(scans).To(Equal(1))

			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			Expect(err).NotTo(HaveOccurred())
			_, err = f.WriteString(
				`{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}` + "\n",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(f.Close()).To(Succeed())

			second := reader.GateEvidence(path)
			Expect(scans).To(Equal(2))
			Expect(second.LastAssistantText).NotTo(Equal(first.LastAssistantText))
		})

		It(
			"keeps a whole wake pass cached when the pass touches more paths than the old cap",
			func() {
				// ⚠️ The cap must exceed the touched-per-pass population, or the cache
				// evicts its own writes and every session pays the tail read every pass.
				// Measured 2026-12-10 on v0.137.1: touched_per_pass 322 against a cap of
				// 64, and `readTranscriptWindow` read 8.81 GB / 11.39 % flat over 19 m.
				concrete, ok := reader.(*transcriptReader)
				Expect(ok).To(BeTrue())
				scans := 0
				countScans(concrete, &scans)

				// 80 is above the old 64 cap and below the new one, so the second pass
				// discriminates: every path must hit, not just the last 64 written.
				const passSize = 80
				paths := make([]string, 0, passSize)
				for i := 0; i < passSize; i++ {
					paths = append(paths, writeTranscript(
						root,
						fmt.Sprintf("%08d-2222-3333-4444-555555555555", i),
						`{"type":"user","message":{"content":"x"}}`+"\n",
					))
				}

				for _, path := range paths {
					Expect(reader.GateEvidence(path)).NotTo(BeZero())
				}
				Expect(scans).To(Equal(passSize))

				for _, path := range paths {
					Expect(reader.GateEvidence(path)).NotTo(BeZero())
				}
				Expect(scans).To(Equal(passSize))
			},
		)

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

	Describe("AtPrompt", func() {
		It("is true when the last turn-boundary record is turn_duration", func() {
			writeTranscript(root, sessionID,
				`{"type":"assistant","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:01Z"}`+"\n")
			Expect(reader.AtPrompt(sessionID)).To(BeTrue())
		})

		It("skips bookkeeping records after the turn end", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"system","subtype":"away_summary","timestamp":"2026-11-13T10:00:05Z"}`+"\n"+
					`{"type":"pr-link","timestamp":"2026-11-13T10:00:06Z"}`+"\n"+
					`{"type":"attachment","timestamp":"2026-11-13T10:00:07Z"}`+"\n",
			)
			Expect(reader.AtPrompt(sessionID)).To(BeTrue())
		})

		It("is false when a turn is open", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"user","timestamp":"2026-11-13T10:00:05Z"}`+"\n"+
					`{"type":"assistant","timestamp":"2026-11-13T10:00:06Z"}`+"\n",
			)
			Expect(reader.AtPrompt(sessionID)).To(BeFalse())
		})

		It("is false when a stop hook continued the turn", func() {
			writeTranscript(root, sessionID,
				`{"type":"assistant","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"user","timestamp":"2026-11-13T10:00:01Z"}`+"\n"+
					`{"type":"system","subtype":"stop_hook_summary","timestamp":"2026-11-13T10:00:02Z"}`+"\n")
			Expect(reader.AtPrompt(sessionID)).To(BeFalse())
		})

		It("is false when the transcript is absent", func() {
			Expect(reader.AtPrompt("99999999-9999-9999-9999-999999999999")).To(BeFalse())
		})

		It("skips local-command meta user records after the turn end", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"user","isMeta":true,"timestamp":"2026-11-13T10:00:05Z","message":{"content":"<local-command-caveat>The command below was run directly</local-command-caveat>"}}`+"\n"+
					`{"type":"user","timestamp":"2026-11-13T10:00:06Z","message":{"content":"<command-name>/compact</command-name>"}}`+"\n"+
					`{"type":"user","timestamp":"2026-11-13T10:00:07Z","message":{"content":"<local-command-stdout>Compacted</local-command-stdout>"}}`+"\n",
			)
			Expect(reader.AtPrompt(sessionID)).To(BeTrue())
		})

		It("treats a system-reminder user record as turn activity", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"user","isMeta":true,"timestamp":"2026-11-13T10:00:05Z","message":{"content":"<system-reminder>scheduled prompt</system-reminder>"}}`+"\n",
			)
			Expect(reader.AtPrompt(sessionID)).To(BeFalse())
		})

		It("is false when the last record is torn", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"assistant","timestamp":"2026-11-13T10:00:05Z"`+"\n",
			)
			Expect(reader.AtPrompt(sessionID)).To(BeFalse())
		})

		It("skips an untimed user or assistant record", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"assistant"}`+"\n",
			)
			Expect(reader.AtPrompt(sessionID)).To(BeTrue())
		})

		It("is true when stop_hook_summary follows turn_duration", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"system","subtype":"stop_hook_summary","timestamp":"2026-11-13T10:00:01Z"}`+"\n",
			)
			Expect(reader.AtPrompt(sessionID)).To(BeTrue())
		})

		It("is false when the turn_duration is pushed out of the tail window", func() {
			writeTranscript(
				root,
				sessionID,
				`{"type":"system","subtype":"turn_duration","timestamp":"2026-11-13T10:00:00Z"}`+"\n"+
					`{"type":"system","subtype":"away_summary","timestamp":"2026-11-13T10:00:05Z","content":"`+
					strings.Repeat(
						"x",
						transcriptReaderTurnEndTailBytes+1024,
					)+`"}`+"\n",
			)
			Expect(reader.AtPrompt(sessionID)).To(BeFalse())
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

	// ⚠️ These pin the prefiltered, one-pass closer-tail decode against the
	// semantics the two separate readers documented. The prefilter skips lines
	// by BYTES and the block struct drops `content`, so every shape below is a
	// way that could silently change a closer without any test failing on the
	// happy path.
	Describe("closer-tail decode", func() {
		It("reads both facts from one pass, agreeing with the per-fact readers", func() {
			tail := strings.Join([]string{
				`{"type":"system","subtype":"hook","content":"no closer bytes here"}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"first"}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu-1","name":"Bash"}]}}`,
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-1",` +
					`"content":[{"type":"text","text":"tool output that must not become the closer"}]}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"closing: pick"},` +
					`{"type":"tool_use","id":"tu-2","name":"AskUserQuestion"}]}}`,
				// ⚠️ An OLDER call's result must not clear the newer pending slot.
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-1"}]}}`,
			}, "\n")

			facts := closerTailFromTail([]byte(tail))
			Expect(facts.AssistantTextKnown).To(BeTrue())
			Expect(facts.LastAssistantText).To(Equal("closing: pick"))
			Expect(facts.PendingToolKnown).To(BeTrue())
			Expect(facts.PendingToolCall).To(Equal("AskUserQuestion"))

			text, textOK := lastAssistantTextFromTail([]byte(tail))
			Expect(text).To(Equal(facts.LastAssistantText))
			Expect(textOK).To(Equal(facts.AssistantTextKnown))
			name, nameOK := pendingToolCallFromTail([]byte(tail))
			Expect(name).To(Equal(facts.PendingToolCall))
			Expect(nameOK).To(Equal(facts.PendingToolKnown))
		})

		It("feeds GateEvidence the same facts as the per-fact readers", func() {
			path := writeTranscript(
				root,
				sessionID,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"closing: pick"},`+
					`{"type":"tool_use","id":"tu-2","name":"AskUserQuestion"}]}}`+"\n",
			)
			evidence := reader.GateEvidence(path)
			Expect(evidence.AssistantTextKnown).To(BeTrue())
			Expect(evidence.LastAssistantText).To(Equal("closing: pick"))
			Expect(evidence.PendingToolKnown).To(BeTrue())
			Expect(evidence.PendingToolCall).To(Equal("AskUserQuestion"))
		})

		It("ignores a line the prefilter lets through but that holds no closer block", func() {
			// `"assistant"` appears as a subtype, so the line passes the byte
			// prefilter — but it is a `system` record with no message, so it
			// contributes nothing.
			tail := strings.Join([]string{
				`{"type":"system","subtype":"assistant","text":"a system record naming the type"}`,
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-7"}]}}`,
			}, "\n")
			facts := closerTailFromTail([]byte(tail))
			Expect(facts.AssistantTextKnown).To(BeFalse())
			Expect(facts.PendingToolKnown).To(BeFalse())
		})

		It("clears the pending slot without reading the tool result's output", func() {
			// The block struct drops `content`, so a tool_result's payload is never
			// copied — but the slot must still close on its tool_use_id.
			big := strings.Repeat("x", 4096)
			tail := strings.Join([]string{
				`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu-1","name":"Bash"}]}}`,
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-1",` +
					`"is_error":true,"content":"` + big + `"}]}}`,
			}, "\n")
			facts := closerTailFromTail([]byte(tail))
			Expect(facts.PendingToolKnown).To(BeFalse())
			Expect(facts.PendingToolCall).To(BeEmpty())
			Expect(facts.AssistantTextKnown).To(BeFalse())
		})

		It("treats a bare-string content as holding no closer block", func() {
			facts := closerTailFromTail(
				[]byte(`{"type":"assistant","message":{"content":"just a string"}}`),
			)
			Expect(facts.AssistantTextKnown).To(BeFalse())
			Expect(facts.PendingToolKnown).To(BeFalse())
		})

		It("rejects a text block on a non-assistant record", func() {
			// ⚠️ The record carries a `tool_result` block so the line passes the
			// byte prefilter; its `text` block must still be ignored, because only
			// an assistant record can carry the closer.
			tail := `{"type":"user","message":{"content":[{"type":"text","text":"user said"},` +
				`{"type":"tool_result","tool_use_id":"tu-1"}]}}`
			facts := closerTailFromTail([]byte(tail))
			Expect(facts.AssistantTextKnown).To(BeFalse())
			Expect(facts.LastAssistantText).To(BeEmpty())
		})

		// ⚠️ The oracle is the pre-prefilter implementation, kept verbatim below.
		// The pinning Its above name shapes a human thought of; this compares the
		// new decode against the old one over shapes nobody named, which is what
		// makes the equivalence claim evidence rather than assertion.
		//
		// The new decode is deliberately MORE lenient on fields it no longer reads
		// (`is_error` typing, a block's `content`), so no shape here malforms one of
		// those — a transcript cannot produce it.
		It("agrees with the pre-prefilter implementation on every transcript shape", func() {
			shapes := []struct {
				name string
				tail string
			}{
				{"assistant text then a user tool_result", strings.Join([]string{
					`{"type":"assistant","message":{"content":[{"type":"text","text":"closing: pick"}]}}`,
					`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-9"}]}}`,
				}, "\n")},
				{"two calls, the older result must not clear the newer", strings.Join([]string{
					`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu-1","name":"Bash"}]}}`,
					`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu-2","name":"AskUserQuestion"}]}}`,
					`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-1"}]}}`,
				}, "\n")},
				{"text and tool_use in one record, then its result", strings.Join([]string{
					`{"type":"assistant","message":{"content":[{"type":"text","text":"a"},` +
						`{"type":"tool_use","id":"tu-3","name":"Bash"}]}}`,
					`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-3"}]}}`,
				}, "\n")},
				{"a non-assistant text block", `{"type":"user","message":{"content":[` +
					`{"type":"text","text":"user said"},{"type":"tool_result","tool_use_id":"tu-1"}]}}`},
				{
					"nested tool output holding a text block",
					`{"type":"user","message":{"content":[` +
						`{"type":"tool_result","tool_use_id":"tu-1","content":[{"type":"text","text":"out"}]}]}}`,
				},
				{"an empty text block after a non-empty one", strings.Join([]string{
					`{"type":"assistant","message":{"content":[{"type":"text","text":"kept"}]}}`,
					`{"type":"assistant","message":{"content":[{"type":"text","text":""}]}}`,
				}, "\n")},
				{"message null", `{"type":"assistant","message":null}`},
				{"empty content array", `{"type":"assistant","message":{"content":[]}}`},
				{"object content", `{"type":"assistant","message":{"content":{}}}`},
				{
					"bare string content",
					`{"type":"assistant","message":{"content":"just a string"}}`,
				},
				{"malformed block id", `{"type":"assistant","message":{"content":[` +
					`{"type":"tool_use","id":5,"name":"Bash"}]}}`},
				{"pretty-printed spacing", `{ "type" : "assistant" , "message" : { "content" : [ ` +
					`{ "type" : "text" , "text" : "spaced" } ] } }`},
				{
					"crlf endings",
					`{"type":"assistant","message":{"content":[{"type":"text","text":"crlf"}]}}` +
						"\r\n" +
						`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-1"}]}}` +
						"\r\n",
				},
				{"a system record naming the type", `{"type":"system","subtype":"assistant"}`},
				{"a torn trailing line", `{"type":"assistant","message":{"content":[` +
					`{"type":"text","text":"ok"}]}}` + "\n" + `{"type":"assistant","mess`},
			}
			for _, shape := range shapes {
				facts := closerTailFromTail([]byte(shape.tail))
				text, textOK := legacyLastAssistantTextFromTail([]byte(shape.tail))
				name, nameOK := legacyPendingToolCallFromTail([]byte(shape.tail))
				Expect(facts.LastAssistantText).To(Equal(text), shape.name)
				Expect(facts.AssistantTextKnown).To(Equal(textOK), shape.name)
				Expect(facts.PendingToolCall).To(Equal(name), shape.name)
				Expect(facts.PendingToolKnown).To(Equal(nameOK), shape.name)
			}
		})
	})

	// ⚠️ walkTranscriptLines replaced bytes.Split only to drop the per-line slice
	// header, so the ONE thing that can silently regress is its line set: a
	// dropped unterminated final line, or a CRLF line cut one byte off, changes a
	// closer with no other test failing. The oracle is bytes.Split itself — the
	// call the walk replaced — not a restatement of what the walk does.
	Describe("closer-tail line walk", func() {
		It("visits exactly the lines bytes.Split visits", func() {
			shapes := []struct {
				name string
				tail string
			}{
				{"empty tail", ""},
				{"one unterminated line", "a"},
				{"one terminated line", "a\n"},
				{"trailing blank line", "a\n\n"},
				{"no trailing newline", "a\nb"},
				{"torn final line, no trailing newline", "a\nb\n{\"type\":\"assis"},
				{"crlf endings", "a\r\nb\r\n"},
				{"crlf, no trailing newline", "a\r\nb"},
				{"lone cr", "a\rb"},
				{"only newlines", "\n\n\n"},
			}
			for _, shape := range shapes {
				var visited [][]byte
				walkTranscriptLines([]byte(shape.tail), func(line []byte) {
					visited = append(visited, line)
				})
				want := bytes.Split([]byte(shape.tail), []byte("\n"))
				Expect(visited).To(HaveLen(len(want)), shape.name)
				for i := range want {
					Expect(visited[i]).To(Equal(want[i]), "%s: line %d", shape.name, i)
				}
			}
		})

		It("reads a closer out of an unterminated final line", func() {
			// ⚠️ The behavioural half of the pin above: a walk that stopped at the
			// last separator would still pass every terminated-line shape, and
			// would report this transcript as carrying no pending call.
			tail := `{"type":"assistant","message":{"content":[{"type":"text","text":"closing: pick"}]}}` +
				"\n" +
				`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu-9","name":"Bash"}]}}`
			facts := closerTailFromTail([]byte(tail))
			Expect(facts.AssistantTextKnown).To(BeTrue())
			Expect(facts.LastAssistantText).To(Equal("closing: pick"))
			Expect(facts.PendingToolKnown).To(BeTrue())
			Expect(facts.PendingToolCall).To(Equal("Bash"))
		})
	})
})

// legacyLastAssistantTextFromTail is the pre-prefilter implementation, kept
// verbatim as the differential oracle for closerTailFromTail. Do not "improve"
// it — its whole value is being the code the change replaced.
func legacyLastAssistantTextFromTail(tail []byte) (string, bool) {
	text := ""
	found := false
	for _, line := range bytes.Split(tail, []byte("\n")) {
		record, ok := decodeTranscriptRecord(line)
		if !ok || record.Type != "assistant" || record.Message == nil {
			continue
		}
		for _, block := range transcriptContentBlocks(record.Message.Content) {
			if block.Type == "text" && block.Text != "" {
				text = block.Text
				found = true
			}
		}
	}
	return text, found
}

// legacyPendingToolCallFromTail is the pre-prefilter implementation, kept
// verbatim as the differential oracle for closerTailFromTail.
func legacyPendingToolCallFromTail(tail []byte) (string, bool) {
	pending := false
	pendingID := ""
	pendingName := ""
	for _, line := range bytes.Split(tail, []byte("\n")) {
		record, ok := decodeTranscriptRecord(line)
		if !ok || record.Message == nil {
			continue
		}
		for _, block := range transcriptContentBlocks(record.Message.Content) {
			switch block.Type {
			case "tool_use":
				pendingID = block.ID
				pendingName = block.Name
				pending = true
			case "tool_result":
				if pending && block.ToolUseID == pendingID {
					pending = false
					pendingID = ""
					pendingName = ""
				}
			}
		}
	}
	return pendingName, pending
}

var _ = Describe("channel abort facts cache", func() {
	const cacheSessionID = "22222222-3333-4444-5555-666666666666"

	var root string
	var concrete *transcriptReader

	BeforeEach(func() {
		root = GinkgoT().TempDir()
		cast, ok := NewTranscriptReader(root).(*transcriptReader)
		Expect(ok).To(BeTrue())
		concrete = cast
	})

	// channelAbortLine renders one tool_result record carrying the closed-channel
	// wording at a fixed stamp.
	channelAbortLine := func(stamp string) string {
		return `{"type":"user","timestamp":"` + stamp + `","message":{"content":[` +
			`{"type":"tool_result","is_error":true,"content":` +
			`"Tool permission request failed: AbortError: Stream closed"}]}}` + "\n"
	}
	plainLine := func(stamp string) string {
		return `{"type":"assistant","timestamp":"` + stamp + `","message":{"content":` +
			`[{"type":"text","text":"working"}]}}` + "\n"
	}

	It("serves the same facts while the transcript is unchanged", func() {
		path := writeTranscript(root, cacheSessionID, channelAbortLine("2026-11-19T12:00:00Z"))

		first, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(first.AnchorFound).To(BeTrue())
		Expect(first.Aborts).To(HaveLen(1))
		second, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		Expect(second.Aborts).To(Equal(first.Aborts))
		Expect(second.Anchor).To(Equal(first.Anchor))
	})

	It("scans only the appended delta and equals a fresh scan of the grown file", func() {
		first := channelAbortLine("2026-11-19T12:00:00Z")
		path := writeTranscript(root, cacheSessionID, first)
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		Expect(os.WriteFile(
			path,
			[]byte(first+channelAbortLine("2026-11-19T12:01:00Z")),
			0o600,
		)).To(Succeed())

		grown, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		fresh, _ := managerScanChannelAborts(
			managerChannelAbortFacts{},
			[]byte(first+channelAbortLine("2026-11-19T12:01:00Z")),
			managerStuckPermChannelWindow,
		)

		Expect(grown.Aborts).To(Equal(fresh.Aborts))
		Expect(grown.Anchor).To(Equal(fresh.Anchor))
		Expect(grown.Aborts).To(HaveLen(2))
	})

	It("reads only the appended range when the transcript grows", func() {
		first := channelAbortLine("2026-11-19T12:00:00Z")
		path := writeTranscript(root, cacheSessionID, first)
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		var ranges [][2]int64
		concrete.readDelta = func(_ string, from int64, to int64) ([]byte, bool) {
			ranges = append(ranges, [2]int64{from, to})
			return readTailDelta(path, from, to)
		}

		Expect(os.WriteFile(
			path,
			[]byte(first+channelAbortLine("2026-11-19T12:01:00Z")),
			0o600,
		)).To(Succeed())
		_, ok = concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		// ⚠️ Without the seam, a regression to an unconditional full scan passes
		// every other spec in this block — the facts come out identical.
		Expect(ranges).To(HaveLen(1))
		Expect(ranges[0][0]).To(Equal(int64(len(first))))
	})

	It("folds a delta larger than one read bound in chunks instead of rescanning", func() {
		// ⚠️ Measured 2026-12-08 on v0.131.0: the manager transcripts reach 0.4–1.2 GB
		// and a busy one appends tens of MB between passes. A hard "growth under one
		// read bound" guard sent every such session to the full scan, and the wide
		// tail was re-read on every pass.
		first := channelAbortLine("2026-11-19T12:00:00Z")
		path := writeTranscript(root, cacheSessionID, first)
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		// A VALID padded record: malformed filler would let a carry regression across
		// the chunk boundary pass, because the straddling line would be skipped either
		// way.
		padded := `{"type":"assistant","timestamp":"2026-11-19T12:00:30Z","message":` +
			`{"content":[{"type":"text","text":"working"}],"padding":"` +
			strings.Repeat("x", 4000) + `"}}` + "\n"
		splitAbort := channelAbortLine("2026-11-19T12:01:00Z")

		// Size the filler EXACTLY so the first chunk ends in the middle of the
		// trailing abort record, which only the carry can complete on the second
		// chunk.
		target := managerStuckReadMaxBytes - int64(len(splitAbort)/2)
		filler := strings.Builder{}
		for int64(filler.Len()+len(padded)) <= target-5000 {
			filler.WriteString(padded)
		}
		tail := `{"type":"assistant","timestamp":"2026-11-19T12:00:31Z","message":` +
			`{"content":[{"type":"text","text":"working"}],"padding":"` + `"}}` + "\n"
		pad := target - int64(filler.Len()) - int64(len(tail))
		Expect(pad).To(BeNumerically(">", 0))
		filler.WriteString(`{"type":"assistant","timestamp":"2026-11-19T12:00:31Z","message":` +
			`{"content":[{"type":"text","text":"working"}],"padding":"` +
			strings.Repeat("x", int(pad)) + `"}}` + "\n")
		Expect(int64(filler.Len())).To(Equal(target))
		content := first + filler.String() + splitAbort
		Expect(int64(len(content) - len(first))).To(BeNumerically(">", managerStuckReadMaxBytes))
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())

		var ranges [][2]int64
		concrete.readDelta = func(_ string, from int64, to int64) ([]byte, bool) {
			ranges = append(ranges, [2]int64{from, to})
			return readTailDelta(path, from, to)
		}
		_, _, fullsBefore := channelAbortCacheCounts()
		facts, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		_, _, fullsAfter := channelAbortCacheCounts()

		Expect(ranges).To(HaveLen(2))
		Expect(fullsAfter).To(Equal(fullsBefore))

		fresh, _ := managerScanChannelAborts(
			managerChannelAbortFacts{},
			[]byte(content),
			managerStuckPermChannelWindow,
		)
		Expect(facts.Aborts).To(Equal(fresh.Aborts))
		Expect(facts.Anchor).To(Equal(fresh.Anchor))
	})

	It("counts cache hits, delta folds and full scans", func() {
		path := writeTranscript(root, cacheSessionID, channelAbortLine("2026-11-19T12:00:00Z"))
		hitsBefore, deltasBefore, fullsBefore := channelAbortCacheCounts()

		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		_, ok = concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(os.WriteFile(
			path,
			[]byte(channelAbortLine("2026-11-19T12:00:00Z")+
				channelAbortLine("2026-11-19T12:01:00Z")),
			0o600,
		)).To(Succeed())
		_, ok = concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		hits, deltas, fulls := channelAbortCacheCounts()
		Expect(hits - hitsBefore).To(Equal(int64(1)))
		Expect(deltas - deltasBefore).To(Equal(int64(1)))
		Expect(fulls - fullsBefore).To(Equal(int64(1)))
	})

	It("keeps an abort that more than a read bound of bytes has pushed back", func() {
		// ⚠️ Retention here is TIME-bounded (the window behind the anchor), where the
		// byte cache was BYTE-bounded (8 MiB, front-trimmed). A transcript that
		// writes more than the read bound inside the window keeps its abort, so
		// `permission-channel` can fire where the old cache had already trimmed the
		// evidence away. That is the intended reading: the window is the rule.
		first := channelAbortLine("2026-11-19T12:00:00Z")
		var filler strings.Builder
		line := plainLine("2026-11-19T12:00:30Z")
		line = line[:len(line)-2] + `,"padding":"` + strings.Repeat("x", 4000) + `"}}` + "\n"
		for int64(filler.Len()) <= managerStuckReadMaxBytes {
			filler.WriteString(line)
		}
		path := writeTranscript(root, cacheSessionID, first+filler.String())

		facts, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(facts.Aborts).To(HaveLen(1))
	})

	It("scans a record split across two appends once, whole", func() {
		// ⚠️ A facts cache cannot heal a split record by concatenating retained
		// bytes the way the old tail cache did; the carry is what makes the second
		// read see the whole record.
		head := `{"type":"user","timestamp":"2026-11-19T12:00:00Z","message":`
		path := writeTranscript(root, cacheSessionID, head)
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		// The half record is held as carry, and it must be a COPY: a carry that
		// aliases the read buffer passes a length check while pinning that buffer's
		// whole array.
		concrete.mu.Lock()
		partial := concrete.channelAborts[path]
		concrete.mu.Unlock()
		Expect(len(partial.carry)).To(BeNumerically(">", 0))
		// Capacity is the discriminator, not length: a copy carries a capacity of
		// the same order as its length, while an aliasing sub-slice carries the read
		// buffer's whole capacity.
		Expect(cap(partial.carry)).To(BeNumerically("<", 1024))

		Expect(os.WriteFile(
			path,
			[]byte(head+`{"content":[{"type":"tool_result","is_error":true,`+
				`"content":"Tool permission request failed: Stream closed"}]}}`+"\n"),
			0o600,
		)).To(Succeed())

		facts, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(facts.Aborts).To(HaveLen(1))
	})

	It("counts an unterminated trailing record once, after its newline lands", func() {
		// ⚠️ A complete record at EOF with no newline is the carry: the full scan
		// must not count it, or the next delta fold (which prepends the carry) would
		// count it a second time.
		line := strings.TrimSuffix(channelAbortLine("2026-11-19T12:00:00Z"), "\n")
		path := writeTranscript(root, cacheSessionID, line)

		first, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(first.Aborts).To(BeEmpty())

		Expect(os.WriteFile(path, []byte(line+"\n"), 0o600)).To(Succeed())
		second, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(second.Aborts).To(HaveLen(1))
	})

	It("drops aborts that fall out of the window as the anchor advances", func() {
		first := channelAbortLine("2026-11-19T12:00:00Z")
		path := writeTranscript(root, cacheSessionID, first)
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		later := "2026-11-19T13:00:00Z"
		Expect(os.WriteFile(path, []byte(first+plainLine(later)), 0o600)).To(Succeed())

		facts, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(facts.Aborts).To(BeEmpty())
		Expect(managerChannelAbortsFromFacts(facts, managerStuckPermChannelWindow)).To(Equal(0))
	})

	It("retains no transcript bytes", func() {
		// ⚠️ The whole point of the facts cache: a large transcript must not leave a
		// large buffer in the live heap, which is what kept the collector running
		// flat out on v0.129.3.
		padding := strings.Repeat("x", 4000)
		content := channelAbortLine("2026-11-19T12:00:00Z")
		for index := 0; index < 200; index++ {
			content += plainLine("2026-11-19T12:00:00Z")[:len(plainLine("2026-11-19T12:00:00Z"))-2] +
				`,"padding":"` + padding + `"}}` + "\n"
		}
		path := writeTranscript(root, cacheSessionID, content)
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		concrete.mu.Lock()
		entry, hit := concrete.channelAborts[path]
		concrete.mu.Unlock()
		Expect(hit).To(BeTrue())
		Expect(len(entry.carry)).To(BeNumerically("<", 1024))
		// ⚠️ Capacity, not just length: a carry that is a sub-slice of the read
		// buffer passes a length check while pinning that buffer's whole array.
		Expect(cap(entry.carry)).To(BeNumerically("<", 1024))
		Expect(len(entry.facts.Aborts)).To(Equal(1))
	})

	It("falls back to a full scan when the transcript shrinks", func() {
		first := channelAbortLine("2026-11-19T12:00:00Z")
		path := writeTranscript(root, cacheSessionID, first+plainLine("2026-11-19T12:01:00Z"))
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		// A shrunk file is not an append: reading [cached.size, newSize) would be
		// nonsense, so the cache must fall back to a full scan.
		Expect(os.WriteFile(path, []byte(plainLine("2026-11-19T12:02:00Z")), 0o600)).
			To(Succeed())

		shrunk, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(shrunk.Aborts).To(BeEmpty())
	})

	It("falls back to a full scan when the file is rewritten larger in place", func() {
		// Growth alone is not proof of an append: an in-place rewrite keeps the
		// inode and can be larger. The boundary byte must still match, or the old
		// facts would be folded into unrelated new bytes.
		path := writeTranscript(root, cacheSessionID, "aaaa\n")
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		Expect(os.WriteFile(path, []byte("bbbbbbbbbb\n"), 0o600)).To(Succeed())

		rewritten, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(rewritten.AnchorFound).To(BeFalse())
	})

	It("falls back to a full scan when the file is replaced at the same path", func() {
		path := writeTranscript(root, cacheSessionID, "aaaa\n")
		_, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())

		// A rename installs a different inode at the same path.
		replacement := path + ".replacement"
		Expect(os.WriteFile(replacement, []byte("cccccccccc\n"), 0o600)).To(Succeed())
		Expect(os.Rename(replacement, path)).To(Succeed())

		replaced, ok := concrete.recentChannelAborts(path)
		Expect(ok).To(BeTrue())
		Expect(replaced.AnchorFound).To(BeFalse())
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

var _ = Describe("transcript reader stat cache", func() {
	It("serves a cached stat within the TTL and refreshes after", func() {
		root := GinkgoT().TempDir()
		const sid = "22222222-3333-4444-5555-666666666666"
		path := writeTranscript(
			root, sid,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"first"}]}}`+"\n",
		)
		now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(now)
		})
		reader := NewTranscriptReaderWithStatCache(root, clock)

		first := reader.GateEvidence(path)
		Expect(first.LastAssistantText).NotTo(BeEmpty())

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).NotTo(HaveOccurred())
		_, err = f.WriteString(
			`{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}` + "\n",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.Close()).To(Succeed())

		cached := reader.GateEvidence(path)
		Expect(cached.LastAssistantText).To(Equal(first.LastAssistantText),
			"the stat cache was bypassed within the TTL")

		now = now.Add(transcriptStatTTL + time.Second)
		refreshed := reader.GateEvidence(path)
		Expect(refreshed.LastAssistantText).NotTo(Equal(first.LastAssistantText),
			"the stat cache did not refresh after the TTL")
	})
})
