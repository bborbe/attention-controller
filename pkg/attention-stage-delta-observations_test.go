// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// The stage-delta index records one small value per COMPLETED leg, so the
// collector can fold those values instead of decoding every history row. These
// specs pin the four properties the design rests on: one record per completed
// transition, none on a re-write, removal with the item, and a resumable fill
// for a store that predates the bucket.
var _ = Describe("Stage-delta observations", func() {
	var ctx context.Context
	var db libkv.DB
	var now stdtime.Time

	store := func() pkg.AttentionStore {
		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
				return libtime.DateTime(now)
			}),
			libtime.Duration(15*60*1e9),
		)
	}

	pushAt := func(
		attentionStore pkg.AttentionStore,
		dedupKey string,
		askedAt libtime.DateTime,
	) *pkg.Item {
		item, err := attentionStore.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("session-a"),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskedAt:         &askedAt,
		})
		Expect(err).To(BeNil())
		return item
	}

	// push is the common case: the gate was asked five seconds before the push.
	push := func(attentionStore pkg.AttentionStore, dedupKey string) *pkg.Item {
		return pushAt(attentionStore, dedupKey, libtime.DateTime(now.Add(-5*stdtime.Second)))
	}

	answer := func(attentionStore pkg.AttentionStore, item *pkg.Item) {
		_, err := attentionStore.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "the board"},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
	}

	deliver := func(attentionStore pkg.AttentionStore, item *pkg.Item) {
		_, err := attentionStore.RecordAttempt(
			ctx, item.ItemID, "attention-board", pkg.DeliveredOutcome, "",
		)
		Expect(err).To(BeNil())
	}

	// observations reads the whole index, so every assertion is about the
	// population the collector will fold.
	observations := func(attentionStore pkg.AttentionStore) []pkg.StageDeltaObservation {
		out := make([]pkg.StageDeltaObservation, 0)
		err := attentionStore.StageDeltaObservationsEach(
			ctx,
			func(pairID uint8, seconds float64) error {
				out = append(out, pkg.StageDeltaObservation{
					PairID:  pairID,
					Seconds: seconds,
				})
				return nil
			},
		)
		Expect(err).To(BeNil())
		return out
	}

	// pairIDs returns the recorded pair ids, sorted, so an assertion names the
	// set rather than a map iteration order.
	pairIDs := func(attentionStore pkg.AttentionStore) []uint8 {
		seen := map[uint8]bool{}
		for _, observation := range observations(attentionStore) {
			seen[observation.PairID] = true
		}
		ids := make([]uint8, 0, len(seen))
		for id := range seen {
			ids = append(ids, id)
		}
		for i := range ids {
			for j := i + 1; j < len(ids); j++ {
				if ids[j] < ids[i] {
					ids[i], ids[j] = ids[j], ids[i]
				}
			}
		}
		return ids
	}

	// hasObservation reports whether a pair is recorded at all.
	hasObservation := func(attentionStore pkg.AttentionStore, pairID uint8) bool {
		for _, observation := range observations(attentionStore) {
			if observation.PairID == pairID {
				return true
			}
		}
		return false
	}

	// secondsFor returns the recorded seconds for one pair, failing when absent.
	secondsFor := func(attentionStore pkg.AttentionStore, pairID uint8) float64 {
		for _, observation := range observations(attentionStore) {
			if observation.PairID == pairID {
				return observation.Seconds
			}
		}
		Fail("no observation for the requested pair")
		return 0
	}

	BeforeEach(func() {
		ctx = context.Background()
		now = pkg.DeliveryTrailEpoch.Add(stdtime.Hour)
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	It("records one leg per completed transition", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-1")

		now = now.Add(stdtime.Second)
		_, err := attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())

		now = now.Add(stdtime.Second)
		answer(attentionStore, item)

		now = now.Add(stdtime.Second)
		deliver(attentionStore, item)

		Expect(pairIDs(attentionStore)).To(Equal([]uint8{
			pkg.StageDeltaAskedToCreated,
			pkg.StageDeltaCreatedToDisplayed,
			pkg.StageDeltaDisplayedToAnswered,
			pkg.StageDeltaAnsweredToDelivered,
		}))
		Expect(observations(attentionStore)).To(HaveLen(4))
	})

	It("does not record a leg a re-write did not complete", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-2")
		now = now.Add(stdtime.Second)
		_, err := attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())
		before := len(observations(attentionStore))

		// A second MarkSeen writes the same displayed_at: not a new completion.
		_, err = attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(observations(attentionStore)).To(HaveLen(before))

		// A duplicate-suppressed push rewrites created_at: not a new creation.
		push(attentionStore, "gate-2")
		Expect(observations(attentionStore)).To(HaveLen(before))
	})

	It("records the delivery once, however many carriers report it", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-3")
		now = now.Add(stdtime.Second)
		_, err := attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())
		now = now.Add(stdtime.Second)
		answer(attentionStore, item)

		now = now.Add(stdtime.Second)
		deliver(attentionStore, item)
		afterFirst := len(observations(attentionStore))

		now = now.Add(stdtime.Second)
		deliver(attentionStore, item)
		Expect(observations(attentionStore)).To(HaveLen(afterFirst))
	})

	It("removes an item's records when it is pruned", func() {
		attentionStore := store()
		// ⚠️ The item stays OPEN: the prune removes an EXPIRED OPEN item, and an
		// answered one is kept by design.
		item := push(attentionStore, "gate-4")
		now = now.Add(stdtime.Second)
		_, err := attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())

		// Force the marker so a later read does not re-fill from history.
		Expect(observations(attentionStore)).To(HaveLen(2))

		// Past the default expiry: Read prunes the item.
		now = now.Add(25 * stdtime.Hour)
		_, err = attentionStore.Read(ctx)
		Expect(err).To(BeNil())

		Expect(observations(attentionStore)).To(BeEmpty())
	})

	It("fills a store that predates the bucket, once", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-5")
		now = now.Add(stdtime.Second)
		_, err := attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())
		now = now.Add(stdtime.Second)
		answer(attentionStore, item)
		now = now.Add(stdtime.Second)
		deliver(attentionStore, item)

		// Simulate a store that predates the bucket: drop it, marker included.
		err = db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			return tx.DeleteBucket(
				ctx, libkv.NewBucketName("attention-stage-delta-observations"),
			)
		})
		Expect(err).To(BeNil())

		Expect(observations(attentionStore)).To(HaveLen(4))
		// A second read is served from the filled bucket, not re-filled.
		Expect(observations(attentionStore)).To(HaveLen(4))
	})

	// ⚠️ A record is a snapshot of two instants, and a suppressed push MOVES
	// created_at. Appending only on the first completion left the old snapshot in
	// place, so the fold reported a leg the item no longer described.
	It("reconciles the records when a suppressed push moves created_at", func() {
		attentionStore := store()
		askedAt := libtime.DateTime(now.Add(-5 * stdtime.Second))
		pushAt(attentionStore, "gate-8", askedAt)
		Expect(observations(attentionStore)).To(HaveLen(1))

		now = now.Add(10 * stdtime.Second)
		// Same ask instant, later creation: the re-push moves created_at only.
		pushAt(attentionStore, "gate-8", askedAt)

		// asked→created was 5 s at creation; created_at moved 10 s later, so it is
		// now 15 s — the value the read-time collector would compute.
		Expect(secondsFor(attentionStore, pkg.StageDeltaAskedToCreated)).To(
			BeNumerically("==", 15),
		)
	})

	// ⚠️ A reopen CLEARS answered_at, so the answered leg no longer exists on the
	// item and must not exist in the records either.
	It("removes the answered legs when the card is reopened", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-9")
		now = now.Add(stdtime.Second)
		_, err := attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())
		now = now.Add(stdtime.Second)
		answer(attentionStore, item)
		Expect(hasObservation(attentionStore, pkg.StageDeltaDisplayedToAnswered)).To(BeTrue())

		_, err = attentionStore.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "", "delivery bound exceeded", nil,
		)
		Expect(err).To(BeNil())

		Expect(hasObservation(attentionStore, pkg.StageDeltaDisplayedToAnswered)).To(BeFalse())
	})

	// ⚠️ The history read's ONE narrowing is an expired OPEN item: the old
	// collector got it from walkHistoryPage, so the fold must reproduce it or the
	// two populations differ until a Read prunes the item.
	It("excludes an expired OPEN item before it is pruned", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-7")
		now = now.Add(stdtime.Second)
		_, err := attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())

		// Set the marker, so the exclusion is what this spec measures.
		Expect(observations(attentionStore)).To(HaveLen(2))

		// Past the default expiry, and deliberately NOT pruned: no Read is called.
		now = now.Add(25 * stdtime.Hour)
		Expect(observations(attentionStore)).To(BeEmpty())
	})

	// ⚠️ The marker is the trigger, so the fill runs ONCE. This is the negative
	// half of the previous spec: a record deleted after the marker is set must
	// stay deleted, because a read that re-walked history would restore it and the
	// fill would be running on every scrape.
	It("fills once: a record deleted after the marker is set is not restored", func() {
		attentionStore := store()
		item := push(attentionStore, "gate-6")
		now = now.Add(stdtime.Second)
		_, err := attentionStore.MarkSeen(ctx, item.ItemID)
		Expect(err).To(BeNil())

		Expect(observations(attentionStore)).To(HaveLen(2))

		bucketName := libkv.NewBucketName("attention-stage-delta-observations")
		err = db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			bucket, bucketErr := tx.Bucket(ctx, bucketName)
			if bucketErr != nil {
				return bucketErr
			}
			return bucket.Delete(ctx, []byte(item.ItemID.String()+"|0"))
		})
		Expect(err).To(BeNil())

		Expect(observations(attentionStore)).To(HaveLen(1))
	})
})
