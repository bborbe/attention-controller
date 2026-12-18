// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// abpRow is the narrow projection of one AnsweredByProducersJSON row the specs
// assert on.
type abpRow struct {
	ItemID     string            `json:"item_id"`
	ProducerID string            `json:"producer_id"`
	DedupKey   string            `json:"dedup_key"`
	AnsweredAt *libtime.DateTime `json:"answered_at"`
}

func decodeABPRows(body []byte) []abpRow {
	var rows []abpRow
	Expect(json.Unmarshal(body, &rows)).To(Succeed())
	return rows
}

var _ = Describe("attention store answered-by-producer index", func() {
	var (
		ctx   context.Context
		db    libkv.DB
		store *attentionStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = db.Close() })
		concrete, ok := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		).(*attentionStore)
		Expect(ok).To(BeTrue())
		store = concrete
	})

	push := func(producer, dedupKey string) Item {
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(producer),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + producer),
			DedupKey:        DedupKey(dedupKey),
			InterruptClass:  "pick",
			Payload:         "Pick one",
			AnswerMechanism: MessageAnswerMechanism,
			Options:         AnswerOptions{{Label: "allow"}},
		})
		Expect(err).NotTo(HaveOccurred())
		return *item
	}

	pushAndAnswer := func(producer, dedupKey string) Item {
		item := push(producer, dedupKey)
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "allow"}, nil, nil,
		)
		Expect(err).NotTo(HaveOccurred())
		return *answered
	}

	It("returns only the requested producer's answered rows", func() {
		answeredA := pushAndAnswer("session-aaaa", "park:aaaaaaaa")
		push("session-aaaa", "open-only")
		answeredB := pushAndAnswer("session-bbbb", "park:bbbbbbbb")

		body, err := store.AnsweredByProducersJSON(ctx, []ProducerID{"session-aaaa"})
		Expect(err).NotTo(HaveOccurred())
		rows := decodeABPRows(body)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].ItemID).To(Equal(answeredA.ItemID.String()))
		Expect(rows[0].ProducerID).To(Equal("session-aaaa"))

		// The same rows the old full-history filtered read answered, once the
		// unanswered row is dropped — the parity this read must keep.
		oldBody, err := store.HistoryJSON(
			ctx, 0, 0, HistoryFilter{Producers: []ProducerID{"session-aaaa"}},
		)
		Expect(err).NotTo(HaveOccurred())
		var oldAnswered []string
		for _, row := range decodeABPRows(oldBody) {
			if row.AnsweredAt != nil {
				oldAnswered = append(oldAnswered, row.ItemID)
			}
		}
		Expect(oldAnswered).To(ConsistOf(answeredA.ItemID.String()))
		Expect(oldAnswered).NotTo(ContainElement(answeredB.ItemID.String()))

		// Both producers in one read: one row each, sorted by producer.
		both, err := store.AnsweredByProducersJSON(
			ctx, []ProducerID{"session-bbbb", "session-aaaa"},
		)
		Expect(err).NotTo(HaveOccurred())
		bothRows := decodeABPRows(both)
		Expect(bothRows).To(HaveLen(2))
		Expect(bothRows[0].ItemID).To(Equal(answeredA.ItemID.String()))
		Expect(bothRows[1].ItemID).To(Equal(answeredB.ItemID.String()))
	})

	It("keeps a prefix-sharing producer's rows out of the other producer's read", func() {
		answeredShort := pushAndAnswer("session-aa", "park:session-aa")
		answeredLong := pushAndAnswer("session-aab", "park:session-aab")

		body, err := store.AnsweredByProducersJSON(ctx, []ProducerID{"session-aa"})
		Expect(err).NotTo(HaveOccurred())
		rows := decodeABPRows(body)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].ItemID).To(Equal(answeredShort.ItemID.String()))

		both, err := store.AnsweredByProducersJSON(
			ctx, []ProducerID{"session-aa", "session-aab"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(decodeABPRows(both)).To(HaveLen(2))
		Expect(decodeABPRows(both)[0].ItemID).To(Equal(answeredShort.ItemID.String()))
		Expect(decodeABPRows(both)[1].ItemID).To(Equal(answeredLong.ItemID.String()))
	})

	It("drops the entry when the answer is cleared by a reopen", func() {
		answered := pushAndAnswer("session-cccc", "park:cccccccc")
		before, err := store.AnsweredByProducersJSON(ctx, []ProducerID{"session-cccc"})
		Expect(err).NotTo(HaveOccurred())
		Expect(decodeABPRows(before)).To(HaveLen(1))

		_, err = store.ReopenAfterFailedDelivery(
			ctx, answered.ItemID, "attempt-1", "test", nil,
		)
		Expect(err).NotTo(HaveOccurred())

		after, err := store.AnsweredByProducersJSON(ctx, []ProducerID{"session-cccc"})
		Expect(err).NotTo(HaveOccurred())
		Expect(decodeABPRows(after)).To(BeEmpty())
	})

	It("drops the entry when the answered item is deleted", func() {
		answered := pushAndAnswer("session-dddd", "park:dddddddd")
		err := db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			return store.removeItem(ctx, tx, answered.ItemID.String())
		})
		Expect(err).NotTo(HaveOccurred())

		body, err := store.AnsweredByProducersJSON(ctx, []ProducerID{"session-dddd"})
		Expect(err).NotTo(HaveOccurred())
		Expect(decodeABPRows(body)).To(BeEmpty())
	})

	It("rebuilds the index when its marker is missing", func() {
		answered := pushAndAnswer("session-eeee", "park:eeeeeeee")
		err := db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			bucket, err := tx.Bucket(ctx, attentionAnsweredByProducerIndexBucketName)
			if err != nil {
				return err
			}
			return bucket.Delete(ctx, []byte(answeredByProducerIndexMarkerKey))
		})
		Expect(err).NotTo(HaveOccurred())

		body, err := store.AnsweredByProducersJSON(ctx, []ProducerID{"session-eeee"})
		Expect(err).NotTo(HaveOccurred())
		rows := decodeABPRows(body)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].ItemID).To(Equal(answered.ItemID.String()))
	})

	It("serves each row verbatim from the stored index value, matching HistoryJSON", func() {
		pushAndAnswer("session-ffff", "park:ffffffff")
		body, err := store.AnsweredByProducersJSON(ctx, []ProducerID{"session-ffff"})
		Expect(err).NotTo(HaveOccurred())
		history, err := store.HistoryJSON(
			ctx, 0, 0, HistoryFilter{Producers: []ProducerID{"session-ffff"}},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(body)).To(Equal(string(history)))
	})
})
