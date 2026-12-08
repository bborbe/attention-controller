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

// The delivery target session is the answer to "which session did this answer
// go to", and the only honest source for it is the arm that typed. These specs
// pin that the report reads the RECORD rather than the item, because a value
// re-derived from the item's current liveness reference cannot disagree with it
// — and so could never expose the wrong-pane delivery the field exists to show.
var _ = Describe("Delivery target session", func() {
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

	push := func(attentionStore pkg.AttentionStore, livenessRef pkg.LivenessRef) *pkg.Item {
		item, err := attentionStore.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("session-a"),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     livenessRef,
			DedupKey:        pkg.DedupKey("gate-1"),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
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

	It("reports the session the arm recorded, not the item's liveness reference", func() {
		// The item's own reference names session-C while the attempt says the arm
		// typed into session-B. A report derived from the item would answer C and
		// read as a correct delivery; the record's own value is the only one that
		// can disagree, which is the whole point of storing it.
		attentionStore := store()
		item := push(attentionStore, pkg.LivenessRef("session:session-c"))

		_, err := attentionStore.RecordAttempt(
			ctx,
			item.ItemID,
			"watcher:attention-watcher",
			pkg.DeliveredOutcome,
			"session-b",
		)
		Expect(err).To(BeNil())

		report, err := attentionStore.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.DeliveredStatus))
		Expect(report.TargetSession).To(Equal("session-b"))
	})

	It("round-trips the target through the store, not just the in-memory return", func() {
		attentionStore := store()
		item := push(attentionStore, pkg.LivenessRef("session:session-a"))

		recorded, err := attentionStore.RecordAttempt(
			ctx,
			item.ItemID,
			"watcher:attention-watcher",
			pkg.HeldOutcome,
			"session-b",
		)
		Expect(err).To(BeNil())
		Expect(recorded.TargetSession).To(Equal("session-b"))

		// Read back from the store: a field that only survives on the returned
		// struct was never persisted.
		attempts, err := attentionStore.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		attempt, ok := attempts[item.ItemID]
		Expect(ok).To(BeTrue())
		Expect(attempt.TargetSession).To(Equal("session-b"))
	})

	It("keeps the delivering arm's target when a redundant carrier writes later", func() {
		attentionStore := store()
		item := push(attentionStore, pkg.LivenessRef("session:session-a"))

		_, err := attentionStore.RecordAttempt(
			ctx,
			item.ItemID,
			"watcher:attention-watcher",
			pkg.DeliveredOutcome,
			"session-b",
		)
		Expect(err).To(BeNil())

		// A later arm reports a failure and resolves a different session. The
		// settlement is first-write-wins, so the report must keep naming the arm
		// that actually delivered.
		_, err = attentionStore.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			"watcher:attention-watcher:undeliverable",
			pkg.FailedOutcome,
			"delivery refused: pane reported a failure",
			"session-c",
		)
		Expect(err).To(BeNil())

		report, err := attentionStore.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.DeliveredStatus))
		Expect(report.Carrier).To(Equal("watcher:attention-watcher"))
		Expect(report.TargetSession).To(Equal("session-b"))
	})
})
