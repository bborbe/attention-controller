// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// A continued session (new id) whose own tty has no pane is delivered through
// the interactive session parked on it (registry record parkedJobId == the new
// id), when that session's transcript ends with a continued-in to the new id.
// The refusal controls: no parked record, a transcript with later events, and
// a parked record that no longer names the job all refuse instead of
// redirecting.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// parkedPaneWriter adds the parked-session lookup to the fake pane writer.
type parkedPaneWriter struct {
	*fakePaneWriter
	parked map[string]SessionEntry
}

func (w *parkedPaneWriter) ParkedSessionFor(
	_ context.Context,
	jobID string,
) (SessionEntry, ParkedSessionState) {
	entry, ok := w.parked[jobID]
	if !ok || entry.SessionID == "" {
		return SessionEntry{}, ParkedSessionNotFound
	}
	return entry, ParkedSessionFound
}

// parkedTranscript reads the continuation-end proof from a real transcript
// root and the turn state / line proof from the scripted fake.
type parkedTranscript struct {
	*fakeTranscriptReader
	chain continuationChainReader
	end   continuationEndReader
}

func (t *parkedTranscript) ContinuationChain(sessionID string) transcriptChain {
	return t.chain.ContinuationChain(sessionID)
}

func (t *parkedTranscript) ContinuationEndsAt(sessionID string, nextID string) bool {
	return t.end.ContinuationEndsAt(sessionID, nextID)
}

// chainReader is the real transcript reader's continuation-chain proof.
func chainReader(root string) continuationChainReader {
	reader, ok := NewTranscriptReader(root).(continuationChainReader)
	if !ok {
		panic("transcript reader does not implement continuationChainReader")
	}
	return reader
}

// endReader is the real transcript reader's continuation-end proof.
func endReader(root string) continuationEndReader {
	reader, ok := NewTranscriptReader(root).(continuationEndReader)
	if !ok {
		panic("transcript reader does not implement continuationEndReader")
	}
	return reader
}

