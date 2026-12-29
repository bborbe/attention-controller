// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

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

// The question-id join a record card's click needs: a hook-created question item
// carries a content hash as its dedup key and the question id only in
// `question_id`, so a dedup-prefix lookup misses it. History is the read that
// includes closed items, so the join belongs here.
var _ = Describe("AttentionStore History question_id filter", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// pushQuestion stores one question card; a hook-created card carries a
	// content-hash dedup key and the question id only in `question_id`.
	pushQuestion := func(
		producer pkg.ProducerID,
		dedup pkg.DedupKey,
		questionID string,
	) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      producer,
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + producer.String()),
			DedupKey:        dedup,
			InterruptClass:  "pick",
			Payload:         "Pick a color?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			QuestionID:      questionID,
		})
		Expect(err).To(BeNil())
		return item
	}

	questionIDsOf := func(items pkg.Items) []string {
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.QuestionID)
		}
		return ids
	}

	It("resolves a CLOSED hook-created item by its question id despite a hash dedup key", func() {
		item := pushQuestion("session-a", "content-hash-deadbeef", "question-abc")
		_, err := store.CloseWithReason(ctx, item.ItemID, pkg.QuestionCancelledCloseReason)
		Expect(err).To(BeNil())

		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{QuestionID: "question-abc"})
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(1))
		Expect(items[0].ItemID).To(Equal(item.ItemID))
		Expect(items[0].State).To(Equal(pkg.ClosedState))
	})

	It("does not match a question id that is only a prefix of another", func() {
		pushQuestion("session-a", "hash-1", "q-1")
		pushQuestion("session-a", "hash-10", "q-10")

		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{QuestionID: "q-1"})
		Expect(err).To(BeNil())
		Expect(questionIDsOf(items)).To(Equal([]string{"q-1"}))
	})

	It("never returns an item that carries no question id", func() {
		pushQuestion("session-a", "hash-1", "")

		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{QuestionID: "question-abc"})
		Expect(err).To(BeNil())
		Expect(items).To(BeEmpty())
	})

	It("treats an empty question id as no filter", func() {
		pushQuestion("session-a", "hash-1", "question-abc")
		pushQuestion("session-b", "hash-2", "question-def")

		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{QuestionID: ""})
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(2))
	})

	It("requires every set field to hold", func() {
		pushQuestion("session-a", "hash-1", "question-abc")
		pushQuestion("session-b", "hash-2", "question-def")

		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{
			Producers:  []pkg.ProducerID{"session-b"},
			QuestionID: "question-abc",
		})
		Expect(err).To(BeNil())
		Expect(items).To(BeEmpty())
	})

	It("does not mix two different question-id filters in the page cache", func() {
		// ⚠️ The page cache is keyed by the filter set: without the question id in
		// the key, the second read would be answered with the first question's page.
		pushQuestion("session-a", "hash-a", "question-a")
		pushQuestion("session-a", "hash-b", "question-b")

		first, err := store.History(ctx, 10, 0, pkg.HistoryFilter{QuestionID: "question-a"})
		Expect(err).To(BeNil())
		Expect(questionIDsOf(first)).To(Equal([]string{"question-a"}))

		second, err := store.History(ctx, 10, 0, pkg.HistoryFilter{QuestionID: "question-b"})
		Expect(err).To(BeNil())
		Expect(questionIDsOf(second)).To(Equal([]string{"question-b"}))
	})
})
