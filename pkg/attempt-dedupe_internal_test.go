// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the identical-attempt write skip: a repeated record with
// the same facts opens no write transaction, and a changed fact still writes.

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attempt record dedupe", func() {
	const sessionID = "11111111-2222-4333-8444-555555555555"

	var (
		ctx     context.Context
		clock   libtime.CurrentDateTime
		db      *countingUpdateDB
		store   AttentionStore
		itemID  ItemID
		carrier = "claude-wrapper:board:park-gone"
		reason  = "park gone"
	)

	BeforeEach(func() {
		ctx = context.Background()
		raw, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(raw.Close()).To(BeNil())
		})
		db = &countingUpdateDB{DB: raw}
		clock = libtime.NewCurrentDateTime()
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		)
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        "attempt-dedupe-1",
			InterruptClass:  "pick",
			Payload:         "dedupe spec card",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "yes", Recommended: true},
				{Label: "no"},
			},
		})
		Expect(err).To(BeNil())
		itemID = pushed.ItemID
	})

	It("skips an identical repeat and writes a changed one", func() {
		first, err := store.RecordAttemptWithReason(
			ctx, itemID, carrier, ExpiredOutcome, reason, sessionID,
		)
		Expect(err).To(BeNil())
		Expect(first.Carrier).To(Equal(carrier))

		updates := db.updates
		repeat, err := store.RecordAttemptWithReason(
			ctx, itemID, carrier, ExpiredOutcome, reason, sessionID,
		)
		Expect(err).To(BeNil())
		Expect(db.updates).To(Equal(updates),
			"an identical repeat must not open a write transaction (fdatasync)")
		Expect(repeat.Carrier).To(Equal(carrier))
		Expect(repeat.Reason).To(Equal(reason))

		_, err = store.RecordAttemptWithReason(
			ctx, itemID, carrier, ExpiredOutcome, "park gone again", sessionID,
		)
		Expect(err).To(BeNil())
		Expect(db.updates).To(Equal(updates+1),
			"a changed reason must still be written")

		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		stored := attempts[itemID]
		Expect(stored.Reason).To(Equal("park gone again"))
	})

	It("still writes a repeat that completes a settlement", func() {
		_, err := store.RecordAttemptWithReason(
			ctx, itemID, carrier, FailedOutcome, reason, sessionID,
		)
		Expect(err).To(BeNil())
		updates := db.updates

		_, err = store.RecordAttemptWithReason(
			ctx, itemID, "watcher:attention-watcher", DeliveredOutcome, "", sessionID,
		)
		Expect(err).To(BeNil())
		Expect(db.updates).To(Equal(updates + 1))

		// The same delivered write again is identical and skipped, while the
		// settlement stays in place.
		updates = db.updates
		_, err = store.RecordAttemptWithReason(
			ctx, itemID, "watcher:attention-watcher", DeliveredOutcome, "", sessionID,
		)
		Expect(err).To(BeNil())
		Expect(db.updates).To(Equal(updates))
		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		Expect(attempts[itemID].EffectiveOutcome()).To(Equal(DeliveredOutcome))
	})

	It("still refuses a superseded answer even when the attempt would be identical", func() {
		gate, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        "attempt-dedupe-superseded",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		first, err := store.Answer(
			ctx, gate.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(first.AnsweredAt).NotTo(BeNil())

		// The stored record this attempt will match.
		_, err = store.RecordAttemptForAnswer(
			ctx, gate.ItemID, carrier, ExpiredOutcome, reason, "", first.AnsweredAt,
		)
		Expect(err).To(BeNil())

		_, err = store.ReopenAfterFailedDelivery(
			ctx, gate.ItemID, "", "delivery bound exceeded", first.AnsweredAt,
		)
		Expect(err).To(BeNil())
		second, err := store.Answer(
			ctx, gate.ItemID, "attention-board", "", DenyDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(second.AnsweredAt.Time().Equal(first.AnsweredAt.Time())).To(BeFalse())

		// The stale receipt is IDENTICAL to the stored record, but it is bound
		// to the superseded answer: the compare-and-set guard must still refuse
		// it and record the refusal trail, not take the identical-repeat skip.
		_, err = store.RecordAttemptForAnswer(
			ctx, gate.ItemID, carrier, ExpiredOutcome, reason, "", first.AnsweredAt,
		)
		Expect(err).To(MatchError(ErrAnswerSuperseded))
		report, err := store.Delivery(ctx, gate.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Refused).To(HaveLen(1))
	})

	It("writes an identical repeat after reopen and re-answer so AttemptedAt is refreshed", func() {
		gate, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        "attempt-dedupe-reanswer",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		first, err := store.Answer(
			ctx, gate.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptForAnswer(
			ctx, gate.ItemID, carrier, ExpiredOutcome, reason, "", first.AnsweredAt,
		)
		Expect(err).To(BeNil())

		// Move the clock so the second answer is strictly after the stored
		// attempt's AttemptedAt.
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(time.Second)))
		_, err = store.ReopenAfterFailedDelivery(
			ctx, gate.ItemID, "", "delivery bound exceeded", first.AnsweredAt,
		)
		Expect(err).To(BeNil())
		second, err := store.Answer(
			ctx, gate.ItemID, "attention-board", "", DenyDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(second.AnsweredAt.Time().After(first.AnsweredAt.Time())).To(BeTrue())

		// The identical payload is now bound to the CURRENT answer: the stored
		// record predates that answer, so the write must run to refresh
		// AttemptedAt (the retry backoff ignores a record older than the answer).
		updates := db.updates
		_, err = store.RecordAttemptForAnswer(
			ctx, gate.ItemID, carrier, ExpiredOutcome, reason, "", second.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(db.updates).To(Equal(updates+1),
			"a record older than the current answer must not take the identical-repeat skip")
		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		Expect(attempts[gate.ItemID].AttemptedAt.Time().Before(second.AnsweredAt.Time())).To(BeFalse(),
			"the written record is current for the new answer")

		// Once current, the same repeat is identical and skips again.
		updates = db.updates
		_, err = store.RecordAttemptForAnswer(
			ctx, gate.ItemID, carrier, ExpiredOutcome, reason, "", second.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(db.updates).To(Equal(updates))
	})
})