var _ = Describe("a continued session whose own tty has no pane", func() {
	const (
		oldID   = "aaaaaaaa-1111-4222-8333-444444444444"
		newID   = "bbbbbbbb-1111-4222-8333-444444444444"
		storeID = "abcdef0123456789"
		oldTTY  = "/dev/ttys096"
		newTTY  = "/dev/ttys097"
	)

	var (
		ctx  context.Context
		root string
	)

	BeforeEach(func() {
		ctx = context.Background()
		root = GinkgoT().TempDir()
	})

	writeTranscript := func(sessionID, content string) {
		dir := filepath.Join(root, "project")
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, sessionID+".jsonl"), []byte(content), 0o600,
		)).To(Succeed())
	}
	continuedIn := func(at string) string {
		return `{"type":"continued-in","timestamp":"` + at + `","sessionId":"` + oldID +
			`","continuedInSessionId":"` + newID + `"}` + "\n"
	}

	newCarrier := func(
		parked map[string]SessionEntry,
		atPrompt bool,
		onEnter func(),
	) (*paneCarrier, *fakePaneWriter, *fakeTranscriptReader) {
		base := &fakePaneWriter{
			sessionTTY: map[string]string{newID: newTTY, oldID: oldTTY},
			entries: map[string]SessionEntry{
				newID: {SessionID: newID, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws"},
				oldID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes:        map[int]Pane{12: {PaneID: 12, TTYName: oldTTY}},
			composer:     map[int]ComposerState{12: ComposerEmpty},
			composerLine: map[int]string{},
		}
		base.onEnter = onEnter
		fake := &fakeTranscriptReader{
			offsets:      map[string]int64{oldID: 100, newID: 100},
			holds:        map[string]bool{},
			holdsAny:     map[string]bool{},
			turnEnded:    map[string]bool{},
			atPrompt:     map[string]bool{newID: atPrompt},
			pollAnswered: map[string]bool{},
		}
		carrier := &paneCarrier{
			writer: &parkedPaneWriter{
				fakePaneWriter: base,
				parked:         parked,
			},
			transcripts: &parkedTranscript{
				fakeTranscriptReader: fake,
				chain:                chainReader(root),
				end:                  endReader(root),
			},
			submitWaitPolls: 3,
			submitAttempts:  2,
		}
		return carrier, base, fake
	}

	parkedOld := map[string]SessionEntry{
		newID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
	}

	It("delivers to the parked interactive session's pane", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		writeTranscript(
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
		)
		carrier, writer, fake := newCarrier(parkedOld, true, nil)
		writer.onEnter = func() { fake.holdsAny[newID] = true }

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(writer.sent).NotTo(BeEmpty())
		Expect(writer.sent[0].pane).To(Equal(12),
			"the answer is typed into the parked interactive session's pane")
		Expect(writer.sent[0].text).To(ContainSubstring("allow"))
	})

	It(
		"does not type while the live session is mid-turn, even when the old pane looks idle",
		func() {
			writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
			writeTranscript(
				newID,
				`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
			)
			carrier, writer, _ := newCarrier(parkedOld, false, nil)

			verdict, reason := carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
			)

			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("mid-turn"))
			Expect(writer.sent).To(BeEmpty(),
				"the turn state is the live session's transcript, not the old pane")
		},
	)

	It("refuses when no parked record names the new id (a session that really ended)", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		carrier, writer, _ := newCarrier(map[string]SessionEntry{}, true, nil)

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("no pane on " + newTTY))
		Expect(writer.sent).To(BeEmpty())
	})

	It("refuses when the parked transcript has events after the continued-in record", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z")+
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"later event"}}`+"\n")
		carrier, writer, _ := newCarrier(parkedOld, true, nil)

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("no pane on " + newTTY))
		Expect(writer.sent).To(BeEmpty())
	})

	It(
		"refuses when the parked record no longer names the job (taken up again under the old id)",
		func() {
			writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
			carrier, writer, _ := newCarrier(
				map[string]SessionEntry{newID: {SessionID: ""}}, true, nil,
			)

			verdict, reason := carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
			)

			Expect(verdict).To(Equal(DeliveryRefuse))
			Expect(reason).To(ContainSubstring("no pane on " + newTTY))
			Expect(writer.sent).To(BeEmpty())
		},
	)
})

// realLookupPaneWriter answers the parked-session lookup through the real
// registry reader over a temp sessions dir, and the pane actions through the
// fake.
type realLookupPaneWriter struct {
	*fakePaneWriter
	lookup *wrapperPaneTextWriter
}

func (w *realLookupPaneWriter) ParkedSessionFor(
	ctx context.Context,
	sessionID string,
) (SessionEntry, ParkedSessionState) {
	return w.lookup.ParkedSessionFor(ctx, sessionID)
}

