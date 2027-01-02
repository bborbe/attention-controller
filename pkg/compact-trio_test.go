// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"os"
	"path/filepath"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// trioCarrier records every bare send and answers Locate with a fixed pane.
type trioCarrier struct {
	sent    []string
	bare    []bool
	itemIDs []string
	pane    int
	verdict pkg.DeliveryVerdict
	// typing, when set, is what TypeIntoPane answers without recording a send.
	typing pkg.DeliveryVerdict
	// queueing, when set, makes the session inbox hold every command.
	queueing bool
}

func (c *trioCarrier) AcquireTyping(_ context.Context, _ string) (func(), bool) {
	return func() {}, true
}

func (c *trioCarrier) TypeIntoPane(
	_ context.Context,
	delivery *pkg.PaneDelivery,
	text string,
	bare bool,
) (pkg.DeliveryVerdict, string) {
	if c.typing != "" {
		return c.typing, "scripted"
	}
	if delivery.InboxItemID == "" && c.queueing {
		delivery.InboxItemID = "item"
		c.sent = append(c.sent, text)
		return pkg.DeliveryBusy, "waits in the session inbox"
	}
	if delivery.InboxItemID != "" {
		if c.queueing {
			return pkg.DeliveryBusy, "waits in the session inbox"
		}
		return pkg.DeliveryOK, "ran"
	}
	c.sent = append(c.sent, text)
	c.bare = append(c.bare, bare)
	c.itemIDs = append(c.itemIDs, delivery.StoreItemID)
	return pkg.DeliveryOK, "ok"
}

func (c *trioCarrier) Locate(
	_ context.Context,
	_ *pkg.PaneDelivery,
) (pkg.DeliveryVerdict, int, string) {
	if c.verdict != "" {
		return c.verdict, 0, "scripted"
	}
	return pkg.DeliveryOK, c.pane, "ok"
}

// trioWriter is a PaneTextWriter whose composer the spec drives.
type trioWriter struct {
	composer pkg.ComposerState
}

func (w *trioWriter) Activate(_ context.Context, _ string) error { return nil }

func (w *trioWriter) SendText(_ context.Context, _ int, _ string) error { return nil }

func (w *trioWriter) ComposerState(_ context.Context, _ int) pkg.ComposerState {
	return w.composer
}

func (w *trioWriter) ObserveComposer(_ context.Context, _ int) pkg.ComposerObservation {
	return pkg.ComposerObservation{State: w.composer}
}

func (w *trioWriter) Text(_ context.Context, _ int) (string, bool) { return "", false }

func (w *trioWriter) PaneTTY(_ context.Context, _ int) string { return "" }

func (w *trioWriter) ListPanes(_ context.Context) (map[int]pkg.Pane, error) {
	return map[int]pkg.Pane{}, nil
}

func (w *trioWriter) SessionTTY(_ context.Context, _ string) string { return "" }

func (w *trioWriter) SessionTTYLookup(
	_ context.Context,
	_ string,
) (string, pkg.SessionTTYState) {
	return "", pkg.SessionTTYNoTerminal
}

func (w *trioWriter) SessionPane(_ context.Context, _ string) pkg.SessionPaneResult {
	return pkg.SessionPaneResult{}
}

func (w *trioWriter) SessionEntry(_ context.Context, _ string) (pkg.SessionEntry, bool) {
	return pkg.SessionEntry{}, false
}

// appendTranscriptRecords appends records to the session transcript and stamps
// its mtime. It never rewrites the file, so a byte mark taken before the
// records still points at them.
func appendTranscriptRecords(path string, records string, modified stdtime.Time) {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	Expect(err).NotTo(HaveOccurred())
	_, err = file.WriteString(records)
	Expect(err).NotTo(HaveOccurred())
	Expect(file.Close()).To(Succeed())
	Expect(os.Chtimes(path, modified, modified)).To(Succeed())
}

// completeCommandRecords are the harness records that prove a command's own
// turn started and finished.
func completeCommandRecords(command string) string {
	return `{"type":"user","message":{"role":"user","content":"<command-name>` +
		command + `</command-name>"}}` + "\n" +
		`{"type":"system","subtype":"turn_duration"}` + "\n"
}

