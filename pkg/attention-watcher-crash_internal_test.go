// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// SC11: a crash after the carrier submitted but before the outcome was recorded
// must not resend blind. This is the end-to-end half — the real store, the real
// pane carrier, and a FRESH watcher job whose in-process `pending` map is empty
// (the restart). The durable attempt record is what survives; `deliveryFor` sets
// PriorAttempt from it, so the carrier's wide transcript scan runs before any
// keystroke. Evidence present → delivered, no second send.
//
// The carrier-level restart specs (pane-carrier_internal_test.go) pin the wide
// scan itself; this spec pins the watcher+store outcome the scan feeds.

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// crashLiveChecker is a SessionLivenessChecker that always reports live. Defined
// here rather than imported from mocks: a package-internal test may not import
// mocks (it imports this package, which would be an import cycle).
type crashLiveChecker struct{}

func (crashLiveChecker) IsLive(_ context.Context, _ string) bool { return true }

func (crashLiveChecker) Liveness(_ context.Context, _ string) SessionLiveness {
	return LiveSessionLiveness
}

var _ = Describe("a restart after submit, before the record (SC11)", func() {
	const (
		crashSessionID = "11111111-2222-3333-4444-555555555555"
		crashTTY       = "/dev/ttys004"
	)
	var (
		ctx        context.Context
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
		liveness := crashLiveChecker{}
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		writer = &fakePaneWriter{
			sessionTTY: map[string]string{crashSessionID: crashTTY},
			entries: map[string]SessionEntry{
				crashSessionID: {
					SessionID:  crashSessionID,
					PID:        4242,
					Entrypoint: "cli",
					CWD:        "/tmp/ws",
				},
			},
			panes:        map[int]Pane{7: {PaneID: 7, TTYName: crashTTY}},
			composer:     map[int]ComposerState{7: ComposerEmpty},
			composerLine: map[int]string{},
		}
		transcript = &fakeTranscriptReader{
			offsets:   map[string]int64{crashSessionID: 100},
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
		// A FRESH job: empty in-process `pending` — the restart dropped it.
		job = NewAttentionWatcherJob(store, carrier, nil, time.Hour, libtime.NewCurrentDateTime())
	})

	// pushAnswered pushes a NON-permission card and answers it, so it routes
	// through the pane carrier (a permission card would take the headless arm).
	pushAnswered := func() *Item {
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + crashSessionID),
			DedupKey:        "crash-gate",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		return item
	}

	It("settles delivered with NO second send when the transcript proves the line landed", func() {
		item := pushAnswered()
		// The prior run's attempt is durable; the in-process marker is gone.
		_, err := store.RecordAttempt(ctx, item.ItemID, "pane", RetriedOutcome, crashSessionID)
		Expect(err).To(BeNil())
		// Evidence present: the transcript holds the rendered line.
		transcript.holdsAny[crashSessionID] = true

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		// ⚠️ Zero keystrokes: the wide scan found the line, so the carrier never
		// typed it again.
		Expect(writer.sent).To(BeEmpty())
		// The delivery is recorded as delivered.
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(DeliveredStatus))
	})

	It(
		"reports sent_unrecorded with NO second send when the intent exists but the transcript does not show the line",
		func() {
			item := pushAnswered()
			// The prior run's attempt is durable; the in-process marker is gone.
			_, err := store.RecordAttempt(ctx, item.ItemID, "pane", RetriedOutcome, crashSessionID)
			Expect(err).To(BeNil())

			// The prior process wrote the intent BEFORE the Enter; a restart keeps it.
			answered, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			seed := &PaneDelivery{
				StoreItemID: string(item.ItemID),
				AnswerStamp: answered.AnsweredAt.Time().UTC().Format(time.RFC3339),
			}
			line := carrier.renderLine(seed, "allow", false)
			Expect(store.RecordSubmitIntent(ctx, item.ItemID, line, 0, true, "")).To(Succeed())

			// Evidence absent: the transcript does not hold the line (holdsAny unset).
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			// ⚠️ No keystroke: the restored intent makes the carrier report the
			// delivery uncertain, never retype a line that may have landed.
			Expect(writer.sent).To(BeEmpty())
			after, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(after.AnswerDelivery).To(Equal(SentUnrecordedAnswerDelivery))
		},
	)
})