var _ = Describe("a continued session parked on a short job id", func() {
	const (
		oldID   = "aaaaaaaa-1111-4222-8333-444444444444"
		newID   = "bbbbbbbb-1111-4222-8333-444444444444"
		otherID = "cccccccc-1111-4222-8333-444444444444"
		jobID   = "bbbbbbbb"
		storeID = "abcdef0123456789"
		oldTTY  = "/dev/ttys096"
		newTTY  = "/dev/ttys097"
	)
	started := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	startLayout := "Mon Jan 2 15:04:05 2006"

	var (
		ctx  context.Context
		root string
		dir  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		root = GinkgoT().TempDir()
		dir = GinkgoT().TempDir()
	})

	writeTranscript := func(sessionID, content string) {
		project := filepath.Join(root, "project")
		Expect(os.MkdirAll(project, 0o750)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(project, sessionID+".jsonl"), []byte(content), 0o600,
		)).To(Succeed())
	}
	continuedInTo := func(at, target string) string {
		return `{"type":"continued-in","timestamp":"` + at + `","sessionId":"` + oldID +
			`","continuedInSessionId":"` + target + `"}` + "\n"
	}
	writeRegistry := func(name, content string) {
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)).To(Succeed())
	}
	// The real registry shape: the background record carries the SHORT job id
	// (`jobId`), and the parked interactive record names the same short id in
	// `parkedJobId` — not the full session id.
	writeRealShape := func(parkedSessionID, parkedJobID string) {
		writeRegistry("bg.json", `{"sessionId":"`+newID+`","pid":`+
			strconv.Itoa(os.Getppid())+`,"kind":"bg","jobId":"`+jobID+`"}`)
		writeRegistry("interactive.json", `{"sessionId":"`+parkedSessionID+`","pid":`+
			strconv.Itoa(os.Getpid())+`,"kind":"interactive","parkedJobId":"`+parkedJobID+
			`","procStart":"`+started.Format(startLayout)+`"}`)
	}

	newCarrier := func(atPrompt bool) (*paneCarrier, *fakePaneWriter, *fakeTranscriptReader) {
		base := &fakePaneWriter{
			sessionTTY: map[string]string{newID: newTTY, oldID: oldTTY},
			entries: map[string]SessionEntry{
				newID: {SessionID: newID, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws"},
				oldID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes:        map[int]Pane{12: {PaneID: 12, TTYName: oldTTY}},
			composer:     map[int]ComposerState{12: ComposerEmpty},
			composerLine: map[int]string{},
		}
		fake := &fakeTranscriptReader{
			offsets:      map[string]int64{oldID: 100, newID: 100},
			holds:        map[string]bool{},
			holdsAny:     map[string]bool{},
			turnEnded:    map[string]bool{},
			atPrompt:     map[string]bool{newID: atPrompt},
			pollAnswered: map[string]bool{},
		}
		carrier := &paneCarrier{
			writer: &realLookupPaneWriter{
				fakePaneWriter: base,
				lookup: &wrapperPaneTextWriter{
					sessionsDirOverride: dir,
					dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
						return dtachProcRow{PID: pid, Started: started}, nil
					},
				},
			},
			transcripts: &parkedTranscript{
				fakeTranscriptReader: fake,
				chain:                chainReader(root),
				end:                  endReader(root),
			},
			submitWaitPolls: 3,
			submitAttempts:  2,
		}
		return carrier, base, fake
	}

	It(
		"types the answer once into the parked tab when the parked record names the short job id",
		func() {
			writeTranscript(oldID, continuedInTo("2026-01-02T10:00:00Z", newID))
			writeTranscript(
				newID,
				`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
			)
			writeRealShape(oldID, jobID)
			carrier, writer, fake := newCarrier(true)
			writer.onEnter = func() { fake.holdsAny[newID] = true }

			verdict, reason := carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
			)

			Expect(verdict).To(Equal(DeliveryOK), reason)
			Expect(nonEnterSends(writer.sent)).To(Equal(1), "typed once")
			Expect(writer.sent[0].pane).To(Equal(12),
				"the answer is typed into the parked interactive session's pane")
			Expect(writer.sent[0].text).To(ContainSubstring("allow"))
		},
	)

	It(
		"refuses when the short parkedJobId prefix fits but the parked transcript continued elsewhere",
		func() {
			writeTranscript(oldID, continuedInTo("2026-01-02T10:00:00Z", otherID))
			writeRealShape(oldID, jobID)
			carrier, writer, _ := newCarrier(true)

			verdict, reason := carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
			)

			Expect(verdict).To(Equal(DeliveryRefuse))
			Expect(reason).To(ContainSubstring("no pane on " + newTTY))
			Expect(writer.sent).To(BeEmpty())
		},
	)

	It("refuses when two interactive records name the same short job id", func() {
		writeTranscript(oldID, continuedInTo("2026-01-02T10:00:00Z", newID))
		writeTranscript(
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
		)
		writeRealShape(oldID, jobID)
		writeRegistry("interactive-2.json", `{"sessionId":"`+otherID+`","pid":`+
			strconv.Itoa(os.Getppid())+`,"kind":"interactive","parkedJobId":"`+jobID+
			`","procStart":"`+started.Format(startLayout)+`"}`)
		carrier, writer, _ := newCarrier(true)

		verdict, reason := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: newID, StoreItemID: storeID}, "allow", false,
		)

		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("no pane on " + newTTY))
		Expect(writer.sent).To(BeEmpty())
	})
})

