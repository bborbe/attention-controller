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
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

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
			offsets:   map[string]int64{intentReconcileSessionID: 100},
			holds:     map[string]bool{},
			holdsAny:  map[string]bool{},
			turnEnded: map[string]bool{},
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

	// pushAnsweredAndSeedIntent pushes and answers one message card and seeds the
	// persisted submit intent the previous process wrote before its keystroke —
	// with NO attempt record for the answer.
	pushAnsweredAndSeedIntent := func() (*Item, string) {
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
		Expect(store.RecordSubmitIntent(ctx, item.ItemID, line, 0, true)).To(Succeed())
		return item, line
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

	// ⚠️ The idle session: the controller died after writing the intent but
	// before the text or Enter arrived, and the session waits for exactly this
	// answer. An idle session writes no transcript, so the lag window never
	// closes on its own. Past the wait bound the composer decides.
	advancePastSubmitIntentBound := func() {
		clock.SetNow(libtime.DateTime(
			clock.Now().Time().Add(submitIntentWaitBound + time.Second),
		))
	}

	It("resolves an idle session with an empty composer: records not delivered, then resends", func() {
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

	It("leaves a recorded-outcome intent to the carrier's uncertain path (no reconcile)", func() {
		item, _ := pushAnsweredAndSeedIntent()
		// A prior attempt record exists: the intent is NOT "with no recorded
		// outcome", so the reconcile step does not run and the carrier's
		// uncertain path keeps the no-resend guarantee.
		_, err := store.RecordAttempt(ctx, item.ItemID, "pane", RetriedOutcome, intentReconcileSessionID)
		Expect(err).To(BeNil())

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(writer.sent).To(BeEmpty(),
			"an intent with a recorded outcome stays on the carrier's uncertain path")
	})
})
