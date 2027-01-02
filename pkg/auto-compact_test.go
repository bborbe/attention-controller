// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// autoCompactSubject is one session's scripted structural subject.
type autoCompactSubject struct {
	goal  string
	topic string
}

// autoCompactScope is a GoalScope plus TopicOwner, scripted per session.
type autoCompactScope struct {
	goalOwners  map[string]string
	subjects    map[string]autoCompactSubject
	topicOwners map[string]string
}

func (s *autoCompactScope) Subject(session string) (string, string, bool) {
	if v, ok := s.subjects[session]; ok {
		return v.goal, v.topic, true
	}
	return "", "", false
}

func (s *autoCompactScope) Foreign(_, _ string) (string, bool, bool) {
	return "", false, false
}

func (s *autoCompactScope) SessionResolved(_ string) bool { return true }

func (s *autoCompactScope) GoalOwner(session string) (string, bool) {
	if owner, ok := s.goalOwners[session]; ok {
		return owner, true
	}
	return "", false
}

func (s *autoCompactScope) TopicOf(goal string) (string, bool) {
	for _, v := range s.subjects {
		if v.goal == goal && v.topic != "" {
			return v.topic, true
		}
	}
	return "", false
}

func (s *autoCompactScope) TopicOwner(topic string) (string, bool) {
	if owner, ok := s.topicOwners[topic]; ok {
		return owner, true
	}
	return "", false
}