var _ = Describe("transcriptEndsWithContinuedIn", func() {
	const (
		oldID = "aaaaaaaa-1111-4222-8333-444444444444"
		newID = "bbbbbbbb-1111-4222-8333-444444444444"
	)
	record := func(id string) string {
		return `{"type":"continued-in","timestamp":"2026-01-02T10:00:00Z","sessionId":"` + oldID +
			`","continuedInSessionId":"` + id + `"}` + "\n"
	}

	It("reports true when the last record is a continued-in to the new id", func() {
		tail := []byte(
			`{"type":"user","timestamp":"2026-01-02T09:59:00Z","message":{"role":"user","content":"hello"}}` + "\n" + record(
				newID,
			),
		)
		Expect(transcriptEndsWithContinuedIn(tail, newID)).To(BeTrue())
	})

	It("reports false when a record follows the continued-in", func() {
		tail := []byte(
			record(
				newID,
			) + `{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"later"}}` + "\n",
		)
		Expect(transcriptEndsWithContinuedIn(tail, newID)).To(BeFalse())
	})

	It("reports false when the continued-in names another session", func() {
		tail := []byte(record("cccccccc-1111-4222-8333-444444444444"))
		Expect(transcriptEndsWithContinuedIn(tail, newID)).To(BeFalse())
	})
})

// failedParkedWriter answers the parked lookup with a failed read.
type failedParkedWriter struct {
	*parkedPaneWriter
}

func (w *failedParkedWriter) ParkedSessionFor(
	_ context.Context,
	_ string,
) (SessionEntry, ParkedSessionState) {
	return SessionEntry{}, ParkedSessionLookupFailed
}

