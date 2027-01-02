// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// panesWithIDs lists pane 10 so event rows naming it stay live.
type panesWithIDs struct{ PaneLister }

func (panesWithIDs) List(_ context.Context) (map[int]Pane, error) {
	return map[int]Pane{10: {PaneID: 10, Title: "pane-10"}}, nil
}

// measuringTranscripts wraps a TranscriptReader and runs onGate after each
// GateEvidence returns, so a spec can measure live heap at the peak of a build.
type measuringTranscripts struct {
	TranscriptReader
	onGate func()
}

func (m measuringTranscripts) GateEvidence(path string) TranscriptGateEvidence {
	ev := m.TranscriptReader.GateEvidence(path)
	if m.onGate != nil {
		m.onGate()
	}
	return ev
}

// transcriptReaderForTest returns the concrete transcript reader so a spec can
// instrument its readWindow seam.
func transcriptReaderForTest(root string) *transcriptReader {
	tr, ok := NewTranscriptReader(root).(*transcriptReader)
	ExpectWithOffset(1, ok).To(BeTrue(), "NewTranscriptReader returns a *transcriptReader")
	return tr
}

// largeLatencyTranscript writes a transcript large enough that its tail read
// is the full 256 KiB window, ending in an assistant text line.
func largeLatencyTranscript(filler int) string {
	var b strings.Builder
	line := `{"type":"user","message":{"content":"` +
		strings.Repeat("x", 4000) + `"}}` + "\n"
	for b.Len() < filler {
		b.WriteString(line)
	}
	b.WriteString(latencyTranscript("working\n👤 You: approve: /vault-cli:session-close"))
	return b.String()
}

func writeLargeFeedFixture(
	stateDir, projectsRoot string,
	sessions, rowsPerSession int,
	now time.Time,
) {
	for i := 0; i < sessions; i++ {
		sid := fmt.Sprintf("sess-%02d", i)
		writeLatencyFile(
			filepath.Join(projectsRoot, "proj", sid+".jsonl"),
			largeLatencyTranscript(300<<10),
		)
		var rows strings.Builder
		for r := 0; r < rowsPerSession; r++ {
			rows.WriteString(latencyEvent(
				sid,
				fmt.Sprintf("%s-%d", sid, r),
				"10",
				"gate",
				now.Add(-time.Minute).Unix(),
			))
			rows.WriteString("\n")
		}
		writeLatencyFile(filepath.Join(stateDir, sid+".events.jsonl"), rows.String())
	}
}

var _ = Describe("who-needs-me feed memory bound and transcript reuse", func() {
	var ctx context.Context
	var base time.Time

	BeforeEach(func() {
		ctx = context.Background()
		base = time.Now()
	})

	It(
		"keeps retained memory under the configured bound with many rows and large transcripts",
		func() {
			stateDir := GinkgoT().TempDir()
			projectsRoot := GinkgoT().TempDir()
			const sessions = 64
			writeLargeFeedFixture(stateDir, projectsRoot, sessions, 3, base)

			tr := transcriptReaderForTest(projectsRoot)
			reader := newSingleFlightReader(
				&singleFlightStore{read: func(context.Context) (Items, error) {
					return Items{}, nil
				}},
				base,
			)
			reader.transcripts = tr
			reader.stateDir = stateDir
			reader.panes = panesWithIDs{}

			var before runtime.MemStats
			runtime.GC()
			runtime.GC()
			runtime.ReadMemStats(&before)

			var mu sync.Mutex
			gates := 0
			var peak uint64
			reader.transcripts = measuringTranscripts{
				TranscriptReader: tr,
				onGate: func() {
					mu.Lock()
					gates++
					atLast := gates == sessions
					mu.Unlock()
					if atLast {
						runtime.GC()
						runtime.GC()
						var ms runtime.MemStats
						runtime.ReadMemStats(&ms)
						mu.Lock()
						peak = ms.HeapAlloc
						mu.Unlock()
					}
				},
			}

			feed, err := reader.Read(ctx)
			Expect(err).To(BeNil())
			runtime.KeepAlive(feed)
			mu.Lock()
			measured := peak
			mu.Unlock()
			Expect(measured).NotTo(BeZero(), "the last session's GateEvidence ran")
			Expect(int64(measured)-int64(before.HeapAlloc)).To(
				BeNumerically("<", int64(whoNeedsMeRetainedBytesBound)),
				"live heap at the end of the build stays under the configured bound",
			)

			runtime.GC()
			runtime.GC()
			var after runtime.MemStats
			runtime.ReadMemStats(&after)
			Expect(int64(after.HeapAlloc)-int64(before.HeapAlloc)).To(
				BeNumerically("<", int64(whoNeedsMeRetainedBytesBound)),
				"retained heap after the build stays under the configured bound",
			)
		},
	)

	It("performs zero transcript reads on repeated reads of unchanged rows", func() {
		stateDir := GinkgoT().TempDir()
		projectsRoot := GinkgoT().TempDir()
		const sessions = 8
		writeLargeFeedFixture(stateDir, projectsRoot, sessions, 2, base)

		tr := transcriptReaderForTest(projectsRoot)
		windowReads := 0
		orig := tr.readWindow
		tr.readWindow = func(path string, since *int64) ([]byte, bool) {
			windowReads++
			return orig(path, since)
		}
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(
			base.Year(), base.Month(), base.Day(),
			base.Hour(), base.Minute(), base.Second(), base.Nanosecond(),
			base.Location(),
		))
		reader := newSingleFlightReader(
			&singleFlightStore{read: func(context.Context) (Items, error) {
				return Items{}, nil
			}},
			base,
		)
		reader.now = clock
		reader.transcripts = tr
		reader.stateDir = stateDir
		reader.panes = panesWithIDs{}

		first, err := reader.Read(ctx)
		Expect(err).To(BeNil())
		Expect(windowReads).To(Equal(sessions),
			"one tail read per session, not one per row")

		// Force a rebuild past the feed memo TTL: unchanged rows must not re-read.
		clock.SetNow(clock.Now().Add(libtime.Duration(11 * time.Second)))
		second, err := reader.Read(ctx)
		Expect(err).To(BeNil())
		Expect(windowReads).To(Equal(sessions),
			"repeated reads of unchanged rows perform zero transcript reads")
		Expect(second.LastClosers).To(HaveLen(len(first.LastClosers)))

		// Positive control: one changed transcript re-reads only that session.
		f, err := os.OpenFile(
			filepath.Join(projectsRoot, "proj", "sess-00.jsonl"),
			os.O_APPEND|os.O_WRONLY, 0o600,
		)
		Expect(err).To(BeNil())
		_, err = f.WriteString(`{"type":"user","message":{"content":[]}}` + "\n")
		Expect(err).To(BeNil())
		Expect(f.Close()).To(Succeed())

		clock.SetNow(clock.Now().Add(libtime.Duration(11 * time.Second)))
		_, err = reader.Read(ctx)
		Expect(err).To(BeNil())
		Expect(windowReads).To(Equal(sessions+1),
			"a changed transcript re-reads that session once")
	})
})
