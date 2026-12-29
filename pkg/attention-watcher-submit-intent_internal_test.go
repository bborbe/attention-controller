// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// SC6: a persisted submit intent with NO recorded outcome is reconciled before
// any resend. The transcript is the evidence:
//   - it holds the typed line → the answer is recorded delivered and nothing is
//     typed again;
//   - it lacks the line → the answer is recorded not delivered, and only then is
//     the line typed again.
//
// The real store, the real pane carrier and a fresh watcher job (the restart
// dropped the in-process marker) drive the whole path.

import (
	"context"
	"errors"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// failingDeliveredStore wraps the real store and fails the Delivered outcome
// write while failDelivered is set.
type failingDeliveredStore struct {
	AttentionStore
	failDelivered bool
}

func (s *failingDeliveredStore) RecordAttemptWithReason(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) (*DeliveryAttempt, error) {
	if s.failDelivered && outcome == DeliveredOutcome {
		return nil, errors.New("injected delivered write failure")
	}
	return s.AttentionStore.RecordAttemptWithReason(
		ctx, itemID, carrier, outcome, reason, targetSession,
	)
}

// failingClearStore wraps the real store and fails ClearSubmitIntent while
// failClear is set.
type failingClearStore struct {
	AttentionStore
	failClear bool
}

func (s *failingClearStore) ClearSubmitIntent(ctx context.Context, itemID ItemID) error {
	if s.failClear {
		return errors.New("injected clear failure")
	}
	return s.AttentionStore.ClearSubmitIntent(ctx, itemID)
}

// failingSubmitIntentStore wraps the real store and fails the SubmitIntent read
// while failRead is set.
type failingSubmitIntentStore struct {
	AttentionStore
	failRead bool
}

func (s *failingSubmitIntentStore) SubmitIntent(
	ctx context.Context,
	itemID ItemID,
) (*SubmitIntent, error) {
	if s.failRead {
		return nil, errors.New("injected submit-intent read failure")
	}
	return s.AttentionStore.SubmitIntent(ctx, itemID)
}

// failingNotDeliveredStore wraps the real store and fails the FailedOutcome
// write while fail is set.
type failingNotDeliveredStore struct {
	AttentionStore
	fail bool
}

func (s *failingNotDeliveredStore) RecordAttemptWithReason(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) (*DeliveryAttempt, error) {
	if s.fail && outcome == FailedOutcome {
		return nil, errors.New("injected not-delivered write failure")
	}
	return s.AttentionStore.RecordAttemptWithReason(
		ctx, itemID, carrier, outcome, reason, targetSession,
	)
}

var _ = Describe("a persisted submit intent with no recorded outcome (SC6)", func() {
	const (
		intentReconcileSessionID = "22222222-3333-4444-5555-666666666666"
		intentReconcileTTY       = "/dev/ttys004"
	)
	var (
		ctx        context.Context
		clock      libtime.CurrentDateTime
		store      AttentionStore
		writer     *fakePaneWriter
		transcript *fakeTranscriptReader
		carrier    *paneCarrier
		job        AttentionWatcherJob
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		)
		writer = &fakePaneWriter{
			sessionTTY: map[string]string{intentReconcileSessionID: intentReconcileTTY},
			entries: map[string]SessionEntry{
				intentReconcileSessionID: {
					SessionID:  intentReconcileSessionID,
					PID:        4242,
					Entrypoint: "cli",
					CWD:        "/tmp/ws",
				},
			},
			panes:        map[int]Pane{7: {PaneID: 7, TTYName: intentReconcileTTY}},
			composer:     map[int]ComposerState{7: ComposerEmpty},
			composerLine: map[int]string{},
		}
		transcript = &fakeTranscriptReader{
			offsets:       map[string]int64{intentReconcileSessionID: 100},
			holds:         map[string]bool{},
			holdsAny:      map[string]bool{},
			turnEnded:     map[string]bool{},
			markSessionID: map[string]string{},
		}
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			intents:            store,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
		job = NewAttentionWatcherJob(
			store, carrier, nil, time.Hour, clock,
			WithAttentionWatcherTranscripts(transcript),
		)
	})

	It("treats an intent with no byte mark as not moved after the session continued", func() {
		transcript.markSessionID[intentReconcileSessionID] = "33333333-4444-5555-6666-777777777777"
		concrete, ok := job.(*attentionWatcherJob)
		Expect(ok).To(BeTrue())
		Expect(
			concrete.submitIntentMarkMoved(intentReconcileSessionID, &SubmitIntent{}),
		).To(BeFalse(),
			"an intent without a byte mark has no file the mark was read from")
		Expect(concrete.submitIntentMarkMoved(intentReconcileSessionID, &SubmitIntent{
			Offset: 10, HasOffset: true, OffsetSessionID: intentReconcileSessionID,
		})).To(BeTrue())
	})

	// pushAnsweredAndSeedIntentWith pushes and answers one message card and seeds
	// the persisted submit intent the previous process wrote before its
	// keystroke — with NO attempt record for the answer. offsetSessionID is the
	// session whose transcript file the intent's byte mark was read from.
	pushAnsweredAndSeedIntentWith := func(offsetSessionID string) (*Item, string) {
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + intentReconcileSessionID),
			DedupKey:        "submit-intent-reconcile",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		seed := &PaneDelivery{
			StoreItemID: string(item.ItemID),
			AnswerStamp: answered.AnsweredAt.Time().UTC().Format(time.RFC3339),
		}
		line := carrier.renderLine(seed, "allow", false)
		Expect(
			store.RecordSubmitIntent(ctx, item.ItemID, line, 0, true, offsetSessionID),
		).To(Succeed())
		return item, line
	}
	pushAnsweredAndSeedIntent := func() (*Item, string) {
		return pushAnsweredAndSeedIntentWith("")
	}

	It("records it delivered and types no resend when the transcript holds the line", func() {
		item, _ := pushAnsweredAndSeedIntent()
		transcript.holdsAny[intentReconcileSessionID] = true

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"recorded outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("submit intent reconciled"))
		Expect(writer.sent).To(BeEmpty(),
			"the transcript already holds the line, so no resend may be typed")
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(AnsweredState))
		Expect(settled.AnswerDelivery).To(Equal(DeliveredAnswerDelivery))
		intent, err := store.SubmitIntent(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(intent).To(BeNil(), "the reconciled intent is cleared")
	})

	It("records it not delivered before resending when the transcript lacks the line", func() {
		item, line := pushAnsweredAndSeedIntent()
		// The transcript has moved past the lag window from the intent's byte
		// mark and still lacks the line: absence is proof of a non-delivery.
		transcript.offsets[intentReconcileSessionID] = transcriptLagBytes
		// What the store holds at the moment the resend's Enter lands. The job
		// records its outcome only after TypeIntoPane returns, so anything
		// recorded here was written BEFORE the resend.
		var outcomeAtResend DeliveryOutcome
		writer.onEnter = func() {
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			outcomeAtResend = report.Outcome
			transcript.holdsAny[intentReconcileSessionID] = true
		}

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(outcomeAtResend).To(Equal(FailedOutcome),
			"the outcome recorded before the resend: %q", outcomeAtResend)
		typed := false
		for _, send := range writer.sent {
			if send.text == line {
				typed = true
			}
		}
		Expect(typed).To(BeTrue(), "the line is typed again after the not-delivered record")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"after the resend the recorded outcome: %q", report.Outcome)
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(AnsweredState))
	})

	// ⚠️ A restart right after Enter: the line is not in the transcript YET
	// because the harness appends asynchronously. Inside the transcript-lag
	// window absence proves nothing — the answer WAITS: nothing recorded,
	// nothing typed. Only once the transcript has moved past the lag window
	// without the line is the intent recorded not delivered and resent.
	It("waits while the transcript is still within the lag window, then reconciles", func() {
		item, _ := pushAnsweredAndSeedIntent()
		// offsets starts at 100 and the intent at 0: inside the 64 KiB lag window.
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(),
			"a transcript still inside the lag window must not trigger a resend")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(NeverAttemptedStatus),
			"nothing is recorded while waiting: status %q", report.Status)
		intent, err := store.SubmitIntent(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil(), "the intent stays until the evidence decides")

		// The transcript moves past the lag window and still lacks the line.
		transcript.offsets[intentReconcileSessionID] = transcriptLagBytes
		writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).NotTo(BeEmpty(),
			"past the lag window the not-delivered record is written and the line resent")
		report, err = store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"after the resend the recorded outcome: %q", report.Outcome)
	})

	advancePastSubmitIntentBound := func() {
		clock.SetNow(libtime.DateTime(
			clock.Now().Time().Add(submitIntentWaitBound + time.Second),
		))
	}

	// ⚠️ The session continued after the typed line: the mark belongs to the old
	// file and is never applied to the continued transcript. Absence in the
	// continued transcript proves nothing until the wait bound has elapsed, so
	// the watcher waits — and never types the line again.
	const continuedSessionID = "44444444-5555-6666-7777-888888888888"

	It(
		"waits and types nothing when the session continued and the line is not flushed yet",
		func() {
			item, _ := pushAnsweredAndSeedIntentWith(intentReconcileSessionID)
			transcript.markSessionID[intentReconcileSessionID] = continuedSessionID
			transcript.offsets[intentReconcileSessionID] = 100

			Expect(job.DeliverOnce(ctx)).To(Succeed())

			Expect(writer.sent).To(BeEmpty(),
				"a continued transcript still inside the lag window must not trigger a resend")
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Status).To(Equal(NeverAttemptedStatus),
				"nothing is recorded while waiting: status %q", report.Status)
			intent, err := store.SubmitIntent(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(intent).NotTo(BeNil(), "the intent stays until the evidence decides")
		},
	)

	It("reconciles once when the line appears in the continued transcript", func() {
		item, _ := pushAnsweredAndSeedIntentWith(intentReconcileSessionID)
		transcript.markSessionID[intentReconcileSessionID] = continuedSessionID
		transcript.holdsAny[intentReconcileSessionID] = true

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(), "the continued transcript holds the line: no resend")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome), "outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("submit intent reconciled"))
	})

	It(
		"records it uncertain at the bound and never types it again when the continued transcript never holds the line",
		func() {
			item, _ := pushAnsweredAndSeedIntentWith(intentReconcileSessionID)
			transcript.markSessionID[intentReconcileSessionID] = continuedSessionID
			advancePastSubmitIntentBound()

			Expect(job.DeliverOnce(ctx)).To(Succeed())

			Expect(writer.sent).To(BeEmpty(),
				"an answer whose session continued is never typed again")
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Outcome).To(Equal(FailedOutcome), "visible outcome: %q", report.Outcome)
			Expect(report.Reason).To(ContainSubstring("the session continued after the typed line"))
			Expect(report.Reason).To(ContainSubstring("not resending"))
			intent, err := store.SubmitIntent(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(intent).NotTo(BeNil(), "the intent stays so the reconcile keeps running")
		},
	)

	// ⚠️ The idle session: the controller died after writing the intent but
	// before the text or Enter arrived, and the session waits for exactly this
	// answer. An idle session writes no transcript, so the lag window never
	// closes on its own. Past the wait bound the composer decides.

	It(
		"resolves an idle session with an empty composer: records not delivered, then resends",
		func() {
			item, _ := pushAnsweredAndSeedIntent()
			advancePastSubmitIntentBound()
			var outcomeAtResend DeliveryOutcome
			var reasonAtResend string
			writer.onEnter = func() {
				report, err := store.Delivery(ctx, item.ItemID)
				Expect(err).To(BeNil())
				outcomeAtResend = report.Outcome
				reasonAtResend = report.Reason
				transcript.holdsAny[intentReconcileSessionID] = true
			}

			Expect(job.DeliverOnce(ctx)).To(Succeed())

			Expect(outcomeAtResend).To(Equal(FailedOutcome),
				"the outcome recorded before the resend: %q", outcomeAtResend)
			Expect(reasonAtResend).To(ContainSubstring(
				"the session is idle and its composer is empty"))
			Expect(writer.sent).NotTo(BeEmpty(),
				"an idle session with an empty composer past the bound is resent")
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Outcome).To(Equal(DeliveredOutcome),
				"after the resend the recorded outcome: %q", report.Outcome)
		},
	)

	It("lets the carrier submit a composer that joins the persisted line with a gate line", func() {
		const gateLine = "attention gate: cccccccccccccccc (worker): 5 minutes"
		item, line := pushAnsweredAndSeedIntent()
		for _, typed := range []typedLine{
			{line: line, storeItemID: string(item.ItemID)},
			{line: gateLine, bare: true},
		} {
			typed.sessionID = intentReconcileSessionID
			typed.hasAt = true
			carrier.rememberTyped(ctx, 7, typed)
		}
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = line + gateLine
		advancePastSubmitIntentBound()
		enters := 0
		writer.onEnter = func() {
			enters++
			transcript.holds[intentReconcileSessionID] = true
		}

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(enters).To(Equal(1))
		for _, send := range writer.sent {
			Expect(send.text).To(Equal("\r"), "nothing is typed, only Enter is sent")
		}
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome), "recorded outcome: %q", report.Outcome)
	})

	It("sends only Enter when the composer already holds the persisted line", func() {
		item, line := pushAnsweredAndSeedIntent()
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = line
		advancePastSubmitIntentBound()
		writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		for _, send := range writer.sent {
			Expect(send.text).NotTo(Equal(line),
				"the line is already in the composer — it must not be retyped")
		}
		Expect(writer.sent).NotTo(BeEmpty(), "Enter is sent to submit the line")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"after the Enter the recorded outcome: %q", report.Outcome)
	})

	It("records a visible reason and does not resend when the composer holds other text", func() {
		item, _ := pushAnsweredAndSeedIntent()
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = "a human draft this delivery did not type"
		advancePastSubmitIntentBound()

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(),
			"an unprovable composer must not be typed over or resent")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(FailedOutcome),
			"the visible outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("neither delivered nor not delivered proven"))
		Expect(report.Reason).To(ContainSubstring("holds text this delivery did not type"))
		intent, err := store.SubmitIntent(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil(), "the intent is kept for the carrier's own guards")
	})

	// ⚠️ A session in a running turn does not draw its composer at the bottom of
	// the pane. The hard rule is never to type into a busy session: no Enter, no
	// text, nothing recorded — the next cycle observes again.
	It("sends no Enter while the session is in a running turn and tries again later", func() {
		item, _ := pushAnsweredAndSeedIntent()
		advancePastSubmitIntentBound()
		writer.notLive = true

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(),
			"a session in a running turn gets no Enter and no text")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(NeverAttemptedStatus),
			"nothing is recorded while the session is busy: status %q", report.Status)
		intent, err := store.SubmitIntent(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil())

		// The turn ends: the composer is drawn and empty → not delivered, resend.
		writer.notLive = false
		writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).NotTo(BeEmpty(),
			"once the turn ends the answer is reconciled and resent")
		report, err = store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"after the turn ends the recorded outcome: %q", report.Outcome)
	})

	// ⚠️ A record written BEFORE the current answer generation describes an
	// earlier answer and must not suppress the reconciliation.
	It("reconciles when the only attempt record predates the current answer", func() {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + intentReconcileSessionID),
			DedupKey:        "submit-intent-pre-answer",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		// A pre-answer attempt record (an earlier generation / retry) at T0.
		_, err = store.RecordAttempt(
			ctx, pushed.ItemID, "pane", RetriedOutcome, intentReconcileSessionID,
		)
		Expect(err).To(BeNil())
		// The answer lands later, at T1.
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(time.Minute)))
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		seed := &PaneDelivery{
			StoreItemID: string(pushed.ItemID),
			AnswerStamp: answered.AnsweredAt.Time().UTC().Format(time.RFC3339),
		}
		line := carrier.renderLine(seed, "allow", false)
		Expect(store.RecordSubmitIntent(ctx, pushed.ItemID, line, 0, true, "")).To(Succeed())
		transcript.offsets[intentReconcileSessionID] = transcriptLagBytes
		writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		typed := false
		for _, send := range writer.sent {
			if send.text == line {
				typed = true
			}
		}
		Expect(typed).To(BeTrue(),
			"a pre-answer record must not suppress the reconciliation and its resend")
		report, err := store.Delivery(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"recorded outcome: %q", report.Outcome)
	})

	// ⚠️ Fail closed: the delivered outcome is recorded FIRST. When that write
	// fails the intent must stay (not cleared) and the card must not settle, or
	// the next cycle could resend an answer that already landed.
	It("does not clear the intent or settle when the delivered outcome write fails", func() {
		item, _ := pushAnsweredAndSeedIntent()
		transcript.holdsAny[intentReconcileSessionID] = true
		wrapped := &failingDeliveredStore{AttentionStore: store, failDelivered: true}
		j := NewAttentionWatcherJob(
			wrapped, carrier, nil, time.Hour, clock,
			WithAttentionWatcherTranscripts(transcript),
		)

		Expect(j.DeliverOnce(ctx)).To(Succeed())

		intent, err := store.SubmitIntent(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil(),
			"the intent must stay while the delivered outcome is unrecorded")
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState),
			"the card must not settle on a failed delivered write")
		Expect(writer.sent).To(BeEmpty())

		wrapped.failDelivered = false
		Expect(j.DeliverOnce(ctx)).To(Succeed())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"after the write succeeds the recorded outcome: %q", report.Outcome)
		intent, err = store.SubmitIntent(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(intent).To(BeNil())
	})

	// ⚠️ A failing clear must not strand the resend: the delivery ignores the
	// stored intent so the carrier types the line instead of reporting the
	// delivery uncertain.
	It("resends even when clearing the intent fails", func() {
		item, line := pushAnsweredAndSeedIntent()
		transcript.offsets[intentReconcileSessionID] = transcriptLagBytes
		wrapped := &failingClearStore{AttentionStore: store, failClear: true}
		j := NewAttentionWatcherJob(
			wrapped, carrier, nil, time.Hour, clock,
			WithAttentionWatcherTranscripts(transcript),
		)
		writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }

		Expect(j.DeliverOnce(ctx)).To(Succeed())

		typed := false
		for _, send := range writer.sent {
			if send.text == line {
				typed = true
			}
		}
		Expect(typed).To(BeTrue(), "a failing clear must not strand the resend")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"recorded outcome: %q", report.Outcome)
	})

	// ⚠️ A truncated or missing transcript size cannot prove absence: the wait is
	// bounded, and past the bound the composer decides instead of waiting for ever.
	It(
		"bounds the wait when the transcript size is unknown and resolves from the composer",
		func() {
			item, _ := pushAnsweredAndSeedIntent()
			delete(transcript.offsets, intentReconcileSessionID)

			Expect(job.DeliverOnce(ctx)).To(Succeed())
			Expect(writer.sent).To(BeEmpty(), "inside the bound the answer waits")
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Status).To(Equal(NeverAttemptedStatus))

			advancePastSubmitIntentBound()
			writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			Expect(writer.sent).NotTo(BeEmpty(),
				"past the bound with an empty composer the answer is resent")
			report, err = store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Outcome).To(Equal(DeliveredOutcome),
				"recorded outcome: %q", report.Outcome)
		},
	)

	// ⚠️ At the bound an unreadable composer must end with a visible reason on the
	// card, never a silent wait.
	It("shows a visible reason at the bound when the composer cannot be read", func() {
		item, _ := pushAnsweredAndSeedIntent()
		delete(writer.sessionTTY, intentReconcileSessionID)
		delete(writer.panes, 7)
		advancePastSubmitIntentBound()

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(FailedOutcome),
			"the visible outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("the composer could not be read"))
	})

	It("leaves a recorded-outcome intent to the carrier's uncertain path (no reconcile)", func() {
		item, _ := pushAnsweredAndSeedIntent()
		// A prior attempt record exists: the intent is NOT "with no recorded
		// outcome", so the reconcile step does not run and the carrier's
		// uncertain path keeps the no-resend guarantee.
		_, err := store.RecordAttempt(
			ctx,
			item.ItemID,
			"pane",
			RetriedOutcome,
			intentReconcileSessionID,
		)
		Expect(err).To(BeNil())

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(),
			"an intent with a recorded outcome stays on the carrier's uncertain path")
		// Distinguish the carrier path from the reconcile wait path: the carrier
		// observes the composer and marks the answer sent_unrecorded; the
		// reconcile wait path does neither.
		Expect(writer.observations).To(BeNumerically(">", 0),
			"the carrier ran and observed the composer")
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnswerDelivery).To(Equal(SentUnrecordedAnswerDelivery),
			"the carrier's uncertain path marked the answer sent_unrecorded")
	})

	// ⚠️ A stored intent older than the current answer belongs to a superseded
	// generation: it is skipped (the carrier delivers the new line), never
	// reconciled against the new answer.
	It("skips a stored intent older than the current answer", func() {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + intentReconcileSessionID),
			DedupKey:        "submit-intent-stale",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		// An intent from an earlier generation, written at T0.
		Expect(store.RecordSubmitIntent(
			ctx, pushed.ItemID, "Operator answer, via attention board: old [x @ t0]", 0, true, "",
		)).To(Succeed())
		// The current answer lands later, at T1.
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(time.Minute)))
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		seed := &PaneDelivery{
			StoreItemID: string(pushed.ItemID),
			AnswerStamp: answered.AnsweredAt.Time().UTC().Format(time.RFC3339),
		}
		line := carrier.renderLine(seed, "allow", false)
		writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		typed := false
		for _, send := range writer.sent {
			if send.text == line {
				typed = true
			}
		}
		Expect(typed).To(BeTrue(),
			"the current answer is delivered; the stale intent must not block or reconcile it")
		report, err := store.Delivery(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"recorded outcome: %q", report.Outcome)
	})

	// ⚠️ A SubmitIntent read error fails closed (no resend) but is bounded: past
	// the bound it records a visible reason instead of waiting for ever.
	It(
		"waits on a SubmitIntent read error and records it could not be read past the bound",
		func() {
			item, _ := pushAnsweredAndSeedIntent()
			wrapped := &failingSubmitIntentStore{AttentionStore: store, failRead: true}
			j := NewAttentionWatcherJob(
				wrapped, carrier, nil, time.Hour, clock,
				WithAttentionWatcherTranscripts(transcript),
			)

			Expect(j.DeliverOnce(ctx)).To(Succeed())
			Expect(writer.sent).To(BeEmpty(), "a read error must not resend")
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Status).To(Equal(NeverAttemptedStatus),
				"nothing is recorded while the read error is inside its bound: %q", report.Status)

			advancePastSubmitIntentBound()
			Expect(j.DeliverOnce(ctx)).To(Succeed())
			Expect(writer.sent).To(BeEmpty(), "still no resend on the read error")
			report, err = store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Outcome).To(Equal(FailedOutcome),
				"visible outcome past the bound: %q", report.Outcome)
			Expect(report.Reason).To(ContainSubstring("the submit intent could not be read"))
		},
	)

	// ⚠️ Never resend without the not-delivered record: a failed write keeps the
	// intent and sends no keystroke.
	It("keeps the intent and sends no resend when the not-delivered record write fails", func() {
		item, _ := pushAnsweredAndSeedIntent()
		transcript.offsets[intentReconcileSessionID] = transcriptLagBytes
		wrapped := &failingNotDeliveredStore{AttentionStore: store, fail: true}
		j := NewAttentionWatcherJob(
			wrapped, carrier, nil, time.Hour, clock,
			WithAttentionWatcherTranscripts(transcript),
		)

		Expect(j.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(), "no resend without the not-delivered record")
		intent, err := store.SubmitIntent(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil(), "the intent is kept")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(NeverAttemptedStatus),
			"no outcome is recorded when the write fails: %q", report.Status)
	})

	// ⚠️ Past the bound an unknown composer (not a proven running turn) ends
	// with a visible reason instead of waiting silently.
	It("records a visible reason past the bound when the composer is unknown", func() {
		item, _ := pushAnsweredAndSeedIntent()
		writer.composer[7] = ComposerUnknown
		writer.notLive = true
		advancePastSubmitIntentBound()

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(FailedOutcome),
			"visible outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("the composer could not be read"))
	})

	// ⚠️ A dialog is not a running turn: past the bound it records its reason.
	It("records a visible reason past the bound when the composer shows a dialog", func() {
		item, _ := pushAnsweredAndSeedIntent()
		writer.composer[7] = ComposerDialog
		writer.notLive = true
		advancePastSubmitIntentBound()

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(FailedOutcome),
			"visible outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("the composer shows a dialog"))
	})

	// ⚠️ A running turn may wait, but only up to submitIntentTurnWaitBound; past
	// it the card shows a visible reason instead of waiting silently for ever.
	It("records a visible reason when the running turn outlasts the turn bound", func() {
		item, _ := pushAnsweredAndSeedIntent()
		writer.notLive = true
		clock.SetNow(libtime.DateTime(
			clock.Now().Time().Add(submitIntentTurnWaitBound + time.Second),
		))

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(FailedOutcome),
			"visible outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("the session is in a running turn"))
	})

	// ⚠️ A long running turn (45 min) records the visible reason once after the
	// bound, and the reconciliation keeps running: the first cycle after the turn
	// ends decides the answer. Three outcomes, one per spec.
	turnRuns45Minutes := func() *Item {
		item, _ := pushAnsweredAndSeedIntent()
		writer.notLive = true
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(45 * time.Minute)))
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(FailedOutcome),
			"visible outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("the session is in a running turn"))
		return item
	}

	It("decides a 45-minute turn as delivered once when the transcript holds the line", func() {
		item := turnRuns45Minutes()
		writer.notLive = false
		transcript.holdsAny[intentReconcileSessionID] = true

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(), "the line already landed — no resend")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"recorded outcome: %q", report.Outcome)
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(AnsweredState))
		intent, err := store.SubmitIntent(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(intent).To(BeNil())
	})

	It(
		"decides a 45-minute turn as not delivered and resends when the composer is empty and live",
		func() {
			item := turnRuns45Minutes()
			writer.notLive = false
			var outcomeAtResend DeliveryOutcome
			writer.onEnter = func() {
				report, err := store.Delivery(ctx, item.ItemID)
				Expect(err).To(BeNil())
				outcomeAtResend = report.Outcome
				transcript.holdsAny[intentReconcileSessionID] = true
			}

			Expect(job.DeliverOnce(ctx)).To(Succeed())

			Expect(outcomeAtResend).To(Equal(FailedOutcome),
				"outcome at resend: %q", outcomeAtResend)
			typed := false
			for _, send := range writer.sent {
				if send.text != "\r" {
					typed = true
				}
			}
			Expect(typed).To(BeTrue(), "the line is resent in the first cycle after the turn ends")
			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report.Outcome).To(Equal(DeliveredOutcome),
				"recorded outcome: %q", report.Outcome)
		},
	)

	It("decides a 45-minute turn by Enter only when the composer holds the persisted line", func() {
		item, line := pushAnsweredAndSeedIntent()
		writer.notLive = true
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(45 * time.Minute)))
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		// The turn ends with the line sitting in the composer.
		writer.notLive = false
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = line
		writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		for _, send := range writer.sent {
			Expect(send.text).NotTo(Equal(line),
				"the line is already in the composer — no retype")
		}
		Expect(writer.sent).NotTo(BeEmpty(),
			"Enter is sent in the first cycle after the turn ends")
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"recorded outcome: %q", report.Outcome)
	})

	It("records the unproven reason once across cycles and reason changes", func() {
		item, _ := pushAnsweredAndSeedIntent()
		writer.notLive = true
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(45 * time.Minute)))
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		first, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(first.Outcome).To(Equal(FailedOutcome))
		Expect(first.AttemptedAt).NotTo(BeNil())

		// Another cycle in the same state, then a changed reason: no rewrite.
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(time.Minute)))
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		writer.composer[7] = ComposerDialog
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(time.Minute)))
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		again, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(again.AttemptedAt.Time().Equal(first.AttemptedAt.Time())).To(BeTrue(),
			"the unproven reason is recorded once, not rewritten per cycle or per reason change")
		Expect(again.Reason).To(Equal(first.Reason))
	})

	// ⚠️ ComposerUnknown is what the observation reports when no prompt glyph is
	// near the bottom (an unreadable pane or a running turn that does not draw
	// its composer). The visible reason is recorded once and the reconciliation
	// keeps running: a later readable composer or a transcript proof decides it.
	It("decides an unknown composer as not delivered and resends once it is readable", func() {
		item, _ := pushAnsweredAndSeedIntent()
		writer.composer[7] = ComposerUnknown
		writer.notLive = true
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(45 * time.Minute)))
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(FailedOutcome),
			"visible outcome: %q", report.Outcome)
		Expect(report.Reason).To(ContainSubstring("the composer could not be read"))
		Expect(writer.sent).To(BeEmpty())

		// The composer becomes readable and empty: decided in the first cycle.
		writer.composer[7] = ComposerEmpty
		writer.notLive = false
		writer.onEnter = func() { transcript.holdsAny[intentReconcileSessionID] = true }
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		typed := false
		for _, send := range writer.sent {
			if send.text != "\r" {
				typed = true
			}
		}
		Expect(typed).To(BeTrue(), "the answer is resent once the composer is readable")
		report, err = store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"recorded outcome: %q", report.Outcome)
	})

	It("decides an unknown composer as delivered once the transcript holds the line", func() {
		item, _ := pushAnsweredAndSeedIntent()
		writer.composer[7] = ComposerUnknown
		writer.notLive = true
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(45 * time.Minute)))
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		transcript.holdsAny[intentReconcileSessionID] = true
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Outcome).To(Equal(DeliveredOutcome),
			"recorded outcome: %q", report.Outcome)
	})
})
