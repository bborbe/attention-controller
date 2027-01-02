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

	// lineAt is one assistant record with an explicit epoch timestamp.
	lineAt := func(at int, text string) string {
		return `{"type":"assistant","timestamp":` + fmt.Sprint(at) + `,` +
			`"message":{"content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
	}

	// closer is a message whose waiting ask is "pick — 1. <which>". It is a
	// single line so it embeds in the JSON line without escaping.
	closer := func(which string) string {
		return "👤 You: pick — 1. " + which
	}

	writeTranscript := func(text string) string {
		path := filepath.Join(GinkgoT().TempDir(), "transcript.jsonl")
		Expect(os.WriteFile(path, []byte(transcriptLine(text)), 0o600)).To(Succeed())
		return path
	}

	appendLine := func(path, line string) {
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = fh.WriteString(line)
		Expect(err).To(BeNil())
		Expect(fh.Close()).To(Succeed())
	}

	It("re-reads a transcript that grew", func() {
		path := writeTranscript(closer("Alpha"))
		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Alpha"))

		appendLine(path, lineAt(1700000100, closer("Beta")))

		Expect(cache.FinalAsk(ctx, path, 1700000100)).To(Equal("pick — 1. Beta"),
			"an appended line must reach the caller")
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Alpha"))
	})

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

		path := writeTranscript(closer("Alpha"))
		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Alpha"))
		Expect(offsets).To(BeEmpty(), "the first read is a full read")

		appendLine(path, lineAt(1700000100, closer("Beta")))
		Expect(cache.FinalAsk(ctx, path, 1700000100)).To(Equal("pick — 1. Beta"))
		Expect(offsets).To(HaveLen(1))
		Expect(offsets[0]).To(BeNumerically(">", 0),
			"a grown transcript is parsed from the cached offset, not from the start")
	})

	It("leaves a trailing partial line for the next pass", func() {
		path := writeTranscript(closer("Alpha"))
		partial := lineAt(1700000100, closer("Beta"))
		appendLine(path, partial[:len(partial)/2])

		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000100)).To(Equal("pick — 1. Alpha"),
			"an incomplete trailing line is not parsed yet")

		appendLine(path, partial[len(partial)/2:])
		Expect(cache.FinalAsk(ctx, path, 1700000100)).To(Equal("pick — 1. Beta"),
			"the completed line is parsed once it is complete")
	})

	It("serves the cached reading when the stamp is unchanged", func() {
		path := writeTranscript(closer("Alpha"))
		info, err := os.Stat(path)
		Expect(err).To(BeNil())

		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Alpha"))

		// Same length, different bytes, same stamp: only a cache hit can return
		// the original answer.
		Expect(os.WriteFile(path, []byte(transcriptLine(closer("ALPHA"))), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, info.ModTime(), info.ModTime())).To(Succeed())

		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Alpha"),
			"an unchanged stamp must not trigger a re-read")
	})

	It("re-reads in full when a grown transcript was rewritten", func() {
		path := writeTranscript(closer("Alpha"))
		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Alpha"))

		// A rewrite larger than the cached reading: the prefix changed, so the
		// cached offset no longer names a boundary in this file.
		Expect(os.WriteFile(path, []byte(transcriptLine(closer("Rewritten-Longer"))), 0o600)).
			To(Succeed())

		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Rewritten-Longer"))
	})

	It("re-reads in full when the transcript shrank", func() {
		path := writeTranscript(closer("Alpha"))
		appendLine(path, lineAt(1700000100, closer("Beta")))
		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000100)).To(Equal("pick — 1. Beta"))

		Expect(os.WriteFile(path, []byte(transcriptLine(closer("Only"))), 0o600)).To(Succeed())

		Expect(cache.FinalAsk(ctx, path, 1700000100)).To(Equal("pick — 1. Only"))
	})

	It("merges appended messages in timestamp order", func() {
		path := writeTranscript(closer("Late"))
		Expect(os.WriteFile(path, []byte(lineAt(200, closer("Late"))), 0o600)).To(Succeed())

		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 200)).To(Equal("pick — 1. Late"))

		appendLine(path, lineAt(100, closer("Early")))
		Expect(cache.FinalAsk(ctx, path, 150)).To(Equal("pick — 1. Early"))
		Expect(cache.FinalAsk(ctx, path, 200)).To(Equal("pick — 1. Late"))
	})

	It("returns an empty ask for a message without a waiting closer", func() {
		path := writeTranscript("plain assistant text")
		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(BeEmpty())
	})

	It("returns an empty ask before the first message", func() {
		path := writeTranscript(closer("Alpha"))
		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1699999000)).To(BeEmpty())
	})

	It("keeps one entry per transcript, not one per generation", func() {
		path := writeTranscript(closer("Alpha"))
		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Alpha"))

		info, err := os.Stat(path)
		Expect(err).To(BeNil())
		Expect(os.WriteFile(path, []byte(transcriptLine(closer("Beta"))), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, info.ModTime().Add(1), info.ModTime().Add(1))).To(Succeed())
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Beta"))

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
		cache.FinalAsk(ctx, first, 1700000000)
		cache.FinalAsk(ctx, second, 1700000000)

		Expect(cache.entries).To(HaveLen(1), "the budget holds one 24-byte reading")
		Expect(cache.total).To(BeNumerically("<=", transcriptMessagesCacheBudget))
	})

	It("serves but never retains a reading larger than the budget", func() {
		previous := transcriptMessagesCacheBudget
		transcriptMessagesCacheBudget = 8
		DeferCleanup(func() { transcriptMessagesCacheBudget = previous })

		path := writeTranscript(closer("a message far longer than the budget"))
		cache := newTranscriptMessagesCache()

		Expect(
			cache.FinalAsk(ctx, path, 1700000000),
		).To(Equal("pick — 1. a message far longer than the budget"),
			"the read still answers")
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
			return []unforwardedTranscriptMessage{
				{At: 1700000000, Text: closer("Recovered")},
			}, true
		}

		path := writeTranscript("ignored")
		cache := newTranscriptMessagesCache()

		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(BeEmpty())
		Expect(cache.entries).To(BeEmpty(),
			"a failed read must not be cached — an empty answer would read as nothing lost")

		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Recovered"))
		Expect(calls).To(Equal(2), "the second pass must attempt the read again")
	})

	It("does not cache a reading whose file changed while it was read", func() {
		previous := transcriptMessagesReader
		DeferCleanup(func() { transcriptMessagesReader = previous })

		path := writeTranscript(closer("Alpha"))
		transcriptMessagesReader = func(
			_ context.Context,
			_ *os.File,
		) ([]unforwardedTranscriptMessage, bool) {
			// The transcript grows between the stat that named the key and the
			// end of the read, so this reading belongs to no stamp.
			Expect(os.WriteFile(path, []byte(transcriptLine(closer("Beta"))), 0o600)).To(Succeed())
			return []unforwardedTranscriptMessage{
				{At: 1700000000, Text: closer("Beta")},
			}, true
		}

		cache := newTranscriptMessagesCache()
		Expect(cache.FinalAsk(ctx, path, 1700000000)).To(Equal("pick — 1. Beta"))
		Expect(cache.entries).To(BeEmpty(),
			"a reading taken across a size change must not be retained")
	})
})
