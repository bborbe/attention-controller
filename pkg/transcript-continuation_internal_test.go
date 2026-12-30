// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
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
		at.UTC().
			Format(time.RFC3339Nano) +
		`","sessionId":"` + "cccccccc-0000-0000-0000-000000000001" +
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

			Expect(
				reader.HoldsLineAcrossContinuation(asker, line, nil, asker, answerAt),
			).To(BeTrue())
		})

		It("does not count copied history before the continuation time", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			// The same line sits in the continued transcript, but its record is
			// copied history from before the continuation.
			writeTranscript(root, cont, timedUserLine(t0.Add(-10*time.Second), line))

			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, nil, asker, t0.Add(-20*time.Second),
			)).To(BeFalse())
		})

		It("never counts a line before the answer time", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, timedUserLine(t0.Add(10*time.Second), line))

			// The line is after the continuation but before the answer.
			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, nil, asker, t0.Add(20*time.Second),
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
				asker, line, nil, asker, t0.Add(5*time.Minute+5*time.Second),
			)).To(BeTrue())
		})

		It("stops on a continuation loop", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, continuationLine(t0.Add(time.Minute), cont, asker))

			chain := reader.continuationChain(asker)
			Expect(chain.Clear).To(BeFalse())
			Expect(
				reader.HoldsLineAcrossContinuation(asker, line, nil, asker, answerAt),
			).To(BeFalse())
		})

		It("never reports an answer that is in no transcript as delivered", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(
				root,
				cont,
				timedUserLine(answerAt.Add(time.Minute), "unrelated output"),
			)

			Expect(
				reader.HoldsLineAcrossContinuation(asker, line, nil, asker, answerAt),
			).To(BeFalse())
		})

		It(
			"keeps the asker's own transcript read unchanged: a timestamp-less record still matches",
			func() {
				// A mid-turn delivery can be recorded in a record with no timestamp
				// (api-request-blob). The continued-transcript floor must not apply to
				// the asker's own transcript: hiding this record would re-type an
				// answer that already landed.
				blob := `{"type":"api-request-blob","message":{"role":"user","content":[{"type":"text","text":"` + line + `"}]}}` + "\n"
				writeTranscript(root, asker, blob)

				Expect(
					reader.HoldsLineAcrossContinuation(asker, line, nil, asker, answerAt),
				).To(BeTrue())
			},
		)

		It("counts a timestamp-less record in the continued transcript", func() {
			// A mid-turn delivery can land in the continued transcript as an
			// api-request-blob record with no timestamp; it quotes the exact
			// delivered line and must still prove the answer.
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			blob := `{"type":"api-request-blob","message":{"role":"user","content":[{"type":"text","text":"` + line + `"}]}}` + "\n"
			writeTranscript(root, cont, blob)

			Expect(
				reader.HoldsLineAcrossContinuation(asker, line, nil, asker, answerAt),
			).To(BeTrue())
		})

		It("reports an unclear chain when several successors are named", func() {
			writeTranscript(
				root,
				asker,
				continuationLine(
					t0,
					asker,
					cont,
				)+continuationLine(
					t0.Add(time.Minute),
					asker,
					cont2,
				),
			)

			Expect(reader.continuationChain(asker).Clear).To(BeFalse())
		})

		It("reports an unclear chain when the continued transcript is missing", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))

			Expect(reader.continuationChain(asker).Clear).To(BeFalse())
		})
	})

	Describe("OffsetAcrossContinuation and the byte mark", func() {
		It("returns the newest session's file and size", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			contContent := timedUserLine(t0.Add(time.Minute), "output")
			writeTranscript(root, cont, contContent)

			mark, ok := reader.OffsetAcrossContinuation(asker)
			Expect(ok).To(BeTrue())
			Expect(mark.SessionID).To(Equal(cont))
			Expect(mark.Offset).To(Equal(int64(len(contContent))))
			Expect(mark.HasOffset).To(BeTrue())
		})

		It("applies a byte mark only to the file it was read from", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			// Filler after the line pushes it out of the reader's backup window
			// behind the mark, so a mark taken after it cannot see the line.
			contContent := timedUserLine(answerAt.Add(44*time.Second), line) +
				strings.Repeat(timedUserLine(answerAt.Add(45*time.Second), "later output"), 200)
			writeTranscript(root, cont, contContent)

			// A mark taken in the continued file AFTER the line must not count the
			// line: the mark belongs to that file.
			markAfter := int64(len(contContent))
			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, &markAfter, cont, answerAt,
			)).To(BeFalse())

			// A mark from the asker's own file is applied to the asker's file only;
			// the continued transcript is still read from the continuation time.
			oldMark := int64(0)
			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, &oldMark, asker, answerAt,
			)).To(BeTrue())
		})

		It(
			"ignores a mark from the continued file when reading the asker's own transcript",
			func() {
				// The line sits in the asker's own transcript; the mark is a positive
				// offset past it, read from the continued file. The mark belongs to
				// that file only, so the asker's transcript is read from its tail and
				// the line is found.
				askerContent := continuationLine(t0, asker, cont) +
					timedUserLine(answerAt.Add(44*time.Second), line) +
					strings.Repeat(timedUserLine(answerAt.Add(45*time.Second), "later output"), 200)
				writeTranscript(root, asker, askerContent)
				writeTranscript(root, cont, timedUserLine(t0.Add(time.Minute), "output"))

				markAfter := int64(len(askerContent))
				Expect(reader.HoldsLineAcrossContinuation(
					asker, line, &markAfter, cont, answerAt,
				)).To(BeTrue())
			},
		)

		It("applies a legacy mark with an empty session id to the asker's own file", func() {
			askerContent := continuationLine(t0, asker, cont) +
				timedUserLine(answerAt.Add(44*time.Second), line) +
				strings.Repeat(timedUserLine(answerAt.Add(45*time.Second), "later output"), 200)
			writeTranscript(root, asker, askerContent)
			writeTranscript(root, cont, timedUserLine(t0.Add(time.Minute), "output"))

			// An empty session id means the asker's own file: a mark before the
			// line finds it, a mark after it does not.
			before := int64(len(continuationLine(t0, asker, cont)))
			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, &before, "", answerAt,
			)).To(BeTrue())
			after := int64(len(askerContent))
			Expect(reader.HoldsLineAcrossContinuation(
				asker, line, &after, "", answerAt,
			)).To(BeFalse())
		})
	})

	Describe("transcriptBehind with a continued session", func() {
		It(
			"keeps an old-file mark behind inside the bound and past it uncertain, never typed again",
			func() {
				writeTranscript(root, asker, continuationLine(t0, asker, cont))
				writeTranscript(root, cont, timedUserLine(t0.Add(time.Minute), "output"))
				_, carrier := carrierForContinuation(GinkgoT(), root, asker, 7)
				now := t0.Add(time.Minute)
				carrier.now = func() time.Time { return now }

				delivery := &PaneDelivery{
					SessionID:          asker,
					PendingAt:          10,
					HasPendingAt:       true,
					PendingAtSessionID: asker,
					PendingAtTime:      t0,
				}
				Expect(carrier.transcriptBehind(delivery)).To(BeTrue(),
					"a mark from the old file counts as behind while the continued transcript flushes")
				Expect(carrier.markMoved(delivery)).To(BeTrue())

				now = t0.Add(AttentionDeliveryBound + time.Second)
				Expect(carrier.transcriptBehind(delivery)).To(BeFalse(),
					"past the bound the answer is uncertain, never waiting without end")
				Expect(carrier.markMoved(delivery)).To(BeTrue())
			},
		)

		It("treats an old record without a time as past the bound at once", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, timedUserLine(t0.Add(time.Minute), "output"))
			_, carrier := carrierForContinuation(GinkgoT(), root, asker, 7)

			delivery := &PaneDelivery{
				SessionID:          asker,
				PendingAt:          10,
				HasPendingAt:       true,
				PendingAtSessionID: asker,
			}
			Expect(carrier.transcriptBehind(delivery)).To(BeFalse())
			Expect(carrier.markMoved(delivery)).To(BeTrue())
		})

		It("does not treat a line without a byte mark as moved", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, timedUserLine(t0.Add(time.Minute), "output"))
			_, carrier := carrierForContinuation(GinkgoT(), root, asker, 7)

			delivery := &PaneDelivery{SessionID: asker}
			Expect(carrier.markMoved(delivery)).To(BeFalse(),
				"a line that never had a byte mark has no file it was read from")
			Expect(carrier.transcriptBehind(delivery)).To(BeFalse())
		})

		It("compares a mark from the continued file with that file", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, timedUserLine(t0.Add(time.Minute), "output"))
			_, carrier := carrierForContinuation(GinkgoT(), root, asker, 7)

			mark := carrier.transcriptMark(asker)
			Expect(mark.SessionID).To(Equal(cont))
			behind := &PaneDelivery{
				SessionID:          asker,
				PendingAt:          mark.Offset - 10,
				HasPendingAt:       true,
				PendingAtSessionID: cont,
			}
			Expect(carrier.transcriptBehind(behind)).To(BeTrue(),
				"10 bytes back is inside the lag window")
			elapsed := &PaneDelivery{
				SessionID:          asker,
				PendingAt:          mark.Offset - transcriptLagBytes,
				HasPendingAt:       true,
				PendingAtSessionID: cont,
			}
			Expect(carrier.transcriptBehind(elapsed)).To(BeFalse(),
				"a full lag window of growth has elapsed")
		})
	})

	Describe("a bare line whose session continued (both carrier callers)", func() {
		var (
			ctx        context.Context
			writer     *fakePaneWriter
			transcript *fakeTranscriptReader
			carrier    *paneCarrier
			now        time.Time
		)
		BeforeEach(func() {
			ctx = context.Background()
			writer = &fakePaneWriter{
				sessionTTY: map[string]string{asker: "/dev/ttys004"},
				entries: map[string]SessionEntry{
					asker: {SessionID: asker, PID: 4242, Entrypoint: "cli"},
				},
				panes:        map[int]Pane{7: {PaneID: 7, TTYName: "/dev/ttys004"}},
				composer:     map[int]ComposerState{7: ComposerEmpty},
				composerLine: map[int]string{},
			}
			transcript = &fakeTranscriptReader{
				offsets:       map[string]int64{asker: 100},
				holds:         map[string]bool{},
				holdsAny:      map[string]bool{},
				markSessionID: map[string]string{asker: cont},
			}
			now = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
			carrier = &paneCarrier{
				writer:             writer,
				transcripts:        transcript,
				submitPollInterval: 0,
				submitWaitPolls:    3,
				submitAttempts:     2,
				now:                func() time.Time { return now },
			}
		})
		pendingBare := func() *PaneDelivery {
			return &PaneDelivery{
				SessionID:          asker,
				Pane:               7,
				PendingLine:        "wake line",
				PendingAt:          10,
				HasPendingAt:       true,
				PendingAtSessionID: asker,
				PendingAtTime:      now,
			}
		}

		It(
			"pane route: waits inside the bound, then uncertain — no second line, no Enter, next answer delivers",
			func() {
				delivery := pendingBare()
				verdict, reason := carrier.TypeIntoPane(ctx, delivery, "wake line", true)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("transcript still behind — waiting"))
				Expect(writer.sent).To(BeEmpty())

				now = now.Add(AttentionDeliveryBound + time.Second)
				verdict, reason = carrier.TypeIntoPane(ctx, delivery, "wake line", true)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("delivery uncertain"))
				Expect(writer.sent).To(BeEmpty(), "no second line, no Enter")

				// The next answer for the session is not blocked.
				transcript.holdsAny[asker] = true
				next := &PaneDelivery{SessionID: asker, Pane: 7, StoreItemID: "abcdef0123456789"}
				verdict, reason = carrier.TypeIntoPane(ctx, next, "allow", false)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
			},
		)

		It("dtach route: waits inside the bound, then uncertain — no second line", func() {
			delivery := pendingBare()
			obs := ComposerObservation{State: ComposerEmpty, Live: true}
			verdict, reason := carrier.dtachPendingLineVerdict(
				ctx, delivery, "wake line", true, "aaaaaaaa", obs,
			)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("transcript still behind — waiting"))

			now = now.Add(AttentionDeliveryBound + time.Second)
			verdict, reason = carrier.dtachPendingLineVerdict(
				ctx, delivery, "wake line", true, "aaaaaaaa", obs,
			)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("delivery uncertain"))
			Expect(writer.sent).To(BeEmpty())
		})

		It(
			"pane route: a bare line with no byte mark is delivered after the session continued, never uncertain",
			func() {
				delivery := &PaneDelivery{SessionID: asker, Pane: 7, PendingLine: "wake line"}
				verdict, reason := carrier.TypeIntoPane(ctx, delivery, "wake line", true)
				Expect(verdict).To(Equal(DeliveryOK), reason)
				Expect(reason).NotTo(ContainSubstring("delivery uncertain"))
				Expect(writer.sent).To(HaveLen(2))
				Expect(writer.sent[0].text).To(Equal("wake line"))
				Expect(writer.sent[1].text).To(Equal("\r"))
			},
		)

		It(
			"dtach route: a bare line with no byte mark is delivered after the session continued, never uncertain",
			func() {
				delivery := &PaneDelivery{SessionID: asker, PendingLine: "wake line"}
				obs := ComposerObservation{State: ComposerEmpty, Live: true}
				verdict, reason := carrier.dtachPendingLineVerdict(
					ctx, delivery, "wake line", true, "aaaaaaaa", obs,
				)
				Expect(
					verdict,
				).To(BeEmpty(), "no verdict: the line is typed, never uncertain: %s", reason)
				Expect(delivery.PendingLine).To(BeEmpty(), "the mark-less marker is cleared")
			},
		)

		It(
			"keeps the marked behaviour: a mark in the old file is still uncertain past the bound",
			func() {
				delivery := pendingBare()
				now = now.Add(AttentionDeliveryBound + time.Second)
				verdict, reason := carrier.TypeIntoPane(ctx, delivery, "wake line", true)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("delivery uncertain"))
				Expect(writer.sent).To(BeEmpty())
			},
		)
	})

	Describe("a continued session after a restart (typed-line record routes)", func() {
		const (
			pane   = 7
			socket = "/tmp/cc-detach-501/cc-100.sock"
		)
		var (
			ctx        context.Context
			now        time.Time
			recordAt   time.Time
			store      *fakePaneTypedLineStore
			transcript *fakeTranscriptReader
		)
		lineOld := "attention gate: aaaaaaaaaaaaaaaa (worker): 5 minutes"
		lineNew := "attention gate: bbbbbbbbbbbbbbbb (worker): 5 minutes"
		lineNext := "attention gate: cccccccccccccccc (worker): 5 minutes"

		BeforeEach(func() {
			ctx = context.Background()
			now = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
			recordAt = now
			store = &fakePaneTypedLineStore{}
			transcript = &fakeTranscriptReader{
				offsets:       map[string]int64{asker: 100},
				holds:         map[string]bool{},
				holdsAny:      map[string]bool{},
				markSessionID: map[string]string{asker: cont},
			}
		})

		typedRecord := func(line string) PaneTypedLine {
			at := libtime.DateTime(recordAt)
			return PaneTypedLine{
				SessionID: asker, Line: line, Bare: true, At: 10, HasAt: true,
				AtSessionID: asker, AtTime: &at,
			}
		}
		paneWriter := func(composerLine string) *fakePaneWriter {
			return &fakePaneWriter{
				sessionTTY: map[string]string{asker: "/dev/ttys004"},
				entries: map[string]SessionEntry{
					asker: {SessionID: asker, PID: 4242, Entrypoint: "cli"},
				},
				panes:        map[int]Pane{pane: {PaneID: pane, TTYName: "/dev/ttys004"}},
				composer:     map[int]ComposerState{pane: ComposerBusy},
				composerLine: map[int]string{pane: composerLine},
			}
		}
		dtachWriter := func(composerLine string) *fakeDtachWriter {
			base := &fakePaneWriter{
				sessionTTY: map[string]string{asker: "/dev/ttys004"},
				entries: map[string]SessionEntry{
					asker: {SessionID: asker, PID: 4242, Entrypoint: "cli"},
				},
				panes:        map[int]Pane{},
				composer:     map[int]ComposerState{},
				composerLine: map[int]string{},
				sessionPanes: map[string]SessionPaneResult{
					asker: {Found: false, Reason: "no-pane"},
				},
			}
			w := &fakeDtachWriter{
				fakePaneWriter: base,
				sockets:        map[string]string{asker: socket},
				statuses:       map[string]string{asker: "idle"},
				terminals:      map[string]string{socket: "none"},
				screens:        []string{dtachScreen(composerLine)},
				screenOK:       true,
			}
			w.onSend = func(text string) {
				if text == "\r" {
					w.screens = []string{dtachScreen("")}
					return
				}
				w.screens = []string{dtachScreen(text)}
			}
			return w
		}
		newCarrier := func(writer PaneTextWriter) *paneCarrier {
			return &paneCarrier{
				writer: writer, transcripts: transcript, typedLines: store,
				submitPollInterval: 0, submitWaitPolls: 2, submitAttempts: 2,
				now: func() time.Time { return now },
			}
		}

		It("round-trips the mark time and session through the real store", func() {
			ctx := context.Background()
			db, err := libboltkv.OpenTemp(ctx)
			Expect(err).To(BeNil())
			DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
			realStore := NewAttentionStore(
				db, NewItemIDGenerator(), crashLiveChecker{},
				libtime.NewCurrentDateTime(), libtime.Duration(15*60*1e9),
			)
			Expect(realStore.RecordTypedLine(ctx, pane, typedRecord(lineOld))).To(Succeed())

			restored, err := realStore.TypedLines(ctx)
			Expect(err).To(BeNil())
			record, ok := restored[pane]
			Expect(ok).To(BeTrue())
			Expect(record.AtSessionID).To(Equal(asker))
			Expect(record.AtTime).NotTo(BeNil())
			Expect(record.AtTime.Time().Equal(recordAt)).To(BeTrue())
			typed := typedLineOf(record)
			Expect(typed.atSessionID).To(Equal(asker))
			Expect(typed.atTime).To(Equal(recordAt))
		})

		It(
			"pane route: a visible stranded line whose session continued is finished with one Enter, never retyped, and the next answer is delivered",
			func() {
				writer := paneWriter(lineOld)
				store.lines = map[int]PaneTypedLine{pane: typedRecord(lineOld)}
				carrier := newCarrier(writer)

				verdict, reason := carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker, Pane: pane}, lineNew, true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sent).To(HaveLen(3))
				Expect(writer.sent[0].text).To(Equal("\r"),
					"the stranded line is submitted with one Enter, never retyped")
				Expect(writer.sent[1].text).To(Equal(lineNew))

				verdict, reason = carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker, Pane: pane}, lineNext, true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sent).To(HaveLen(5))
				Expect(writer.sent[3].text).To(Equal(lineNext))
			},
		)

		It(
			"pane route: a short draft of the stranded line is completed, then submitted with one Enter, and the next answer is delivered",
			func() {
				short := lineOld[:len(lineOld)-4]
				writer := paneWriter(short)
				writer.appendOnSend = true
				store.lines = map[int]PaneTypedLine{pane: typedRecord(lineOld)}
				carrier := newCarrier(writer)

				verdict, reason := carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker, Pane: pane}, lineNew, true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sent).To(HaveLen(4))
				Expect(writer.sent[0].text).To(Equal(lineOld[len(short):]),
					"only the missing rest is typed")
				Expect(writer.sent[1].text).To(Equal("\r"))
				Expect(writer.sent[2].text).To(Equal(lineNew))
			},
		)

		It(
			"dtach route: a visible stranded line whose session continued is finished with one Enter, never retyped, and the next answer is delivered",
			func() {
				writer := dtachWriter(lineOld)
				store.lines = map[int]PaneTypedLine{dtachTypedKey(asker): typedRecord(lineOld)}
				carrier := newCarrier(writer)

				verdict, reason := carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker}, lineNew, true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sends).To(HaveLen(3))
				Expect(writer.sends[0]).To(Equal(dtachSent{socket: socket, text: "\r"}),
					"the stranded line is submitted with one Enter, never retyped")
				Expect(writer.sends[1]).To(Equal(dtachSent{socket: socket, text: lineNew}))

				verdict, reason = carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker}, lineNext, true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sends).To(HaveLen(5))
				Expect(writer.sends[3]).To(Equal(dtachSent{socket: socket, text: lineNext}))
			},
		)

		It(
			"joined-lines route: visible joined lines whose session continued get their one Enter, never retyped, and the next answer is delivered",
			func() {
				writer := paneWriter(lineOld + lineNew)
				record := typedRecord(lineNew)
				record.Earlier = []PaneTypedLine{typedRecord(lineOld)}
				store.lines = map[int]PaneTypedLine{pane: record}
				carrier := newCarrier(writer)

				verdict, reason := carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker, Pane: pane}, lineNext, true,
				)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("got the one Enter for joined carrier lines"))
				Expect(writer.sent).To(HaveLen(1))
				Expect(writer.sent[0].text).To(Equal("\r"),
					"one Enter for the joined lines, never retyped")

				verdict, reason = carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker, Pane: pane}, lineNext, true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sent).To(HaveLen(3))
				Expect(writer.sent[1].text).To(Equal(lineNext))
			},
		)

		It(
			"pane route: a box empty with a mark from the old file waits inside the bound, is uncertain past it with the record cleared, and the next answer is delivered",
			func() {
				writer := paneWriter("")
				writer.composer[pane] = ComposerEmpty
				store.lines = map[int]PaneTypedLine{pane: typedRecord(lineOld)}
				carrier := newCarrier(writer)
				delivery := &PaneDelivery{
					SessionID: asker, Pane: pane, PendingLine: lineOld,
					PendingAt: 10, HasPendingAt: true,
					PendingAtSessionID: asker, PendingAtTime: recordAt,
				}

				now = recordAt.Add(time.Second)
				verdict, reason := carrier.TypeIntoPane(ctx, delivery, lineOld, true)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("transcript still behind — waiting"))
				Expect(writer.sent).To(BeEmpty(), "nothing typed")

				now = recordAt.Add(AttentionDeliveryBound + time.Second)
				verdict, reason = carrier.TypeIntoPane(ctx, delivery, lineOld, true)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("delivery uncertain"))
				Expect(writer.sent).To(BeEmpty(), "nothing typed")
				Expect(store.lines).NotTo(HaveKey(pane), "the record is cleared")

				verdict, reason = carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker, Pane: pane}, lineNext, true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sent).To(HaveLen(2))
				Expect(writer.sent[0].text).To(Equal(lineNext))
			},
		)

		It(
			"dtach route: a box empty with a mark from the old file waits inside the bound, is uncertain past it with the record cleared, and the next answer is delivered",
			func() {
				writer := dtachWriter("")
				store.lines = map[int]PaneTypedLine{dtachTypedKey(asker): typedRecord(lineOld)}
				carrier := newCarrier(writer)
				delivery := &PaneDelivery{
					SessionID: asker, PendingLine: lineOld,
					PendingAt: 10, HasPendingAt: true,
					PendingAtSessionID: asker, PendingAtTime: recordAt,
				}

				now = recordAt.Add(time.Second)
				verdict, reason := carrier.TypeIntoPane(ctx, delivery, lineOld, true)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("transcript still behind — waiting"))
				Expect(writer.sends).To(BeEmpty(), "nothing written")

				now = recordAt.Add(AttentionDeliveryBound + time.Second)
				verdict, reason = carrier.TypeIntoPane(ctx, delivery, lineOld, true)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("delivery uncertain"))
				Expect(writer.sends).To(BeEmpty(), "nothing written")
				Expect(store.lines).NotTo(HaveKey(dtachTypedKey(asker)), "the record is cleared")

				verdict, reason = carrier.TypeIntoPane(
					ctx,
					&PaneDelivery{SessionID: asker},
					lineNext,
					true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sends).To(HaveLen(2))
				Expect(writer.sends[0]).To(Equal(dtachSent{socket: socket, text: lineNext}))
			},
		)

		It(
			"an old record without a time is past the bound at once — uncertain, nothing typed, next answer delivered",
			func() {
				writer := paneWriter("")
				writer.composer[pane] = ComposerEmpty
				carrier := newCarrier(writer)
				delivery := &PaneDelivery{
					SessionID: asker, Pane: pane, PendingLine: lineOld,
					PendingAt: 10, HasPendingAt: true, PendingAtSessionID: asker,
				}

				verdict, reason := carrier.TypeIntoPane(ctx, delivery, lineOld, true)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("delivery uncertain"))
				Expect(writer.sent).To(BeEmpty())

				verdict, reason = carrier.TypeIntoPane(
					ctx, &PaneDelivery{SessionID: asker, Pane: pane}, lineNext, true,
				)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", reason)
				Expect(writer.sent[0].text).To(Equal(lineNext))
			},
		)
	})

	Describe("PollAnsweredAcrossContinuation", func() {
		const itemID = "abcdef0123456789abcdef0123456789"
		pollUse := `{"type":"assistant","timestamp":"2026-12-29T11:25:33.000Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"attention-ask poll abcdef0123456789abcdef0123456789"}}]}}` + "\n"
		pollResult := `{"type":"user","timestamp":"2026-12-29T11:25:33.500Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ANSWERED: option: allow"}]}}` + "\n"

		It("finds a poll ANSWERED result in the continued transcript", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, pollUse+pollResult)

			Expect(reader.PollAnswered(asker, itemID, answerAt)).To(BeFalse())
			Expect(reader.PollAnsweredAcrossContinuation(asker, itemID, answerAt)).To(BeTrue())
		})

		It("does not count a poll result copied from before the continuation", func() {
			writeTranscript(root, asker, continuationLine(t0, asker, cont))
			writeTranscript(root, cont, pollUse+pollResult)

			Expect(reader.PollAnsweredAcrossContinuation(
				asker, itemID, t0.Add(10*time.Minute),
			)).To(BeFalse())
		})
	})

	Describe("AtPromptAcrossContinuation", func() {
		// A transcript whose last turn-boundary record is a turn end: the
		// session is sitting at its prompt.
		atPromptContent := `{"type":"assistant","timestamp":"2026-12-29T11:24:00Z"}` + "\n" +
			`{"type":"system","subtype":"turn_duration","timestamp":"2026-12-29T11:24:01Z"}` + "\n"
		// A transcript whose last turn-boundary record is turn activity: the
		// session is mid-turn when it continues.
		midTurnContent := `{"type":"user","timestamp":"2026-12-29T11:24:00Z"}` + "\n"

		It("reads the newest transcript when the old one ends with continued-in", func() {
			writeTranscript(root, asker, midTurnContent+continuationLine(t0, asker, cont))
			writeTranscript(root, cont, atPromptContent)

			// The old transcript alone reads mid-turn: the bug this read closes.
			Expect(reader.AtPrompt(asker)).To(BeFalse())
			Expect(reader.AtPromptAcrossContinuation(asker)).To(BeTrue())
		})

		It("reads the newest transcript of a chain of several continuations", func() {
			writeTranscript(root, asker, midTurnContent+continuationLine(t0, asker, cont))
			writeTranscript(
				root,
				cont,
				midTurnContent+continuationLine(t0.Add(time.Minute), cont, cont2),
			)
			writeTranscript(root, cont2, atPromptContent)

			Expect(reader.AtPromptAcrossContinuation(asker)).To(BeTrue())
		})

		It("is false when the newest transcript is mid-turn", func() {
			writeTranscript(root, asker, atPromptContent+continuationLine(t0, asker, cont))
			writeTranscript(root, cont, midTurnContent)

			// The old transcript alone would read at-prompt: never decide from it.
			Expect(reader.AtPrompt(asker)).To(BeTrue())
			Expect(reader.AtPromptAcrossContinuation(asker)).To(BeFalse())
		})

		It("refuses on an unclear chain: a continuation loop", func() {
			writeTranscript(root, asker, midTurnContent+continuationLine(t0, asker, cont))
			writeTranscript(
				root,
				cont,
				atPromptContent+continuationLine(t0.Add(time.Minute), cont, asker),
			)

			Expect(reader.AtPromptAcrossContinuation(asker)).To(BeFalse())
		})

		It("refuses on an unclear chain: several successors are named", func() {
			writeTranscript(
				root,
				asker,
				midTurnContent+continuationLine(t0, asker, cont)+
					continuationLine(t0.Add(time.Minute), asker, cont2),
			)
			writeTranscript(root, cont, atPromptContent)
			writeTranscript(root, cont2, atPromptContent)

			Expect(reader.AtPromptAcrossContinuation(asker)).To(BeFalse())
		})

		It("refuses on an unclear chain: the continued transcript is unreadable", func() {
			writeTranscript(root, asker, midTurnContent+continuationLine(t0, asker, cont))
			// cont's transcript is missing.

			Expect(reader.AtPromptAcrossContinuation(asker)).To(BeFalse())
		})

		It("keeps the single-transcript behaviour for a session that never continued", func() {
			writeTranscript(root, asker, atPromptContent)
			Expect(reader.AtPromptAcrossContinuation(asker)).To(BeTrue())

			writeTranscript(root, cont, midTurnContent)
			Expect(reader.AtPromptAcrossContinuation(cont)).To(BeFalse())
		})

		It("is false for an absent session", func() {
			Expect(reader.AtPromptAcrossContinuation(
				"99999999-9999-9999-9999-999999999999",
			)).To(BeFalse())
		})
	})
})
