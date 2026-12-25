// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// confirmCacheOffset returns the byte offset the tailer's confirm cache holds
// for path, or 0 when it holds no entry.
func confirmCacheOffset(tailer TranscriptPhraseTailer, path string) int64 {
	inner, ok := tailer.(*transcriptPhraseTailer)
	if !ok {
		GinkgoT().Fatalf("tailer is %T, want *transcriptPhraseTailer", tailer)
	}
	inner.confirmMu.Lock()
	defer inner.confirmMu.Unlock()
	return inner.confirmCache[path].offset
}

// transcriptHandoverRecord is the assistant turn that makes a later refusal
// meaningful: its own `👤 You:` value starts with an operator-action verb.
const transcriptHandoverRecord = `{"type":"assistant","timestamp":"2026-10-05T10:00:00Z",` +
	`"message":{"content":[{"type":"text","text":"👤 You: you run: reply ` + "`done`" + `"}]}}` + "\n"

// transcriptAffirmativeRecord is the operator's bare affirmative, which is the
// answer the refusal refuses.
const transcriptAffirmativeRecord = `{"type":"user","message":{"content":"y"}}` + "\n"

// transcriptRefusalRecord builds the assistant turn carrying a watched phrase.
func transcriptRefusalRecord(timestamp string, text string) string {
	return `{"type":"assistant","timestamp":"` + timestamp + `",` +
		`"message":{"content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
}

// transcriptTrigger is the three-record shape a hit needs: handover, bare
// affirmative, refusal.
func transcriptTrigger(timestamp string, phrase string) string {
	return transcriptHandoverRecord +
		transcriptAffirmativeRecord +
		transcriptRefusalRecord(timestamp, "Refused: "+phrase+".")
}

var _ = Describe("transcript phrase tailer", func() {
	var ctx context.Context
	var root string
	var statePath string
	var tailer TranscriptPhraseTailer

	BeforeEach(func() {
		ctx = context.Background()
		root = GinkgoT().TempDir()
		statePath = filepath.Join(GinkgoT().TempDir(), "offsets.json")
		tailer = NewTranscriptPhraseTailer(
			root,
			statePath,
			[]string{
				classDRefusalWatchPhraseRefusal,
				classDRefusalWatchPhraseKeystroke,
			},
			libtime.NewCurrentDateTime(),
		)
	})

	// writeTranscript creates <root>/<session>.jsonl with content, appending
	// when the file already exists.
	writeTranscript := func(session string, content string) string {
		dir := filepath.Join(root, session)
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		path := filepath.Join(dir, session+".jsonl")
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		defer file.Close()
		_, err = file.WriteString(content)
		Expect(err).To(BeNil())
		return path
	}

	It("reports both wordings across two transcripts", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		writeTranscript("session-b", transcriptHandoverRecord)

		// The first scan arms both files at their current size, so nothing that
		// predates the watch is reported.
		armed, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(armed).To(BeEmpty())

		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		writeTranscript("session-b", transcriptTrigger("2026-10-05T10:01:05Z",
			classDRefusalWatchPhraseKeystroke))

		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(HaveLen(2))
		Expect(hits[0].Session).To(Equal("session-a"))
		Expect(hits[0].Timestamp).To(Equal("2026-10-05T10:00:05Z"))
		Expect(hits[0].Excerpt).To(ContainSubstring(classDRefusalWatchPhraseRefusal))
		Expect(hits[1].Session).To(Equal("session-b"))
		Expect(hits[1].Excerpt).To(ContainSubstring(classDRefusalWatchPhraseKeystroke))
	})

	It("resumes from the persisted offsets without re-reporting a hit", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		first, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(first).To(HaveLen(1))

		// A second run over unchanged bytes reports nothing.
		second, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(second).To(BeEmpty())

		// A resumed tailer built from the same state file agrees: the offsets
		// persisted, so the earlier hit is not re-reported by a fresh process.
		resumed := NewTranscriptPhraseTailer(
			root,
			statePath,
			[]string{classDRefusalWatchPhraseRefusal, classDRefusalWatchPhraseKeystroke},
			libtime.NewCurrentDateTime(),
		)
		third, err := resumed.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(third).To(BeEmpty())
	})

	It("arms a transcript it has never seen at its current size", func() {
		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))

		// Everything present at arming predates the watch.
		armed, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(armed).To(BeEmpty())

		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:05:05Z",
			classDRefusalWatchPhraseRefusal))

		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(HaveLen(1))
		Expect(hits[0].Timestamp).To(Equal("2026-10-05T10:05:05Z"))
	})

	It("ignores a phrase quoted in a tool result rather than spoken", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		// An assistant turn that merely READS the phrase is not a refusal: the
		// first discriminator is that the phrase sits in a text block of a turn
		// that follows a handover answered with a bare affirmative. Here the
		// operator's answer is not a bare affirmative, so nothing fires.
		writeTranscript("session-a",
			`{"type":"user","message":{"content":"please check the file"}}`+"\n"+
				transcriptRefusalRecord("2026-10-05T10:00:05Z", "not an answer"))

		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(BeEmpty())
	})

	It("resumes the confirm walk at the offset the previous confirm left", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		first, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(first).To(HaveLen(1))

		path := filepath.Join(root, "session-a", "session-a.jsonl")
		info, err := os.Stat(path)
		Expect(err).To(BeNil())
		Expect(confirmCacheOffset(tailer, path)).To(Equal(info.Size()))

		// A later trigger split across two scans: the handover and the bare
		// affirmative land in one scan, the refusal in the next. The cached
		// two-turn window must carry over for the hit to be confirmed.
		writeTranscript("session-a", transcriptHandoverRecord+transcriptAffirmativeRecord)
		quiet, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(quiet).To(BeEmpty())

		writeTranscript("session-a", transcriptRefusalRecord("2026-10-05T10:01:05Z",
			"That is not an answer"))
		second, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(second).To(HaveLen(1))
		Expect(second[0].Timestamp).To(Equal("2026-10-05T10:01:05Z"))
		info, err = os.Stat(path)
		Expect(err).To(BeNil())
		Expect(confirmCacheOffset(tailer, path)).To(Equal(info.Size()))
	})

	It("does not advance the cached offset past a trailing partial line", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		first, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(first).To(HaveLen(1))

		// A complete trigger followed by the start of a line whose newline has not
		// landed yet: the confirm walk reaches EOF on that partial line and must
		// stop its cached offset at the line's start.
		path := filepath.Join(root, "session-a", "session-a.jsonl")
		partial := `{"type":"user","message":{"content":"please check the file"}}`
		writeTranscript("session-a",
			transcriptTrigger("2026-10-05T10:00:15Z", "That is not an answer")+partial)
		second, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(second).To(HaveLen(1))
		Expect(second[0].Timestamp).To(Equal("2026-10-05T10:00:15Z"))
		withPartial, err := os.Stat(path)
		Expect(err).To(BeNil())
		Expect(confirmCacheOffset(tailer, path)).To(
			Equal(withPartial.Size() - int64(len(partial))))

		// The line completes and another trigger lands: the confirm resumes at the
		// partial line's start, walks it whole, and reports only the new trigger.
		writeTranscript("session-a", "\n"+transcriptTrigger("2026-10-05T10:02:05Z",
			classDRefusalWatchPhraseKeystroke))
		third, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(third).To(HaveLen(1))
		Expect(third[0].Timestamp).To(Equal("2026-10-05T10:02:05Z"))
		Expect(confirmCacheOffset(tailer, path)).To(BeNumerically(">", withPartial.Size()))
	})

	It("resumes the confirm walk when the scan window starts before the cached offset", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		first, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(first).To(HaveLen(1))

		path := filepath.Join(root, "session-a", "session-a.jsonl")
		info, err := os.Stat(path)
		Expect(err).To(BeNil())
		inner, ok := tailer.(*transcriptPhraseTailer)
		Expect(ok).To(BeTrue())

		// The transcript grew between the scan's read and the confirm's walk, so
		// the next scan's window starts before the cached offset. The walk must
		// resume from the cache instead of re-reading the file from zero.
		offset, _ := inner.confirmStart(path, info.Size()-10)
		Expect(offset).To(Equal(info.Size()))
	})

	It("restarts the confirm walk from zero when the transcript shrank", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		_, err = tailer.Scan(ctx)
		Expect(err).To(BeNil())

		path := filepath.Join(root, "session-a", "session-a.jsonl")
		inner, ok := tailer.(*transcriptPhraseTailer)
		Expect(ok).To(BeTrue())

		// A rotated transcript shorter than the cached offset rebuilds the window.
		Expect(os.WriteFile(path, []byte(transcriptHandoverRecord), 0o600)).To(Succeed())
		offset, _ := inner.confirmStart(path, 0)
		Expect(offset).To(Equal(int64(0)))

		// A scan that restarted at zero (state reset) also rebuilds the window.
		Expect(os.WriteFile(path, []byte(transcriptTrigger("2026-10-05T10:01:05Z",
			classDRefusalWatchPhraseRefusal)), 0o600)).To(Succeed())
		offset, _ = inner.confirmStart(path, 0)
		Expect(offset).To(Equal(int64(0)))
	})

	It("drops a cached transcript once it is no longer a target", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		writeTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		_, err = tailer.Scan(ctx)
		Expect(err).To(BeNil())

		path := filepath.Join(root, "session-a", "session-a.jsonl")
		Expect(confirmCacheOffset(tailer, path)).To(BeNumerically(">", 0))
		Expect(os.RemoveAll(filepath.Join(root, "session-a"))).To(Succeed())
		_, err = tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(confirmCacheOffset(tailer, path)).To(Equal(int64(0)))
	})

	It("clears the handover window when an assistant text turn intervenes", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		// handover -> bare affirmative -> plain assistant turn -> bare affirmative
		// again -> refusal. The plain assistant turn clears the handover flag, so the
		// second affirmative cannot arm the refusal.
		writeTranscript("session-a",
			transcriptHandoverRecord+
				transcriptAffirmativeRecord+
				transcriptRefusalRecord("2026-10-05T10:00:04Z", "plain reply")+
				transcriptAffirmativeRecord+
				transcriptRefusalRecord("2026-10-05T10:00:05Z",
					"Refused: "+classDRefusalWatchPhraseRefusal+"."))

		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(BeEmpty())
	})

	It("keeps the window across a tool_result user record", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		// The tool_result record is a user record carrying no operator text, so it
		// must not clear the pending affirmative the refusal needs.
		writeTranscript("session-a",
			transcriptHandoverRecord+
				transcriptAffirmativeRecord+
				`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"file body"}]}}`+
				"\n"+
				transcriptRefusalRecord("2026-10-05T10:00:05Z",
					"Refused: "+classDRefusalWatchPhraseRefusal+"."))

		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(HaveLen(1))
		Expect(hits[0].Timestamp).To(Equal("2026-10-05T10:00:05Z"))
	})

	It("visits a line longer than the read buffer whole", func() {
		writeTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		// The phrase sits at the end of a 200 KB line, well past the 64 KB reader
		// buffer, so the line is assembled from several fragments.
		padding := strings.Repeat("x", 200*1024)
		longLine := `{"type":"assistant","timestamp":"2026-10-05T10:00:05Z",` +
			`"message":{"content":[{"type":"text","text":"` + padding +
			` Refused: ` + classDRefusalWatchPhraseRefusal + `."}]}}` + "\n"
		writeTranscript("session-a",
			transcriptHandoverRecord+transcriptAffirmativeRecord+longLine)

		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(HaveLen(1))
		Expect(hits[0].Timestamp).To(Equal("2026-10-05T10:00:05Z"))
		Expect(hits[0].Excerpt).NotTo(BeEmpty())
	})

	It("renders the Python engine's HIT line", func() {
		hit := TranscriptPhraseHit{
			File:      "/tmp/session-a.jsonl",
			Session:   "session-a",
			Timestamp: "2026-10-05T10:00:05Z",
			Excerpt:   "That is not an answer",
		}
		Expect(hit.String()).To(
			Equal("HIT session-a 2026-10-05T10:00:05Z :: That is not an answer"),
		)
	})

	It("follows symlinked transcripts and symlinked session directories", func() {
		realDir := GinkgoT().TempDir()
		fileTarget := filepath.Join(realDir, "session-file.jsonl")
		Expect(os.WriteFile(fileTarget, []byte(transcriptHandoverRecord), 0o600)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "session-file"), 0o750)).To(Succeed())
		Expect(os.Symlink(fileTarget,
			filepath.Join(root, "session-file", "session-file.jsonl"))).To(Succeed())
		dirTarget := filepath.Join(realDir, "session-dir")
		Expect(os.MkdirAll(dirTarget, 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dirTarget, "session-dir.jsonl"),
			[]byte(transcriptHandoverRecord), 0o600)).To(Succeed())
		Expect(os.Symlink(dirTarget, filepath.Join(root, "session-dir"))).To(Succeed())

		armed, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(armed).To(BeEmpty())

		// Armed at the TARGET's size, not the symlink's own length.
		state, err := loadTranscriptPhraseWatchState(ctx, statePath)
		Expect(err).To(BeNil())
		Expect(state.Offsets[filepath.Join(root, "session-file", "session-file.jsonl")]).To(
			Equal(int64(len(transcriptHandoverRecord))),
			"a symlinked transcript must be armed at its target's size")
		Expect(state.Offsets[filepath.Join(root, "session-dir", "session-dir.jsonl")]).To(
			Equal(int64(len(transcriptHandoverRecord))),
			"a symlinked session directory must be followed")

		appendFile := func(path, content string) {
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			Expect(err).To(BeNil())
			defer file.Close()
			_, err = file.WriteString(content)
			Expect(err).To(BeNil())
		}
		appendFile(fileTarget, transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		appendFile(filepath.Join(dirTarget, "session-dir.jsonl"),
			transcriptTrigger("2026-10-05T10:01:05Z",
				classDRefusalWatchPhraseKeystroke))

		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(HaveLen(2))
	})
})