var _ = Describe("auto compact", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		pane      = 4242
	)

	var (
		ctx            context.Context
		store          *mocks.AttentionStore
		records        *mocks.SessionRecordStore
		carrier        *trioCarrier
		writer         *trioWriter
		transcripts    pkg.TranscriptReader
		transcriptPath string
		contextDir     string
		bookPath       string
		book           pkg.AutoCompactBook
		scope          *autoCompactScope
		live           map[string]bool
		liveness       *mocks.SessionLivenessChecker
		now            stdtime.Time
		clock          libtime.CurrentDateTimeGetter
		crossing       pkg.ContextCrossingJob
		job            pkg.CompactTrioJob
	)

	writeTranscript := func(body string, modified stdtime.Time) {
		Expect(os.WriteFile(transcriptPath, []byte(body), 0o600)).To(Succeed())
		Expect(os.Chtimes(transcriptPath, modified, modified)).To(Succeed())
	}

	writeState := func(sessionID string, tokens int) {
		body := fmt.Sprintf(
			`{"session_id":%q,"session_name":"worker","total_input_tokens":%d}`,
			sessionID,
			tokens,
		)
		Expect(
			os.WriteFile(filepath.Join(contextDir, sessionID+".json"), []byte(body), 0o600),
		).To(Succeed())
		stampModTime(filepath.Join(contextDir, sessionID+".json"))
	}

	// newCompactJob builds a compact job over the given book. The first job uses
	// the shared in-memory book; a restarted job is built over a FRESH book
	// reloaded from disk, the way the controller constructs it after a restart.
	newCompactJobWithBook := func(b pkg.AutoCompactBook) pkg.CompactTrioJob {
		return pkg.NewCompactTrioJob(
			store,
			carrier,
			writer,
			transcripts,
			pkg.CompactTrioInterval,
			clock,
			pkg.WithCompactTrioAutoBook(b),
			pkg.WithCompactTrioSessionRecords(
				records,
				pkg.NewSessionRecordProjector(clock, libtime.Duration(stdtime.Hour)),
			),
			pkg.WithCompactTrioFailureNotifier(
				pkg.NewStoreAutoCompactFailureNotifier(store, scope, liveness),
			),
		)
	}
	newCompactJob := func() pkg.CompactTrioJob {
		return newCompactJobWithBook(book)
	}
	restartedCompactJob := func() pkg.CompactTrioJob {
		return newCompactJobWithBook(pkg.NewAutoCompactBook(bookPath, clock))
	}

	// completeCommand appends the harness records that prove command's own turn
	// started and finished.
	completeCommand := func(command string, modified stdtime.Time) {
		appendTranscriptRecords(transcriptPath, completeCommandRecords(command), modified)
	}

	// compactCommand appends `/compact`'s own command record. Its completion is
	// the `compact_boundary` appended separately.
	compactCommand := func(modified stdtime.Time) {
		appendTranscriptRecords(transcriptPath, compactCommandRecords(), modified)
	}

	// driveTrio runs the three commands to delivery, advancing the clock past
	// the quiet window and writing the compaction boundary `/compact` produces.
	driveTrio := func(j pkg.CompactTrioJob) {
		for i := 0; i < len(pkg.CompactTrioCommands); i++ {
			Expect(j.AdvanceOnce(ctx)).To(Succeed())
			now = now.Add(pkg.CompactTrioQuiet)
			switch i {
			case 0:
				completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
			case 1:
				compactCommand(now.Add(-2 * stdtime.Minute))
				appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
			}
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		store = &mocks.AttentionStore{}
		records = &mocks.SessionRecordStore{}
		carrier = &trioCarrier{pane: pane}
		writer = &trioWriter{composer: pkg.ComposerEmpty}
		now = stdtime.Date(2026, 12, 25, 12, 0, 0, 0, stdtime.UTC)
		clock = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(now)
		})

		root := GinkgoT().TempDir()
		transcriptPath = filepath.Join(root, "project", sessionID+".jsonl")
		Expect(os.MkdirAll(filepath.Dir(transcriptPath), 0o750)).To(Succeed())
		writeTranscript("{\"type\":\"user\"}\n", now.Add(-2*stdtime.Minute))
		transcripts = pkg.NewTranscriptReader(root)

		contextDir = filepath.Join(root, "context")
		Expect(os.MkdirAll(contextDir, 0o750)).To(Succeed())
		writeState(sessionID, 600000)

		bookPath = filepath.Join(root, "state", pkg.AutoCompactBookFileName)
		book = pkg.NewAutoCompactBook(bookPath, clock)
		scope = &autoCompactScope{
			goalOwners:  map[string]string{},
			subjects:    map[string]autoCompactSubject{},
			topicOwners: map[string]string{},
		}
		live = map[string]bool{sessionID: true}
		liveness = &mocks.SessionLivenessChecker{}
		liveness.IsLiveCalls(func(_ context.Context, id string) bool {
			return live[id]
		})

		crossing = pkg.NewContextCrossingJob(
			contextDir,
			pkg.NewAutoCompactSink(book),
			liveness,
			500000,
			stdtime.Hour,
			filepath.Join(root, "state", pkg.ContextCrossingBookFileName),
		)
		job = newCompactJob()
	})

	It(
		"TestAutoCompactIdleCrossingCompactsWithoutAnOperatorCard — three commands, no card",
		func() {
			Expect(crossing.ScanOnce(ctx)).To(Succeed())
			pending, err := book.Pending(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(Equal([]string{sessionID}))

			driveTrio(job)

			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
			Expect(carrier.bare).To(Equal([]bool{true, true, true}))
			Expect(store.PushCallCount()).To(Equal(0), "no card targets the operator or anyone")
		},
	)

	It("TestAutoCompactBusySessionIsLeftAloneThenCompactedOnce", func() {
		writeTranscript("{\"type\":\"user\"}\n", now.Add(-stdtime.Second))
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(BeEmpty(), "a running turn is not typed into")

		now = now.Add(pkg.CompactTrioQuiet)
		driveTrio(job)
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))

		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands), "exactly once")
	})

	It("TestAutoCompactOpenQuestionIsLeftAloneThenCompactedOnce", func() {
		records.GetReturns(pkg.SessionRecord{
			SessionID:  sessionID,
			ObservedAt: libtime.DateTime(now),
			Question: &pkg.SessionRecordQuestion{
				ID:   "q-1",
				Kind: pkg.ChoiceSessionRecordQuestionKind,
			},
		}, true, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(BeEmpty(), "a session holding an open question is not typed into")

		records.GetReturns(pkg.SessionRecord{
			SessionID:  sessionID,
			ObservedAt: libtime.DateTime(now),
		}, true, nil)
		now = now.Add(pkg.CompactTrioQuiet)
		driveTrio(job)
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
	})

	It("TestAutoCompactComposerTextIsLeftAloneThenCompactedOnce", func() {
		writer.composer = pkg.ComposerBusy
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(BeEmpty(), "text in the input line is never submitted")

		writer.composer = pkg.ComposerEmpty
		now = now.Add(pkg.CompactTrioQuiet)
		driveTrio(job)
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
	})

	It("TestAutoCompactRestartAfterDeliveryDoesNotCompactTwice", func() {
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		driveTrio(job)
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))

		restarted := restartedCompactJob()
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands), "no second run after a restart")
	})

	It(
		"TestAutoCompactFailureCardsTheLiveOwningManager — exactly one card, not operator-only",
		func() {
			scope.goalOwners[sessionID] = "mgr-1"
			scope.subjects[sessionID] = autoCompactSubject{goal: "Goal A"}
			live["mgr-1"] = true
			carrier.verdict = pkg.DeliveryNoPane

			Expect(crossing.ScanOnce(ctx)).To(Succeed())
			Expect(job.AdvanceOnce(ctx)).To(Succeed())

			Expect(store.PushCallCount()).To(Equal(1))
			_, request := store.PushArgsForCall(0)
			Expect(request.OperatorOnly).To(BeFalse(), "a live manager owns the failure")
			Expect(request.DedupKey).To(Equal(pkg.DedupKey("compact-failed:" + sessionID)))

			now = now.Add(pkg.CompactTrioQuiet)
			Expect(job.AdvanceOnce(ctx)).To(Succeed())
			Expect(store.PushCallCount()).To(Equal(1), "exactly one card per failed crossing")
		},
	)

	It("TestAutoCompactFailureCardsTheOperatorWhenNoManagerIsLive — operator-only", func() {
		carrier.verdict = pkg.DeliveryNoPane

		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())

		Expect(store.PushCallCount()).To(Equal(1))
		_, request := store.PushArgsForCall(0)
		Expect(request.OperatorOnly).To(BeTrue(), "no live manager owns the failure")
	})

	It("TestAutoCompactFailureCardsTheLiveTopicManagerWhenNoGoalManagerIsLive", func() {
		scope.subjects[sessionID] = autoCompactSubject{goal: "Goal A", topic: "Topic A"}
		scope.topicOwners["Topic A"] = "mgr-topic"
		live["mgr-topic"] = true
		carrier.verdict = pkg.DeliveryNoPane

		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())

		Expect(store.PushCallCount()).To(Equal(1))
		_, request := store.PushArgsForCall(0)
		Expect(request.OperatorOnly).To(BeFalse(), "a live topic manager owns the failure")
	})

	It(
		"TestAutoCompactReArmsOnSubThresholdReading — a dropped crossing clears the pending entry",
		func() {
			Expect(crossing.ScanOnce(ctx)).To(Succeed())
			pending, err := book.Pending(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(Equal([]string{sessionID}))

			writeState(sessionID, 100000)
			Expect(crossing.ScanOnce(ctx)).To(Succeed())

			pending, err = book.Pending(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(BeEmpty())
		},
	)

	It("TestAutoCompactBookSurvivesARestart — the pending entry is read from disk", func() {
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		reloaded := pkg.NewAutoCompactBook(bookPath, clock)
		pending, err := reloaded.Pending(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(Equal([]string{sessionID}))
	})

	It(
		"TestAutoCompactSurvivesASubThresholdReadingBetweenCompactAndPostCompact — post-compact still runs",
		func() {
			Expect(crossing.ScanOnce(ctx)).To(Succeed())

			// Step 0: prepare-compact; step 1: /compact.
			Expect(job.AdvanceOnce(ctx)).To(Succeed())
			now = now.Add(pkg.CompactTrioQuiet)
			completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
			Expect(job.AdvanceOnce(ctx)).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
			compactCommand(now.Add(-2 * stdtime.Minute))

			// The compaction drops the token count below the threshold: the
			// crossing job re-arms and asks the book to clear. The running entry
			// must survive so the sequence can finish.
			writeState(sessionID, 100000)
			Expect(crossing.ScanOnce(ctx)).To(Succeed())

			now = now.Add(pkg.CompactTrioQuiet)
			appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
			Expect(job.AdvanceOnce(ctx)).To(Succeed())
			Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))

			// The next sub-threshold tick clears the delivered entry, so a later
			// crossing enqueues fresh instead of being blocked by it.
			Expect(crossing.ScanOnce(ctx)).To(Succeed())
			writeState(sessionID, 600000)
			Expect(crossing.ScanOnce(ctx)).To(Succeed())
			pending, err := book.Pending(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(Equal([]string{sessionID}))
		},
	)

	It("TestAutoCompactRestartMidSequenceDoesNotRerunTheTrio", func() {
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))

		restarted := restartedCompactJob()
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]), "no second prepare-compact")

		Expect(store.PushCallCount()).To(Equal(1), "the interrupted sequence is reported")
		_, request := store.PushArgsForCall(0)
		Expect(request.DedupKey).To(Equal(pkg.DedupKey("compact-failed:" + sessionID)))
	})

	It("TestAutoCompactRestartMidSequenceWithApprovedCardDoesNotStartASecondTrio", func() {
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // prepare-compact sent; entry running
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))

		// An approved compact card for the same session exists when the controller
		// restarts: the previous process's running sequence owns the session, so
		// the card must not start a second trio and the interrupted entry is
		// reported instead.
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		restarted := restartedCompactJob()
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed())
		Expect(
			carrier.sent,
		).To(Equal(pkg.CompactTrioCommands[:1]), "the card starts no second trio")
		Expect(store.PushCallCount()).To(Equal(1), "the interrupted sequence is reported")
		_, request := store.PushArgsForCall(0)
		Expect(request.DedupKey).To(Equal(pkg.DedupKey("compact-failed:" + sessionID)))

		// The card is settled, so a later tick starts nothing either.
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
		Expect(store.PushCallCount()).To(Equal(1))
	})

	It("TestAutoCompactBookReadErrorDoesNotLoseTheBook", func() {
		// A directory at the book path makes the read fail.
		Expect(os.MkdirAll(bookPath, 0o750)).To(Succeed())
		fresh := pkg.NewAutoCompactBook(bookPath, clock)
		_, err := fresh.Pending(ctx)
		Expect(err).To(HaveOccurred())

		// The next call retries the read and sees the real book.
		Expect(os.Remove(bookPath)).To(Succeed())
		Expect(
			os.WriteFile(
				bookPath,
				[]byte(`{"entries":{"`+sessionID+`":{"state":"pending"}}}`),
				0o600,
			),
		).To(Succeed())
		pending, err := fresh.Pending(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(Equal([]string{sessionID}))
	})

	It("TestAutoCompactBookClearKeepsARunningEntryAndClearsTheRest", func() {
		Expect(book.Enqueue(ctx, "sid-a")).To(Succeed())
		Expect(book.Enqueue(ctx, "sid-b")).To(Succeed())
		Expect(book.MarkStarted(ctx, "sid-b")).To(Succeed())

		Expect(book.Clear(ctx, "sid-a")).To(Succeed())
		Expect(book.Clear(ctx, "sid-b")).To(Succeed())

		pending, err := book.Pending(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(Equal([]string{"sid-b"}), "a running sequence is not cleared")

		Expect(book.MarkDelivered(ctx, "sid-b")).To(Succeed())
		Expect(book.Clear(ctx, "sid-b")).To(Succeed())
		_, ok, err := book.State(ctx, "sid-b")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	It("TestAutoCompactBookClearKeepsAnUnnotifiedFailedEntry", func() {
		Expect(book.Enqueue(ctx, "sid-a")).To(Succeed())
		Expect(book.MarkFailed(ctx, "sid-a", "pane refused")).To(Succeed())

		Expect(book.Clear(ctx, "sid-a")).To(Succeed())
		state, ok, err := book.State(ctx, "sid-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue(), "an unnotified failure keeps its retryable card")
		Expect(state).To(Equal(pkg.AutoCompactFailed))

		Expect(book.MarkNotified(ctx, "sid-a")).To(Succeed())
		Expect(book.Clear(ctx, "sid-a")).To(Succeed())
		_, ok, err = book.State(ctx, "sid-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse(), "once notified, a sub-threshold reading clears it")
	})

	It("TestAutoCompactBookTerminalMarkDoesNotResurrectAClearedEntry", func() {
		Expect(book.Enqueue(ctx, "sid-a")).To(Succeed())
		Expect(book.Clear(ctx, "sid-a")).To(Succeed())

		Expect(book.MarkDelivered(ctx, "sid-a")).To(Succeed())
		_, ok, err := book.State(ctx, "sid-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	It("TestAutoCompactCarrierKeyIsUniquePerCrossing", func() {
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		driveTrio(job)
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))

		// The sub-threshold reading clears the delivered entry; a later crossing
		// enqueues a fresh generation. One compact tick with the entry cleared
		// drops the in-memory finished guard (as the 2 s job tick does in
		// production before the next crossing arrives).
		writeState(sessionID, 100000)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		writeState(sessionID, 600000)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // prepare-compact
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // /compact
		compactCommand(now.Add(-2 * stdtime.Minute))
		now = now.Add(pkg.CompactTrioQuiet)
		appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
		appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // post-compact
		Expect(carrier.sent).To(HaveLen(6))

		// The carrier key of the second crossing differs from the first's, so a
		// stale submit-intent from the first cannot match the second.
		Expect(carrier.itemIDs[0]).NotTo(Equal(carrier.itemIDs[3]))
	})

	It("TestAutoCompactCardArrivingMidAutoSequenceIsSettledNotRerun", func() {
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // prepare-compact
		now = now.Add(pkg.CompactTrioQuiet)
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // /compact
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
		compactCommand(now.Add(-2 * stdtime.Minute))

		// An approved compact card for the same session arrives mid-sequence.
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		now = now.Add(pkg.CompactTrioQuiet)
		appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands), "only the auto trio ran")

		// A later tick starts no second trio for the card.
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
	})

	It("TestAutoCompactCardApprovedWhileTheAutoEntryIsOnlyPendingStillCompacts", func() {
		// The mock store must keep the attempt records the way the real store does:
		// a delivered card record is what settles the auto entry on a later tick.
		reports := map[pkg.ItemID]*pkg.DeliveryReport{}
		store.RecordAttemptWithReasonCalls(
			func(
				_ context.Context,
				itemID pkg.ItemID,
				carrierName string,
				outcome pkg.DeliveryOutcome,
				reason string,
				_ string,
			) (*pkg.DeliveryAttempt, error) {
				attempted := libtime.DateTime(now)
				status := pkg.DeliveredStatus
				if outcome != pkg.DeliveredOutcome {
					status = pkg.FailedStatus
				}
				reports[itemID] = &pkg.DeliveryReport{
					ItemID:      itemID,
					Carrier:     carrierName,
					Status:      status,
					Reason:      reason,
					AttemptedAt: &attempted,
				}
				return &pkg.DeliveryAttempt{
					ItemID:  itemID,
					Carrier: carrierName,
					Outcome: outcome,
				}, nil
			},
		)
		store.DeliveryReportsCalls(
			func(_ context.Context, _ pkg.Items) (map[pkg.ItemID]*pkg.DeliveryReport, error) {
				return reports, nil
			},
		)

		// The transcript is busy, so the auto path probes the pending entry and
		// sends nothing.
		writeTranscript("{\"type\":\"user\"}\n", now.Add(-stdtime.Second))
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(BeEmpty(), "the busy session was only probed")

		// The operator approves a compact card for the same session while the auto
		// entry is still pending (never started). A probed entry owns nothing: the
		// card's trio must run, not be settled delivered without sending.
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(BeEmpty(), "the busy transcript still blocks the card")

		now = now.Add(pkg.CompactTrioQuiet)
		driveTrio(job)

		Expect(
			carrier.sent,
		).To(Equal(pkg.CompactTrioCommands), "the approved card compacted the session")
		pending, err := book.Pending(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty(), "the card's delivery settles the pending auto entry")
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactDelivered))
	})

	It("TestAutoCompactOpenQuestionReadErrorBlocks", func() {
		records.GetReturns(
			pkg.SessionRecord{},
			false,
			errors.New("record store unavailable"),
		)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(BeEmpty(), "a record read error blocks the gate")
	})

	It("TestAutoCompactStaleOpenQuestionDoesNotBlock", func() {
		records.GetReturns(pkg.SessionRecord{
			SessionID:  sessionID,
			ObservedAt: libtime.DateTime(now.Add(-2 * stdtime.Hour)),
			Question: &pkg.SessionRecordQuestion{
				ID:   "q-1",
				Kind: pkg.ChoiceSessionRecordQuestionKind,
			},
		}, true, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))
	})

	It("TestAutoCompactFailureFallsBackFromDeadGoalManagerToLiveTopicManager", func() {
		scope.goalOwners[sessionID] = "mgr-dead"
		scope.subjects[sessionID] = autoCompactSubject{goal: "Goal A", topic: "Topic A"}
		scope.topicOwners["Topic A"] = "mgr-topic"
		live["mgr-topic"] = true
		carrier.verdict = pkg.DeliveryNoPane

		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())

		Expect(store.PushCallCount()).To(Equal(1))
		_, request := store.PushArgsForCall(0)
		Expect(request.OperatorOnly).To(BeFalse(), "the live topic manager owns the failure")
	})

	It("TestAutoCompactBookSaveFailureRollsBackTheEntry", func() {
		Expect(os.MkdirAll(bookPath+".tmp", 0o750)).To(Succeed())
		fresh := pkg.NewAutoCompactBook(bookPath, clock)
		Expect(fresh.Enqueue(ctx, "sid-x")).To(HaveOccurred())
		_, ok, err := fresh.State(ctx, "sid-x")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse(), "the entry is rolled back after a failed save")

		Expect(os.Remove(bookPath + ".tmp")).To(Succeed())
		Expect(fresh.Enqueue(ctx, "sid-x")).To(Succeed())
		pending, err := fresh.Pending(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(Equal([]string{"sid-x"}))
	})

	It("TestAutoCompactFailureNotifyIsRetriedUntilItSucceeds", func() {
		carrier.verdict = pkg.DeliveryNoPane
		store.PushReturns(nil, errors.New("store unavailable"))

		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		failedAttempts := store.PushCallCount()
		Expect(failedAttempts).To(BeNumerically(">=", 1), "the push failed")

		// The next tick retries the failure card instead of dropping it.
		store.PushReturns(&pkg.Item{ItemID: "card-1"}, nil)
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		succeeded := store.PushCallCount()
		Expect(succeeded).To(BeNumerically(">", failedAttempts), "the failed push is retried")

		// Once pushed, no further attempt is made.
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(store.PushCallCount()).To(Equal(succeeded))
	})

	It("TestAutoCompactSettlesTheAutoEntryWhenACardAlreadyDelivered", func() {
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		attempted := libtime.DateTime(now.Add(stdtime.Minute))
		store.ReadBoardReturns(pkg.Items{item}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				ItemID:      "item-1",
				Carrier:     "attention-watcher:compact-trio",
				Status:      pkg.DeliveredStatus,
				AttemptedAt: &attempted,
			},
		}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())

		Expect(carrier.sent).To(BeEmpty(), "the delivered card already compacted the session")
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactDelivered))
	})

	It("TestAutoCompactStaleSettledCardDoesNotSettleALaterCrossing", func() {
		answered := libtime.DateTime(now.Add(-stdtime.Hour))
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		// The card's attempt predates the crossing being enqueued now: it settled
		// an EARLIER crossing and must not settle this one.
		stale := libtime.DateTime(now.Add(-stdtime.Hour))
		store.ReadBoardReturns(pkg.Items{item}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				ItemID:      "item-1",
				Carrier:     "attention-watcher:compact-trio",
				Status:      pkg.DeliveredStatus,
				AttemptedAt: &stale,
			},
		}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())

		Expect(
			carrier.sent,
		).To(Equal(pkg.CompactTrioCommands[:1]), "the new crossing runs its own trio")
	})

	It("TestAutoCompactFailedCardSettlesTheEntryFailedNotDelivered", func() {
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		attempted := libtime.DateTime(now.Add(stdtime.Minute))
		store.ReadBoardReturns(pkg.Items{item}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				ItemID:      "item-1",
				Carrier:     "attention-watcher:compact-trio",
				Status:      pkg.FailedStatus,
				Reason:      "pane refused",
				AttemptedAt: &attempted,
			},
		}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())

		Expect(carrier.sent).To(BeEmpty())
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactFailed), "a failed card must not read as delivered")
		Expect(store.PushCallCount()).To(Equal(1), "the failed crossing raises its failure card")
		_, request := store.PushArgsForCall(0)
		Expect(request.DedupKey).To(Equal(pkg.DedupKey("compact-failed:" + sessionID)))
	})

	It("TestAutoCompactCardOverlapIsOwnedByTheCardSequence", func() {
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		// Tick 1: the approved card owns the session; the auto entry is skipped.
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]))

		now = now.Add(pkg.CompactTrioQuiet)
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))

		now = now.Add(pkg.CompactTrioQuiet)
		compactCommand(now.Add(-2 * stdtime.Minute))
		appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))

		// The card's delivery settled the auto entry: no second trio on a later tick.
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
	})

	It("TestAutoCompactFailedSettleWriteIsRetriedNotWedged", func() {
		// A delivered card's attempt report settles the pending entry — but the
		// book save fails. The tick must not mark the entry finished: the next
		// tick retries the settle instead of leaving the entry pending forever.
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		attempted := libtime.DateTime(now)
		store.ReadBoardReturns(pkg.Items{item}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				ItemID:      "item-1",
				Carrier:     "attention-watcher:compact-trio",
				Status:      pkg.DeliveredStatus,
				AttemptedAt: &attempted,
			},
		}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(os.MkdirAll(bookPath+".tmp", 0o750)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(HaveOccurred())
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(
			state,
		).To(Equal(pkg.AutoCompactPending), "the failed settle write left the entry pending")

		Expect(os.Remove(bookPath + ".tmp")).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		state, ok, err = book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactDelivered), "the retry settled the entry")
	})

	It("TestAutoCompactFailedFailWriteIsRetriedNotWedged", func() {
		// A restart-left running entry is failed — but the book save fails. The
		// tick must not mark it finished: the next tick retries the fail instead
		// of wedging the entry as running forever.
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(book.MarkStarted(ctx, sessionID)).To(Succeed())
		restarted := restartedCompactJob()
		readState := func() (pkg.AutoCompactState, bool) {
			reloaded := pkg.NewAutoCompactBook(bookPath, clock)
			state, ok, err := reloaded.State(ctx, sessionID)
			Expect(err).NotTo(HaveOccurred())
			return state, ok
		}

		Expect(os.MkdirAll(bookPath+".tmp", 0o750)).To(Succeed())
		Expect(restarted.AdvanceOnce(ctx)).To(HaveOccurred())
		state, ok := readState()
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactRunning), "the failed write left the entry running")

		Expect(os.Remove(bookPath + ".tmp")).To(Succeed())
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed())
		state, ok = readState()
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactFailed), "the retry failed the interrupted sequence")
		Expect(store.PushCallCount()).To(Equal(1), "the failure card is pushed once")
	})

	It("TestAutoCompactFailedDeliveredWriteIsRetriedWithoutResending", func() {
		// The three commands are sent but the delivered settlement does not land:
		// the next tick retries the settlement and sends nothing again.
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		now = now.Add(pkg.CompactTrioQuiet)
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		now = now.Add(pkg.CompactTrioQuiet)
		compactCommand(now.Add(-2 * stdtime.Minute))
		appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
		Expect(os.MkdirAll(bookPath+".tmp", 0o750)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactRunning), "the delivered mark did not land")

		Expect(os.Remove(bookPath + ".tmp")).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands), "the retry sends nothing again")
		state, ok, err = book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactDelivered))
	})

	It("TestAutoCompactCardSettlementWriteFailureIsRetriedNotSwallowed", func() {
		// The mock store keeps the attempt records and models the held card: the
		// card leaves the board only when SettleAnswer closes it.
		reports := map[pkg.ItemID]*pkg.DeliveryReport{}
		store.RecordAttemptWithReasonCalls(
			func(
				_ context.Context,
				itemID pkg.ItemID,
				carrierName string,
				outcome pkg.DeliveryOutcome,
				reason string,
				_ string,
			) (*pkg.DeliveryAttempt, error) {
				attempted := libtime.DateTime(now)
				status := pkg.DeliveredStatus
				if outcome != pkg.DeliveredOutcome {
					status = pkg.FailedStatus
				}
				reports[itemID] = &pkg.DeliveryReport{
					ItemID:      itemID,
					Carrier:     carrierName,
					Status:      status,
					Reason:      reason,
					AttemptedAt: &attempted,
				}
				return &pkg.DeliveryAttempt{
					ItemID:  itemID,
					Carrier: carrierName,
					Outcome: outcome,
				}, nil
			},
		)
		store.DeliveryReportsCalls(
			func(_ context.Context, _ pkg.Items) (map[pkg.ItemID]*pkg.DeliveryReport, error) {
				return reports, nil
			},
		)

		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		cardOpen := true
		store.ReadBoardCalls(func(_ context.Context) (pkg.Items, error) {
			if cardOpen {
				return pkg.Items{item}, nil
			}
			return pkg.Items{}, nil
		})
		store.SettleAnswerCalls(func(_ context.Context, _ pkg.ItemID) (*pkg.Item, error) {
			cardOpen = false
			return &item, nil
		})
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		now = now.Add(pkg.CompactTrioQuiet)
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		now = now.Add(pkg.CompactTrioQuiet)
		compactCommand(now.Add(-2 * stdtime.Minute))
		appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
		Expect(os.MkdirAll(bookPath+".tmp", 0o750)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands))
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(
			state,
		).To(Equal(pkg.AutoCompactRunning), "the failed settlement left the claimed entry running")

		// The card stays held, so the next tick retries the settlement and sends
		// nothing again — the pending entry cannot outlive the card.
		Expect(os.Remove(bookPath + ".tmp")).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands), "the retry sends nothing again")
		state, ok, err = book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactDelivered))
	})

	It("TestAutoCompactFailedCardRaisesTheFailureCard", func() {
		// The approved card's own sequence fails (composer busy until abandoned)
		// while a pending auto entry exists: the card path pushes no manager card,
		// so the failed entry must raise the one failure card itself.
		writer.composer = pkg.ComposerBusy
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		for i := 0; i <= pkg.CompactTrioRestarts+1; i++ {
			now = now.Add(pkg.CompactTrioIdleCeiling + stdtime.Second)
			Expect(job.AdvanceOnce(ctx)).To(Succeed())
		}
		Expect(carrier.sent).To(BeEmpty())
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactFailed))
		Expect(store.PushCallCount()).To(Equal(1), "the failed crossing raises its failure card")
		_, request := store.PushArgsForCall(0)
		Expect(request.DedupKey).To(Equal(pkg.DedupKey("compact-failed:" + sessionID)))
	})

	It("TestAutoCompactCardKeepsTheAutoEntryThroughAReArmAndRaisesTheFailureCard", func() {
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		// The card's first command claims the pending entry as running.
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactRunning), "the card claimed the pending entry")

		now = now.Add(pkg.CompactTrioQuiet)
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // /compact
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))

		// /compact drops the token count below the threshold: the crossing re-arms.
		// The claimed entry must survive the Clear.
		writeState(sessionID, 100000)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		state, ok, err = book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(
			state,
		).To(Equal(pkg.AutoCompactRunning), "the re-arm did not clear the claimed entry")

		// post-compact is blocked (composer busy) past the boundary ceiling: the
		// card sequence fails and its SC4 failure card is raised.
		writer.composer = pkg.ComposerBusy
		now = now.Add(pkg.CompactTrioBoundaryCeiling + stdtime.Second)
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		state, ok, err = book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactFailed))
		Expect(store.PushCallCount()).To(Equal(1), "the failed card raises the SC4 failure card")
		_, request := store.PushArgsForCall(0)
		Expect(request.DedupKey).To(Equal(pkg.DedupKey("compact-failed:" + sessionID)))
	})

	It("TestAutoCompactFailedEntryIsNotWedgedWithoutAFailureNotifier", func() {
		noNotifier := pkg.NewCompactTrioJob(
			store,
			carrier,
			writer,
			transcripts,
			pkg.CompactTrioInterval,
			clock,
			pkg.WithCompactTrioAutoBook(book),
			pkg.WithCompactTrioSessionRecords(
				records,
				pkg.NewSessionRecordProjector(clock, libtime.Duration(stdtime.Hour)),
			),
		)
		carrier.verdict = pkg.DeliveryNoPane
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(noNotifier.AdvanceOnce(ctx)).To(Succeed())
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactFailed))
		Expect(store.PushCallCount()).To(Equal(0), "no notifier, no card")

		Expect(book.Clear(ctx, sessionID)).To(Succeed())
		_, ok, err = book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse(), "a failed entry without a notifier is not wedged")
	})

	It("TestAutoCompactFailedCardSettlementWriteFailureIsRetriedNotSwallowed", func() {
		// The mock store keeps the attempt records the way the real store does.
		reports := map[pkg.ItemID]*pkg.DeliveryReport{}
		store.RecordAttemptWithReasonCalls(
			func(
				_ context.Context,
				itemID pkg.ItemID,
				carrierName string,
				outcome pkg.DeliveryOutcome,
				reason string,
				_ string,
			) (*pkg.DeliveryAttempt, error) {
				attempted := libtime.DateTime(now)
				status := pkg.DeliveredStatus
				if outcome != pkg.DeliveredOutcome {
					status = pkg.FailedStatus
				}
				reports[itemID] = &pkg.DeliveryReport{
					ItemID:      itemID,
					Carrier:     carrierName,
					Status:      status,
					Reason:      reason,
					AttemptedAt: &attempted,
				}
				return &pkg.DeliveryAttempt{
					ItemID:  itemID,
					Carrier: carrierName,
					Outcome: outcome,
				}, nil
			},
		)
		store.DeliveryReportsCalls(
			func(_ context.Context, _ pkg.Items) (map[pkg.ItemID]*pkg.DeliveryReport, error) {
				return reports, nil
			},
		)

		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())

		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // prepare-compact; claims the entry
		now = now.Add(pkg.CompactTrioQuiet)
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // /compact
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))

		// post-compact is blocked (composer busy) past the boundary ceiling while
		// the book save fails: the card records its failure but cannot settle the
		// claimed running entry, so the card stays unfinished.
		writer.composer = pkg.ComposerBusy
		now = now.Add(pkg.CompactTrioBoundaryCeiling + stdtime.Second)
		Expect(os.MkdirAll(bookPath+".tmp", 0o750)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(
			state,
		).To(Equal(pkg.AutoCompactRunning), "the failed settlement left the claimed entry running")

		// The next tick retries the settlement from the card's failed report and
		// raises the failure card with the card's own reason — not the restart
		// wording the auto path would use.
		Expect(os.Remove(bookPath + ".tmp")).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		state, ok, err = book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactFailed))
		Expect(store.PushCallCount()).To(Equal(1), "the failed card raises its failure card")
		_, request := store.PushArgsForCall(0)
		Expect(request.DedupKey).To(Equal(pkg.DedupKey("compact-failed:" + sessionID)))
		Expect(strings.Contains(string(request.Payload), "no new compaction boundary")).To(BeTrue(),
			"the card's own failure reason is reported: %s", request.Payload)
		Expect(
			strings.Contains(string(request.Payload), "interrupted by a controller restart"),
		).To(BeFalse())
	})

	It("TestAutoCompactClearedEntryRaisesNoFailureCard", func() {
		// The auto entry is probed with the gate closed and then cleared by a
		// sub-threshold re-arm. The ceiling that follows must not raise a failure
		// card for a crossing that no longer needs a compaction.
		writer.composer = pkg.ComposerBusy
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())

		writeState(sessionID, 100000)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		_, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse(), "the re-arm cleared the pending entry")

		for i := 0; i <= pkg.CompactTrioRestarts+1; i++ {
			now = now.Add(pkg.CompactTrioIdleCeiling + stdtime.Second)
			Expect(job.AdvanceOnce(ctx)).To(Succeed())
		}
		Expect(store.PushCallCount()).To(Equal(0), "no failure card for a cleared crossing")
	})

	It("TestAutoCompactRestartAfterCardClaimIsOwnedByTheCard", func() {
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // prepare-compact; claims the entry
		now = now.Add(pkg.CompactTrioQuiet)
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		Expect(job.AdvanceOnce(ctx)).To(Succeed()) // /compact
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))
		compactCommand(now.Add(-2 * stdtime.Minute))

		// The controller restarts while the card owns the claimed running entry:
		// the claim is durable, so the card stays the owner and the auto path
		// neither fails the entry nor raises a failure card.
		restarted := restartedCompactJob()
		readState := func() (pkg.AutoCompactState, bool) {
			reloaded := pkg.NewAutoCompactBook(bookPath, clock)
			state, ok, err := reloaded.State(ctx, sessionID)
			Expect(err).NotTo(HaveOccurred())
			return state, ok
		}
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed())
		Expect(store.PushCallCount()).To(Equal(0), "no spurious failure card after the restart")
		state, ok := readState()
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactRunning), "the card still owns the entry")
		// The interrupted /compact turn is unfinished: the restarted job has no
		// mark and types nothing until the transcript shows it completed.
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:2]))

		// The interrupted /compact finished; the restarted job resumes from the
		// first command.
		appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed()) // prepare-compact
		completeCommand(pkg.CompactTrioCommands[0], now.Add(-2*stdtime.Minute))
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed()) // /compact
		now = now.Add(pkg.CompactTrioQuiet)
		compactCommand(now.Add(-2 * stdtime.Minute))
		appendBoundaryRecord(transcriptPath, now.Add(-2*stdtime.Minute))
		Expect(restarted.AdvanceOnce(ctx)).To(Succeed()) // post-compact
		state, ok = readState()
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactDelivered))
		Expect(store.PushCallCount()).To(Equal(0), "the card's delivery raises no failure card")
	})

	It("TestAutoCompactStaleAutoProgressDoesNotResumeACardClaimedEntry", func() {
		// The auto path probes the pending entry while the transcript is busy: a
		// progress record exists with nothing sent.
		writeTranscript("{\"type\":\"user\"}\n", now.Add(-stdtime.Second))
		Expect(crossing.ScanOnce(ctx)).To(Succeed())
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(BeEmpty())

		// An approved card for the same session drives the trio and claims the entry.
		answered := libtime.DateTime(now)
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
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Compact now"},
			AnsweredAt: &answered,
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]), "the card sent prepare-compact")

		// The card leaves the board while the claimed entry is still running: the
		// auto path must fail the entry with the card-left reason, never resume it
		// from the stale probe and send a second prepare-compact.
		store.ReadBoardReturns(pkg.Items{}, nil)
		now = now.Add(pkg.CompactTrioQuiet)
		Expect(job.AdvanceOnce(ctx)).To(Succeed())
		Expect(carrier.sent).To(Equal(pkg.CompactTrioCommands[:1]), "no second prepare-compact")
		state, ok, err := book.State(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(state).To(Equal(pkg.AutoCompactFailed))
		Expect(store.PushCallCount()).To(Equal(1), "the card-left failure is reported once")
		_, request := store.PushArgsForCall(0)
		Expect(
			strings.Contains(string(request.Payload), "the compact card left the board"),
		).To(BeTrue(),
			"the card-left reason is reported: %s", request.Payload)
	})
})
