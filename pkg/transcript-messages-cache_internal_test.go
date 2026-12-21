// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The cache's whole safety claim is the stamp: an unchanged file must be served
// from memory, and a changed one must be re-read. These specs exercise that
// clause directly — removing the stamp check makes the first two fail, which is
// the falsification the task's SC2 asks for.
var _ = Describe("transcript messages cache", func() {
	ctx := context.Background()

	// transcriptLine is one assistant record in the shape readAssistantMessages
	// parses: a `type`, an epoch `timestamp`, and text blocks under `message`.
	transcriptLine := func(text string) string {
		return `{"type":"assistant","timestamp":1700000000,` +
			`"message":{"content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
	}

	writeTranscript := func(text string) string {
		path := filepath.Join(GinkgoT().TempDir(), "transcript.jsonl")
		Expect(os.WriteFile(path, []byte(transcriptLine(text)), 0o600)).To(Succeed())
		return path
	}

	It("re-reads a transcript that grew", func() {
		path := writeTranscript("first")
		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(1))

		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = fh.WriteString(transcriptLine("second"))
		Expect(err).To(BeNil())
		Expect(fh.Close()).To(Succeed())

		Expect(cache.Messages(ctx, path)).To(HaveLen(2),
			"an appended line must reach the caller")
	})

	appendLine := func(path, line string) {
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = fh.WriteString(line)
		Expect(err).To(BeNil())
		Expect(fh.Close()).To(Succeed())
	}

	It("parses only the appended tail when the transcript grew", func() {
		previous := transcriptMessagesTailReader
		DeferCleanup(func() { transcriptMessagesTailReader = previous })
		offsets := []int64{}
		transcriptMessagesTailReader = func(
			ctx context.Context, fh *os.File, offset int64,
		) ([]unforwardedTranscriptMessage, int64, bool) {
			offsets = append(offsets, offset)
			return previous(ctx, fh, offset)
		}

		path := writeTranscript("first")
		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(1))
		Expect(offsets).To(BeEmpty(), "the first read is a full read")

		appendLine(path, transcriptLine("second"))
		Expect(cache.Messages(ctx, path)).To(HaveLen(2))
		Expect(offsets).To(HaveLen(1))
		Expect(offsets[0]).To(BeNumerically(">", 0),
			"a grown transcript is parsed from the cached offset, not from the start")
	})

	It("leaves a trailing partial line for the next pass", func() {
		path := writeTranscript("first")
		partial := transcriptLine("second")
		appendLine(path, partial[:len(partial)/2])

		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(1),
			"an incomplete trailing line is not parsed yet")

		appendLine(path, partial[len(partial)/2:])
		messages := cache.Messages(ctx, path)
		Expect(messages).To(HaveLen(2), "the completed line is parsed once, not twice")
		Expect(messages[1].Text).To(Equal("second"))
	})

	It("re-reads in full when a grown transcript was rewritten", func() {
		path := writeTranscript("first")
		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(1))

		// A rewrite larger than the cached reading: the prefix changed, so the
		// cached offset no longer names a boundary in this file.
		Expect(os.WriteFile(path, []byte(transcriptLine("rewritten-longer")), 0o600)).
			To(Succeed())

		messages := cache.Messages(ctx, path)
		Expect(messages).To(HaveLen(1))
		Expect(messages[0].Text).To(Equal("rewritten-longer"))
	})

	It("re-reads in full when the transcript shrank", func() {
		path := writeTranscript("first")
		appendLine(path, transcriptLine("second"))
		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(2))

		Expect(os.WriteFile(path, []byte(transcriptLine("only")), 0o600)).To(Succeed())

		messages := cache.Messages(ctx, path)
		Expect(messages).To(HaveLen(1))
		Expect(messages[0].Text).To(Equal("only"))
	})

	It("merges appended messages in timestamp order", func() {
		lineAt := func(at int, text string) string {
			return `{"type":"assistant","timestamp":` + fmt.Sprint(at) + `,` +
				`"message":{"content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
		}
		path := writeTranscript("late")
		Expect(os.WriteFile(path, []byte(lineAt(200, "late")), 0o600)).To(Succeed())

		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(1))

		appendLine(path, lineAt(100, "early"))
		messages := cache.Messages(ctx, path)
		Expect(messages).To(HaveLen(2))
		Expect(messages[0].Text).To(Equal("early"))
		Expect(messages[1].Text).To(Equal("late"))
	})

	It("serves the cached reading when the stamp is unchanged", func() {
		path := writeTranscript("first")
		info, err := os.Stat(path)
		Expect(err).To(BeNil())

		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(1))

		// Same length, different bytes, same stamp: only a cache hit can return
		// the original text.
		Expect(os.WriteFile(path, []byte(transcriptLine("FIRST")), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, info.ModTime(), info.ModTime())).To(Succeed())

		messages := cache.Messages(ctx, path)
		Expect(messages).To(HaveLen(1))
		Expect(messages[0].Text).To(Equal("first"),
			"an unchanged stamp must not trigger a re-read")
	})

	It("keeps one entry per transcript, not one per generation", func() {
		path := writeTranscript("first")
		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(1))

		info, err := os.Stat(path)
		Expect(err).To(BeNil())
		Expect(os.WriteFile(path, []byte(transcriptLine("second")), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, info.ModTime().Add(1), info.ModTime().Add(1))).To(Succeed())
		Expect(cache.Messages(ctx, path)).To(HaveLen(1))

		Expect(cache.entries).To(HaveLen(1),
			"a grown transcript supersedes its own earlier reading")
	})

	It("evicts the least recently used reading at the budget", func() {
		previous := transcriptMessagesCacheBudget
		transcriptMessagesCacheBudget = 30
		DeferCleanup(func() { transcriptMessagesCacheBudget = previous })

		first := writeTranscript("aaa")
		second := writeTranscript("bbb")
		cache := newTranscriptMessagesCache()
		cache.Messages(ctx, first)
		cache.Messages(ctx, second)

		Expect(cache.entries).To(HaveLen(1), "the budget holds one 27-byte reading")
		Expect(cache.total).To(BeNumerically("<=", transcriptMessagesCacheBudget))
	})

	It("serves but never retains a reading larger than the budget", func() {
		previous := transcriptMessagesCacheBudget
		transcriptMessagesCacheBudget = 8
		DeferCleanup(func() { transcriptMessagesCacheBudget = previous })

		path := writeTranscript("a message far longer than the budget")
		cache := newTranscriptMessagesCache()

		Expect(cache.Messages(ctx, path)).To(HaveLen(1), "the read still answers")
		Expect(cache.entries).To(BeEmpty(), "an oversized reading must not be retained")
	})

	It("does not cache a failed read, and the next pass retries it", func() {
		previous := transcriptMessagesReader
		DeferCleanup(func() { transcriptMessagesReader = previous })
		calls := 0
		transcriptMessagesReader = func(
			_ context.Context,
			_ *os.File,
		) ([]unforwardedTranscriptMessage, bool) {
			calls++
			if calls == 1 {
				return nil, false
			}
			return []unforwardedTranscriptMessage{{At: 1, Text: "recovered"}}, true
		}

		path := writeTranscript("ignored")
		cache := newTranscriptMessagesCache()

		Expect(cache.Messages(ctx, path)).To(BeEmpty())
		Expect(cache.entries).To(BeEmpty(),
			"a failed read must not be cached — an empty answer would read as nothing lost")

		Expect(cache.Messages(ctx, path)).To(HaveLen(1))
		Expect(calls).To(Equal(2), "the second pass must attempt the read again")
	})

	It("does not cache a reading whose file changed while it was read", func() {
		previous := transcriptMessagesReader
		DeferCleanup(func() { transcriptMessagesReader = previous })

		path := writeTranscript("first")
		transcriptMessagesReader = func(
			_ context.Context,
			_ *os.File,
		) ([]unforwardedTranscriptMessage, bool) {
			// The transcript grows between the stat that named the key and the
			// end of the read, so this reading belongs to no stamp.
			Expect(os.WriteFile(path, []byte(transcriptLine("second")), 0o600)).To(Succeed())
			return []unforwardedTranscriptMessage{{At: 1, Text: "second"}}, true
		}

		cache := newTranscriptMessagesCache()
		Expect(cache.Messages(ctx, path)).To(HaveLen(1))
		Expect(cache.entries).To(BeEmpty(),
			"a reading taken across a size change must not be retained")
	})
})