var _ = Describe("newestClassDRefusalVersionDir", func() {
	It("ignores a non-version directory that sorts last", func() {
		Expect(newestClassDRefusalVersionDir([]string{
			"/cache/supervisor/0.9.0",
			"/cache/supervisor/0.10.0",
			"/cache/supervisor/builtin",
		})).To(Equal("/cache/supervisor/0.10.0"))
	})

	It("returns empty when no directory is version-like", func() {
		Expect(newestClassDRefusalVersionDir([]string{"/cache/supervisor/builtin"})).To(BeEmpty())
	})
})

var _ = Describe("transcript phrase tailer unchanged-state skip", func() {
	var ctx context.Context
	var root string
	var statePath string
	var tailer TranscriptPhraseTailer

	BeforeEach(func() {
		ctx = context.Background()
		root = GinkgoT().TempDir()
		statePath = filepath.Join(GinkgoT().TempDir(), "offsets.json")
		tailer = NewTranscriptPhraseTailer(
			root,
			statePath,
			[]string{
				classDRefusalWatchPhraseRefusal,
				classDRefusalWatchPhraseKeystroke,
			},
			libtime.NewCurrentDateTime(),
		)
	})

	It("re-reads and rewrites no state file on an unchanged scan", func() {
		appendTranscript := func(session string, content string) {
			dir := filepath.Join(root, session)
			Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
			file, err := os.OpenFile(
				filepath.Join(dir, session+".jsonl"),
				os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600,
			)
			Expect(err).To(BeNil())
			defer file.Close()
			_, err = file.WriteString(content)
			Expect(err).To(BeNil())
		}
		appendTranscript("session-a", transcriptHandoverRecord)

		stateReads, stateWrites := 0, 0
		originalRead := transcriptWatchStateReadFile
		originalWrite := transcriptWatchStateWriteFile
		transcriptWatchStateReadFile = func(name string) ([]byte, error) {
			stateReads++
			return originalRead(name)
		}
		transcriptWatchStateWriteFile = func(name string, data []byte, perm os.FileMode) error {
			stateWrites++
			return originalWrite(name, data, perm)
		}
		DeferCleanup(func() {
			transcriptWatchStateReadFile = originalRead
			transcriptWatchStateWriteFile = originalWrite
		})

		// First scan arms the new transcript at its current size and persists it.
		armed, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(armed).To(BeEmpty())
		Expect(stateReads).To(Equal(1))
		Expect(stateWrites).To(Equal(1))

		// A scan over the unchanged tree re-reads no state file and rewrites none.
		unchanged, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(unchanged).To(BeEmpty())
		Expect(stateReads).To(Equal(1), "an unchanged scan re-read the state file")
		Expect(stateWrites).To(Equal(1), "an unchanged scan rewrote the state file")

		// A changed input (an appended trigger) is reflected on the next scan
		// exactly as before: the hit is reported and the state is persisted.
		appendTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(HaveLen(1))
		Expect(hits[0].Excerpt).To(ContainSubstring(classDRefusalWatchPhraseRefusal))
		Expect(stateReads).To(Equal(1))
		Expect(stateWrites).To(Equal(2))
	})

	It("skips decoding an assistant line that carries no text block", func() {
		inner, ok := tailer.(*transcriptPhraseTailer)
		Expect(ok).To(BeTrue())
		toolUseOnly := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash"}]}}`
		Expect(inner.confirmLineNeedsDecode([]byte(toolUseOnly))).To(BeFalse(),
			"an assistant line with no text block can neither hit nor change the window")
		withText := `{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}`
		Expect(inner.confirmLineNeedsDecode([]byte(withText))).To(BeTrue())
	})
})

