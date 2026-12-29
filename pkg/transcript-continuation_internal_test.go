// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// continuationLine renders the `continued-in` record the harness appends to a
// session's transcript when the session continues under a new session id.
func continuationLine(at time.Time, from string, to string) string {
	return `{"type":"continued-in","timestamp":"` + at.UTC().Format(time.RFC3339Nano) +
		`","sessionId":"` + from + `","continuedInSessionId":"` + to + `"}` + "\n"
}

// timedUserLine renders one timestamped user record carrying text.
func timedUserLine(at time.Time, text string) string {
	return `{"type":"user","timestamp":"` + at.UTC().Format(time.RFC3339Nano) +
		`","message":{"role":"user","content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
}

// queueEnqueueLine renders the queue-operation record the harness writes when
// a line submitted into a BUSY session is queued (the delivery proof's enqueue
// arm).
func queueEnqueueLine(at time.Time, text string) string {
	return `{"type":"queue-operation","operation":"enqueue","timestamp":"` +
		at.UTC().Format(time.RFC3339Nano) + `","sessionId":"` + "cccccccc-0000-0000-0000-000000000001" +
		`","content":"` + text + `"}` + "\n"
}

// writeTranscriptFile writes one session's transcript under root and returns
// its path. Unlike writeTranscript it uses no Gomega, so a plain Go test can
// seed fixtures.
func writeTranscriptFile(t *testing.T, root string, sessionID string, content string) string {
	t.Helper()
	dir := filepath.Join(root, "project-"+sessionID[:8])
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	path := filepath.Join(dir, sessionID+".jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write transcript %s: %v", path, err)
	}
	return path
}

func appendTranscriptFile(t *testing.T, path string, content string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open transcript %s: %v", path, err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteString(content); err != nil {
		t.Fatalf("append transcript %s: %v", path, err)
	}
}

var _ = Describe("transcript continuation proof", func() {
	const (
		asker = "aaaaaaaa-0000-0000-0000-000000000001"
		cont  = "aaaaaaaa-0000-0000-0000-000000000002"
		cont2 = "aaaaaaaa-0000-0000-0000-000000000003"
	)

	var (
		root     string
		reader   *transcriptReader
		t0       time.Time
		answerAt time.Time
		line     string
	)

	BeforeEach(func() {
		root = GinkgoT().TempDir()
		concrete, ok := NewTranscriptReader(root).(*transcriptReader)
		Expect(ok).To(BeTrue())
		reader = concrete
		t0 = time.Date(2026, 12, 29, 11, 24, 24, 0, time.UTC)
		answerAt = t0.Add(30 * time.Second)
		line = "Operator answer, via attention board: Good as a whole [abcdef0123456789 @ 2026-12-29T11:25:30Z]"
	})

	Describe("HoldsLineAcrossContinuation", func() {
		It("proves the answer in the session that continued the asker", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, timedUserLine(answerAt.Add(44*time.Second), line))

			// The old reader (the asker's own transcript only) sees nothing: it
			// ends at continued-in.
			since := int64(0)
			Expect(reader.HoldsLine(asker, line, &since)).To(BeFalse())

			Expect(reader.HoldsLineAcrossContinuation(asker, line, nil, answerAt)).To(BeTrue())
		})

		It("does not count copied history before the continuation time", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			// The same line sits in the continued transcript, but its record is
			// copied history from before the continuation.
			writeTranscript(root, cont, timedUserLine(t0.Add(-10*time.Second), line))

			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, nil, t0.Add(-20*time.Second),
			)).To(BeFalse())
		})

		It("never counts a line before the answer time", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, timedUserLine(t0.Add(10*time.Second), line))

			// The line is after the continuation but before the answer.
			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, nil, t0.Add(20*time.Second),
			)).To(BeFalse())
		})

		It("follows a chain of several continuations", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(
				root, cont,
				continuationLine(t0.Add(5*time.Minute), cont, cont2),
			)
			writeTranscript(root, cont2, timedUserLine(t0.Add(5*time.Minute+10*time.Second), line))

			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, nil, t0.Add(5*time.Minute+5*time.Second),
			)).To(BeTrue())
		})

		It("stops on a continuation loop", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, continuationLine(t0.Add(time.Minute), cont, asker))

			chain := reader.continuationChain(asker)
			Expect(chain.Clear).To(BeFalse())
			Expect(reader.HoldsLineAcrossContinuation(asker, line, nil, answerAt)).To(BeFalse())
		})

		It("never reports an answer that is in no transcript as delivered", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, timedUserLine(answerAt.Add(time.Minute), "unrelated output"))

			Expect(reader.HoldsLineAcrossContinuation(asker, line, nil, answerAt)).To(BeFalse())
		})

	})
})
