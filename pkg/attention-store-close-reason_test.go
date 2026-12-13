// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// External specs: the store's reason-carrying close and the card's question id
// are part of its public contract, so they are driven through the exported API.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("AttentionStore CloseWithReason", func() {
	var ctx context.Context
	var store pkg.AttentionStore
	var db libkv.DB
	var clock libtime.CurrentDateTime

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		clock = libtime.NewCurrentDateTime()
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	push := func(questionID string) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        "dedup-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			QuestionID:      questionID,
		})
		Expect(err).To(BeNil())
		return item
	}

	It("carries the question id from creation", func() {
		Expect(push("tu-1").QuestionID).To(Equal("tu-1"))
	})

	It("writes the reason and closes the card", func() {
		item := push("tu-1")

		closed, err := store.CloseWithReason(ctx, item.ItemID, pkg.NotOpenQuestionCloseReason)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.NotOpenQuestionCloseReason))

		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.CloseReason).To(Equal(pkg.NotOpenQuestionCloseReason))
	})

	It("is idempotent", func() {
		item := push("tu-1")
		_, err := store.CloseWithReason(ctx, item.ItemID, pkg.QuestionClosedCloseReason)
		Expect(err).To(BeNil())

		closed, err := store.CloseWithReason(ctx, item.ItemID, pkg.QuestionClosedCloseReason)
		Expect(err).To(BeNil())
		Expect(closed).To(BeNil(), "an already-closed card is a no-op, not a failure")
	})

	It("refuses an empty reason", func() {
		item := push("tu-1")
		_, err := store.CloseWithReason(ctx, item.ItemID, "")
		Expect(err).NotTo(BeNil())
	})

	It("refuses an unknown reason", func() {
		item := push("tu-1")
		_, err := store.CloseWithReason(ctx, item.ItemID, pkg.CloseReason("because"))
		Expect(err).NotTo(BeNil())
	})

	It("does not replace a question id on a re-push", func() {
		item := push("tu-1")
		_, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        "dedup-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			QuestionID:      "tu-2",
		})
		Expect(err).To(BeNil())

		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.QuestionID).To(Equal("tu-1"),
			"the question id is the card's identity — first write wins")
	})
})