var _ = Describe("transcript phrase tailer state save failure", func() {
	It("reloads the persisted state after a failed save so no hit is lost", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		statePath := filepath.Join(GinkgoT().TempDir(), "offsets.json")
		tailer := NewTranscriptPhraseTailer(
			root,
			statePath,
			[]string{
				classDRefusalWatchPhraseRefusal,
				classDRefusalWatchPhraseKeystroke,
			},
			libtime.NewCurrentDateTime(),
		)
		appendTranscript := func(session string, content string) {
			dir := filepath.Join(root, session)
			Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
			file, err := os.OpenFile(
				filepath.Join(dir, session+".jsonl"),
				os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600,
			)
			Expect(err).To(BeNil())
			defer file.Close()
			_, err = file.WriteString(content)
			Expect(err).To(BeNil())
		}
		appendTranscript("session-a", transcriptHandoverRecord)
		_, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())

		// The next save fails: the scan returns the error and the in-memory
		// advance must not outlive it.
		originalWrite := transcriptWatchStateWriteFile
		transcriptWatchStateWriteFile = func(string, []byte, os.FileMode) error {
			return errors.New("disk full")
		}
		DeferCleanup(func() { transcriptWatchStateWriteFile = originalWrite })

		appendTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		_, err = tailer.Scan(ctx)
		Expect(err).NotTo(BeNil())

		// With the disk restored the next scan reloads the persisted state and
		// reports the hit that the failed save could not persist.
		transcriptWatchStateWriteFile = originalWrite
		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(HaveLen(1))
		Expect(hits[0].Excerpt).To(ContainSubstring(classDRefusalWatchPhraseRefusal))
	})

	It("reads transcript sizes from one bulk directory scan, not one stat per file", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		statePath := filepath.Join(GinkgoT().TempDir(), "offsets.json")
		tailer := NewTranscriptPhraseTailer(
			root,
			statePath,
			[]string{
				classDRefusalWatchPhraseRefusal,
				classDRefusalWatchPhraseKeystroke,
			},
			libtime.NewCurrentDateTime(),
		)
		appendTranscript := func(session string, content string) {
			dir := filepath.Join(root, session)
			Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
			file, err := os.OpenFile(
				filepath.Join(dir, session+".jsonl"),
				os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600,
			)
			Expect(err).To(BeNil())
			defer file.Close()
			_, err = file.WriteString(content)
			Expect(err).To(BeNil())
		}
		appendTranscript("session-a", transcriptHandoverRecord)
		appendTranscript("session-b", transcriptHandoverRecord)

		originalStat := transcriptStat
		DeferCleanup(func() { transcriptStat = originalStat })
		statCalls := 0
		transcriptStat = func(path string) (os.FileInfo, error) {
			statCalls++
			return os.Stat(path)
		}
		originalBulk := bulkScanDir
		DeferCleanup(func() { bulkScanDir = originalBulk })
		bulkCalls := 0
		bulkScanDir = func(ctx context.Context, dir string) ([]dirScanEntry, error) {
			bulkCalls++
			return bulkScanDirPlatform(ctx, dir)
		}

		armed, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(armed).To(BeEmpty())
		Expect(bulkCalls).To(Equal(2), "one bulk scan per session directory")
		Expect(statCalls).To(Equal(0),
			"a transcript size must come from the bulk scan, not a per-file stat")

		// The armed offsets are the scanned sizes, so an appended record is
		// still read on the next scan.
		appendTranscript("session-a", transcriptTrigger("2026-10-05T10:00:05Z",
			classDRefusalWatchPhraseRefusal))
		hits, err := tailer.Scan(ctx)
		Expect(err).To(BeNil())
		Expect(hits).To(HaveLen(1))
		Expect(hits[0].Excerpt).To(ContainSubstring(classDRefusalWatchPhraseRefusal))
	})
})