var _ = Describe("a failed parked-session lookup", func() {
	const (
		oldID = "aaaaaaaa-1111-4222-8333-444444444444"
		newID = "bbbbbbbb-1111-4222-8333-444444444444"
	)

	It("retries instead of refusing", func() {
		root := GinkgoT().TempDir()
		dir := filepath.Join(root, "project")
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, oldID+".jsonl"),
			[]byte(`{"type":"continued-in","timestamp":"2026-01-02T10:00:00Z","sessionId":"`+oldID+
				`","continuedInSessionId":"`+newID+`"}`+"\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, newID+".jsonl"),
			[]byte(
				`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
			),
			0o600,
		)).To(Succeed())

		base := &fakePaneWriter{
			sessionTTY: map[string]string{newID: "/dev/ttys097", oldID: "/dev/ttys096"},
			entries: map[string]SessionEntry{
				newID: {SessionID: newID, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws"},
				oldID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes:        map[int]Pane{12: {PaneID: 12, TTYName: "/dev/ttys096"}},
			composer:     map[int]ComposerState{12: ComposerEmpty},
			composerLine: map[int]string{},
		}
		fake := &fakeTranscriptReader{
			offsets:      map[string]int64{oldID: 100, newID: 100},
			holds:        map[string]bool{},
			holdsAny:     map[string]bool{},
			turnEnded:    map[string]bool{},
			atPrompt:     map[string]bool{newID: true},
			pollAnswered: map[string]bool{},
		}
		carrier := &paneCarrier{
			writer: &failedParkedWriter{
				parkedPaneWriter: &parkedPaneWriter{
					fakePaneWriter: base,
					parked: map[string]SessionEntry{
						newID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
					},
				},
			},
			transcripts: &parkedTranscript{
				fakeTranscriptReader: fake,
				chain:                chainReader(root),
				end:                  endReader(root),
			},
			submitWaitPolls: 3,
			submitAttempts:  2,
		}

		verdict, reason := carrier.TypeIntoPane(
			context.Background(),
			&PaneDelivery{SessionID: newID, StoreItemID: "abcdef0123456789"},
			"allow",
			false,
		)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("parked-session lookup failed"))
		Expect(base.sent).To(BeEmpty())
	})
})

var _ = Describe("Continuation", func() {
	const (
		first  = "aaaaaaaa-1111-4222-8333-444444444444"
		second = "bbbbbbbb-1111-4222-8333-444444444444"
	)

	var root string

	write := func(sessionID string, content string) {
		dir := filepath.Join(root, "project")
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		Expect(
			os.WriteFile(filepath.Join(dir, sessionID+".jsonl"), []byte(content), 0o600),
		).To(Succeed())
	}
	const (
		turn      = `{"type":"user","timestamp":"2026-12-29T10:00:00Z","message":{"role":"user","content":"hi"}}` + "\n"
		later     = `{"type":"user","timestamp":"2026-12-29T12:00:00Z","message":{"role":"user","content":"back"}}` + "\n"
		continued = `{"type":"continued-in","timestamp":"2026-12-29T11:00:00Z","sessionId":"` + first +
			`","continuedInSessionId":"` + second + `"}` + "\n"
	)

	BeforeEach(func() { root = GinkgoT().TempDir() })

	DescribeTable(
		"names the id the conversation goes on under",
		func(firstContent string, hasSecond bool, ids []string, current string, clear bool) {
			if firstContent != "" {
				write(first, firstContent)
			}
			if hasSecond {
				write(second, turn)
			}
			carrier := NewPaneCarrier(&fakePaneWriter{}, NewTranscriptReader(root), nil, nil)
			gotIDs, gotCurrent, gotClear := carrier.Continuation(first)
			Expect(gotIDs).To(Equal(ids))
			Expect(gotCurrent).To(Equal(current))
			Expect(gotClear).To(Equal(clear))
		},
		Entry("not continued", turn, false, []string{first}, first, true),
		Entry("no transcript yet", "", false, []string{first}, first, true),
		Entry("continued", turn+continued, true, []string{first, second}, second, true),
		Entry(
			"used again after its continuation",
			turn+continued+later,
			true,
			[]string{first, second},
			first,
			true,
		),
		Entry(
			"the successor has no transcript",
			turn+continued,
			false,
			[]string{first},
			first,
			false,
		),
	)
})

var _ = Describe("ParkedSessionFor", func() {
	const (
		newID = "bbbbbbbb-1111-4222-8333-444444444444"
		oldID = "aaaaaaaa-1111-4222-8333-444444444444"
		other = "cccccccc-1111-4222-8333-444444444444"
		jobID = "bbbbbbbb"
	)
	started := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	startLayout := "Mon Jan 2 15:04:05 2006"
	// fullIDRecord is the full-id form: parkedJobId names the session id itself.
	fullIDRecord := func(sessionID string, pid int, procStart string) string {
		return `{"sessionId":"` + sessionID + `","pid":` + strconv.Itoa(pid) +
			`,"parkedJobId":"` + newID + `","procStart":"` + procStart + `"}`
	}
	// shortIDRecord is the real registry shape: the parked interactive record
	// names the SHORT job id (the jobId of the background record).
	shortIDRecord := func(sessionID string, pid int, parkedJobID, procStart string) string {
		return `{"sessionId":"` + sessionID + `","pid":` + strconv.Itoa(pid) +
			`,"kind":"interactive","parkedJobId":"` + parkedJobID +
			`","procStart":"` + procStart + `"}`
	}
	// bgRecord is the background session's own registry record: its sessionId
	// is the new session id and its jobId is the short job id.
	bgRecord := func(sessionID, jobID string) string {
		return `{"sessionId":"` + sessionID + `","pid":` + strconv.Itoa(os.Getppid()) +
			`,"kind":"bg","jobId":"` + jobID + `"}`
	}
	writeFile := func(dir, name, content string) {
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)).To(Succeed())
	}
	writerFor := func(dir string) *wrapperPaneTextWriter {
		return &wrapperPaneTextWriter{
			sessionsDirOverride: dir,
			dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
				return dtachProcRow{PID: pid, Started: started}, nil
			},
		}
	}
	pidFile := strconv.Itoa(os.Getpid()) + ".json"
	parentFile := strconv.Itoa(os.Getppid()) + ".json"

	It("finds the parked record through the short jobId of the new session's record", func() {
		dir := GinkgoT().TempDir()
		writeFile(dir, "bg.json", bgRecord(newID, jobID))
		writeFile(
			dir,
			pidFile,
			shortIDRecord(oldID, os.Getpid(), jobID, started.Format(startLayout)),
		)

		entry, state := writerFor(dir).ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionFound))
		Expect(entry.SessionID).To(Equal(oldID))
	})

	It("accepts a short parkedJobId prefix when the new session's record has no jobId", func() {
		dir := GinkgoT().TempDir()
		writeFile(
			dir,
			pidFile,
			shortIDRecord(oldID, os.Getpid(), jobID, started.Format(startLayout)),
		)

		entry, state := writerFor(dir).ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionFound))
		Expect(entry.SessionID).To(Equal(oldID))
	})

	It("refuses a parkedJobId shorter than the short job id", func() {
		dir := GinkgoT().TempDir()
		writeFile(
			dir,
			pidFile,
			shortIDRecord(oldID, os.Getpid(), "bbbb", started.Format(startLayout)),
		)

		_, state := writerFor(dir).ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionNotFound))
	})

	It("refuses a prefix parkedJobId when the new session's record names another jobId", func() {
		dir := GinkgoT().TempDir()
		writeFile(dir, "bg.json", bgRecord(newID, "dddddddd"))
		writeFile(
			dir,
			pidFile,
			shortIDRecord(oldID, os.Getpid(), jobID, started.Format(startLayout)),
		)

		_, state := writerFor(dir).ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionNotFound))
	})

	It("refuses when two parked records name the same short job id", func() {
		dir := GinkgoT().TempDir()
		writeFile(dir, "bg.json", bgRecord(newID, jobID))
		writeFile(
			dir,
			pidFile,
			shortIDRecord(oldID, os.Getpid(), jobID, started.Format(startLayout)),
		)
		writeFile(
			dir,
			parentFile,
			shortIDRecord(other, os.Getppid(), jobID, started.Format(startLayout)),
		)

		_, state := writerFor(dir).ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionNotFound))
	})

	It("still finds a parked record whose parkedJobId is the full session id", func() {
		dir := GinkgoT().TempDir()
		writeFile(
			dir,
			pidFile,
			fullIDRecord(oldID, os.Getpid(), started.Format(startLayout)),
		)

		entry, state := writerFor(dir).ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionFound))
		Expect(entry.SessionID).To(Equal(oldID))
	})

	It("refuses when two parked records name the full session id", func() {
		dir := GinkgoT().TempDir()
		writeFile(
			dir,
			pidFile,
			fullIDRecord(oldID, os.Getpid(), started.Format(startLayout)),
		)
		writeFile(
			dir,
			parentFile,
			fullIDRecord(other, os.Getppid(), started.Format(startLayout)),
		)

		_, state := writerFor(dir).ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionNotFound))
	})

	It("refuses when the process start time differs from the record", func() {
		dir := GinkgoT().TempDir()
		writeFile(
			dir,
			pidFile,
			fullIDRecord(oldID, os.Getpid(), started.Add(-time.Hour).Format(startLayout)),
		)

		_, state := writerFor(dir).ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionNotFound))
	})

	It("reports a lookup failure when the registry cannot be read", func() {
		_, state := writerFor(filepath.Join(GinkgoT().TempDir(), "missing")).
			ParkedSessionFor(context.Background(), newID)

		Expect(state).To(Equal(ParkedSessionLookupFailed))
	})
})
