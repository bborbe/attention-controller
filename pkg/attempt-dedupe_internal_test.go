// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the identical-attempt write skip: a repeated record with
// the same facts opens no write transaction, and a changed fact still writes.

import (
	"context"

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
})