// compactCommandRecords is the `/compact` local command's own record. It emits
// no `turn_duration` — its completion record is the `compact_boundary` the
// compaction writes.
func compactCommandRecords() string {
	return `{"type":"user","message":{"role":"user","content":"<command-name>/compact</command-name>"}}` + "\n"
}

// appendBoundaryRecord appends one `compact_boundary` record.
func appendBoundaryRecord(path string, modified stdtime.Time) {
	appendTranscriptRecords(
		path,
		"{\"type\":\"system\",\"subtype\":\"compact_boundary\"}\n",
		modified,
	)
}

var _ = Describe("compact trio", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		pane      = 4242
	)

	var (
		store          *mocks.AttentionStore
		carrier        *trioCarrier
		writer         *trioWriter
		transcripts    pkg.TranscriptReader
		transcriptPath string
		root           string
		now            stdtime.Time
		clock          libtime.CurrentDateTimeGetter
		job            pkg.CompactTrioJob
	)

	// writeTranscript rewrites the session transcript and stamps its mtime, so
	// the reader's quiet gate sees exactly what the spec wants it to see.
	writeTranscript := func(body string, modified stdtime.Time) {
		Expect(os.WriteFile(transcriptPath, []byte(body), 0o600)).To(Succeed())
		Expect(os.Chtimes(transcriptPath, modified, modified)).To(Succeed())
	}

	// completeCommand appends the harness records that prove command's own turn
	// started and finished: the `<command-name>` prompt record and its
	// turn_duration. A real session writes them after the command is typed.
	completeCommand := func(command string, modified stdtime.Time) {
		appendTranscriptRecords(transcriptPath, completeCommandRecords(command), modified)
	}

	// compactCommand appends `/compact`'s own command record. Its completion is
	// the `compact_boundary` appended separately.
	compactCommand := func(modified stdtime.Time) {
		appendTranscriptRecords(transcriptPath, compactCommandRecords(), modified)
	}

	// appendBoundary appends one `compact_boundary` record.
	appendBoundary := func(modified stdtime.Time) {
		appendTranscriptRecords(
			transcriptPath,
			"{\"type\":\"system\",\"subtype\":\"compact_boundary\"}\n",
			modified,
		)
	}

	// approvedCompactItem is a session-raised compact card the operator approved.
	approvedCompactItem := func() pkg.Item {
		item := pkg.Item{
			ItemID:          "item-1",
			DedupKey:        pkg.DedupKey("compact-approval:" + sessionID),
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			State:           pkg.AnsweredState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "Compact now", Recommended: true},
				{Label: "Not now"},
			},
			Answer: &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
		}
		answered := libtime.DateTime(now)
		item.AnsweredAt = &answered
		return item
	}

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		carrier = &trioCarrier{pane: pane}
		writer = &trioWriter{composer: pkg.ComposerEmpty}
		now = stdtime.Date(2026, 11, 19, 12, 0, 0, 0, stdtime.UTC)
		clock = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(now)
		})

		root = GinkgoT().TempDir()
		transcriptPath = filepath.Join(root, "project", sessionID+".jsonl")
		Expect(os.MkdirAll(filepath.Dir(transcriptPath), 0o750)).To(Succeed())
		// A transcript last written two minutes ago is idle: the quiet window is
		// 90 s, so the gate is open from the first tick.
		writeTranscript("{\"type\":\"user\"}\n", now.Add(-2*stdtime.Minute))
		transcripts = pkg.NewTranscriptReader(root)

		job = pkg.NewCompactTrioJob(
			store, carrier, writer, transcripts, pkg.CompactTrioInterval, clock,
		)
	})

	It("TestTrioSendsThreeBareCommandsInOrder — three sends, in order, each unprefixed", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)

		for i := 0; i < len(pkg.CompactTrioCommands); i++ {
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			// Advance the clock past the quiet window so the next gate can open.
			now = now.Add(pkg.CompactTrioQuiet)
			// The session runs the command to completion; `post-compact`
			// additionally needs a new compaction boundary.
			switch i {
			case 0:
				completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
			case 1:
				compactCommand(now.Add(-2 * stdtime.Minute))
				appendBoundary(now.Add(-2 * stdtime.Minute))
			}
		}

		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
		Expect(carrier.bare).To(Equal([]bool{true, true, true}))
	})

	It("keeps its position while another delivery types into the session", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
		carrier.typing = pkg.DeliveryBusy
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(0))

		carrier.typing = ""
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
	})

	It(
		"TestTrioKeepsTheMarkWhenASendIsNotAccepted — a busy tick does not advance the byte mark",
		func() {
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)

			// prepare-compact is sent and its turn completes.
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
			now = now.Add(pkg.CompactTrioQuiet)
			completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))

			// /compact cannot be typed this tick: another delivery is typing, so
			// nothing was sent and the mark must not move past prepare-compact's own
			// turn.
			carrier.typing = pkg.DeliveryBusy
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))

			// The next tick types it: the gate still sees prepare-compact's own
			// completed turn.
			carrier.typing = ""
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
		},
	)

	It(
		"TestTrioAfterARestartWaitsForAnUnfinishedCommand — a restart does not retype into a running turn",
		func() {
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)

			// The previous process sent prepare-compact and its turn is still
			// running: the transcript carries the command record with no completion
			// record after it.
			appendTranscriptRecords(
				transcriptPath,
				`{"type":"user","message":{"role":"user","content":"<command-name>/vault-cli:prepare-compact</command-name>"}}`+"\n",
				now.Add(-2*stdtime.Minute),
			)

			// A restarted job has no in-memory progress: the transcript is the only
			// proof of the previous command's turn.
			restarted := pkg.NewCompactTrioJob(
				store, carrier, writer, transcripts, pkg.CompactTrioInterval, clock,
			)
			Expect(restarted.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(BeEmpty())

			// The turn finishes: the restarted job may type again.
			appendTranscriptRecords(
				transcriptPath,
				"{\"type\":\"system\",\"subtype\":\"turn_duration\"}\n",
				now.Add(-2*stdtime.Minute),
			)
			Expect(restarted.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
		},
	)

	It("TestTrioWaitsForABusyComposer — nothing is typed into a composer holding text", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
		writer.composer = pkg.ComposerBusy

		Expect(job.AdvanceOnce(context.Background())).To(Succeed())

		Expect(carrier.sent).To(BeEmpty())
	})

	It("TestTrioWaitsForTheTranscriptToGoQuiet — a session mid-turn is not typed into", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
		// The transcript was written a moment ago: a turn is running.
		writeTranscript("{\"type\":\"user\"}\n", now.Add(-stdtime.Second))

		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(BeEmpty())

		// Past the quiet window, the same card advances.
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
	})

	It(
		"TestTrioWaitsForThePreviousCommandToFinish — /compact is not sent while prepare-compact still runs",
		func() {
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)

			// Step 1: prepare-compact is typed.
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))

			// The 9b4cdc8c sequence: prepare-compact started at 00:46:19Z and its
			// turn is still running. The transcript already carries the command's
			// own prompt record, but its mtime is older than the quiet window — the
			// turn's next record is not written yet — so the old silence alone
			// reads "idle".
			appendTranscriptRecords(
				transcriptPath,
				"{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"<command-name>/vault-cli:prepare-compact</command-name>\"}}\n",
				now.Add(-2*stdtime.Minute),
			)
			now = now.Add(3 * stdtime.Second)

			// The previous command has started but not finished: nothing is sent.
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))

			// Still in flight a minute later: still nothing.
			now = now.Add(stdtime.Minute)
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))

			// The turn finishes: the transcript now carries its completion record
			// and the session is idle again, so /compact goes out.
			appendTranscriptRecords(
				transcriptPath,
				"{\"type\":\"system\",\"subtype\":\"turn_duration\"}\n",
				now.Add(-2*stdtime.Minute),
			)
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
		},
	)

	It("TestTrioWithholdsPostCompactWithoutABoundary — no boundary, no third command", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)

		// Steps 1 and 2 land with the transcript quiet.
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		now = now.Add(pkg.CompactTrioQuiet)
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
		compactCommand(now.Add(-2 * stdtime.Minute))

		// No new boundary yet: `post-compact` is withheld.
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))

		// The compaction finishes and appends a boundary: the third command goes.
		appendBoundary(now.Add(-2 * stdtime.Minute))
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
	})

	It("TestTrioCountsTheBoundaryOfAQueuedCompact — /compact waited in the session inbox", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
		advance := func() {
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			now = now.Add(pkg.CompactTrioQuiet)
		}
		advance()
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		carrier.queueing = true
		advance()
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
		compactCommand(now.Add(-2 * stdtime.Minute))

		// It runs before the job asks again. A session that is busy must not stop the
		// job from asking, and the new boundary is not one from before.
		appendBoundary(now.Add(-2 * stdtime.Minute))
		writer.composer = pkg.ComposerBusy
		advance()
		carrier.queueing = false
		advance()
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
		writer.composer = pkg.ComposerEmpty
		advance()
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
	})

	It("TestTrioNeverRunsOnADecline — a non-recommended answer types no command", func() {
		item := approvedCompactItem()
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Not now"}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.AdvanceOnce(context.Background())).To(Succeed())

		Expect(carrier.sent).To(BeEmpty())
	})

	It("TestTrioIgnoresAnUnrelatedCard — the prefix, not the option shape, selects a trio", func() {
		item := approvedCompactItem()
		item.DedupKey = pkg.DedupKey("some-other-question")
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.AdvanceOnce(context.Background())).To(Succeed())

		Expect(carrier.sent).To(BeEmpty())
	})

	It(
		"TestTrioStopsRatherThanRecompactingOnABoundaryTimeout — never restarts after /compact",
		func() {
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)

			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			now = now.Add(pkg.CompactTrioQuiet)
			completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
			compactCommand(now.Add(-2 * stdtime.Minute))

			// The boundary never arrives; the wait ceiling passes.
			now = now.Add(pkg.CompactTrioBoundaryCeiling + stdtime.Second)
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())

			// It gives up instead of re-running `prepare-compact` and `/compact`,
			// which would compact the session a second time.
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
		},
	)

	It("TestTrioRestartsABusyFirstStep — a session busy at approval still gets compacted", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
		writer.composer = pkg.ComposerBusy

		// The first step waits past its ceiling with nothing sent, so it restarts
		// rather than abandoning the operator's approval.
		now = now.Add(pkg.CompactTrioIdleCeiling + stdtime.Second)
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(BeEmpty())

		// Once the composer clears, the sequence runs from the first command.
		writer.composer = pkg.ComposerEmpty
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
	})

	It(
		"TestTrioAbandonsAfterTheRestartCap — a session that never idles stops being retried",
		func() {
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
			writer.composer = pkg.ComposerBusy

			// One tick creates the progress record, then each further tick past the
			// ceiling spends one restart.
			for i := 0; i <= pkg.CompactTrioRestarts+1; i++ {
				now = now.Add(pkg.CompactTrioIdleCeiling + stdtime.Second)
				Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			}
			Expect(carrier.sent).To(BeEmpty())

			// Abandoned: a cleared composer no longer revives the sequence.
			writer.composer = pkg.ComposerEmpty
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(BeEmpty())
		},
	)

	It("TestTrioDropsAPaneLessCard — a session with no pane types nothing", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
		carrier.verdict = pkg.DeliveryNoPane

		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(BeEmpty())
	})

	It(
		"TestTrioSkipsACardAlreadyDeliveredByAPreviousProcess — the guard outlives a restart",
		func() {
			// The answered card stays on the board for up to an hour, so a restart
			// inside that window would otherwise re-run the whole trio and compact the
			// session a second time. The durable attempt record is what stops it.
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
			store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
				"item-1": {
					ItemID:  "item-1",
					Carrier: "attention-watcher:compact-trio",
					Status:  pkg.DeliveredStatus,
				},
			}, nil)

			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(BeEmpty())

			// And it stays skipped on later ticks.
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(BeEmpty())
		},
	)

	It("TestTrioRecordsItsOutcomeDurably — a delivered sequence writes an attempt", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)

		for i := 0; i < len(pkg.CompactTrioCommands); i++ {
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			now = now.Add(pkg.CompactTrioQuiet)
			switch i {
			case 0:
				completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
			case 1:
				compactCommand(now.Add(-2 * stdtime.Minute))
				appendBoundary(now.Add(-2 * stdtime.Minute))
			}
		}

		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, carrierName, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(carrierName).To(Equal("attention-watcher:compact-trio"))
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("TestTrioNeverApprovesADismissalOnAZeroOptionCard — skip is not an approval", func() {
		// A zero-option card approves on acknowledgement — but a DISMISSAL is not
		// an acknowledgement. Reading it as one is the measured 2026-10-17 defect:
		// every answer ran the sequence, and declining compacted the session.
		item := approvedCompactItem()
		item.Options = nil
		item.Answer = &pkg.Answer{Kind: pkg.SkipAnswerKind}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(BeEmpty())
	})

	It("TestTrioBoundsAnUnresolvablePane — a transient failure cannot retry forever", func() {
		store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
		carrier.verdict = pkg.DeliveryRetry

		// One tick creates the progress record, then each ceiling crossing spends
		// one restart until the sequence is abandoned.
		for i := 0; i <= pkg.CompactTrioRestarts+1; i++ {
			now = now.Add(pkg.CompactTrioIdleCeiling + stdtime.Second)
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		}
		Expect(carrier.sent).To(BeEmpty())

		// Abandoned: a resolvable pane no longer revives it.
		carrier.verdict = ""
		Expect(job.AdvanceOnce(context.Background())).To(Succeed())
		Expect(carrier.sent).To(BeEmpty())
	})

	It(
		"TestTrioNeverRestartsWhileACompactWaitsInTheInbox — a queued /compact is not sent twice",
		func() {
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)

			// prepare-compact runs.
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
			now = now.Add(pkg.CompactTrioQuiet)
			completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))

			// /compact is handed to the session inbox and still waits there.
			carrier.queueing = true
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))

			// The ceiling passes while /compact is still queued. The sequence ends
			// and never restarts from prepare-compact, which would compact the
			// session a second time.
			now = now.Add(pkg.CompactTrioIdleCeiling + stdtime.Second)
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			carrier.queueing = false
			for range 3 {
				now = now.Add(pkg.CompactTrioQuiet)
				Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			}
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
			Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
			_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
			Expect(outcome).To(Equal(pkg.FailedOutcome))
		},
	)

	It(
		"TestTrioNeverRestartsWhileAPrepareCompactWaitsInTheInbox — the queued command ends it",
		func() {
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
			carrier.queueing = true

			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))

			now = now.Add(pkg.CompactTrioIdleCeiling + stdtime.Second)
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			carrier.queueing = false
			now = now.Add(pkg.CompactTrioQuiet)
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
		},
	)

	It(
		"TestTrioBoundsAnUnreachableWrapperWithAnOpenGate — a wrapper that cannot be reached stops being retried",
		func() {
			store.ReadBoardReturns(pkg.Items{approvedCompactItem()}, nil)
			carrier.typing = pkg.DeliveryRetry

			// The gate stays open (the pane and the transcript are fine); the inbox
			// carrier answers DeliveryRetry. Each ceiling crossing spends one
			// restart until the sequence is abandoned.
			for i := 0; i <= pkg.CompactTrioRestarts+1; i++ {
				now = now.Add(pkg.CompactTrioIdleCeiling + stdtime.Second)
				Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			}
			Expect(carrier.sent).To(BeEmpty())

			// Abandoned: a reachable wrapper no longer revives it.
			carrier.typing = ""
			Expect(job.AdvanceOnce(context.Background())).To(Succeed())
			Expect(carrier.sent).To(BeEmpty())
		},
	)
})
