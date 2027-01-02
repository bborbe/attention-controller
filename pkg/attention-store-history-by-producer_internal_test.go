// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the producer-keyed history index: a producer-filtered
// History page walks only that producer's rows (never the whole history
// index), returns the same page the whole-index filter produced, and reflects a
// changed or re-pushed item on the next request.

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("history by producer index", func() {
	var (
		ctx         context.Context
		raw         libkv.DB
		store       *attentionStore
		now         libtime.DateTime
		rowsVisited int
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		raw, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(raw.Close()).To(BeNil())
		})
		now = libtime.NewCurrentDateTime().Now()
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		built, ok := NewAttentionStore(
			raw,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		).(*attentionStore)
		Expect(ok).To(BeTrue(), "the constructor must build the concrete store")
		store = built
		rowsVisited = 0
		DeferCleanup(func() { historyPageRowHook = nil })
		historyPageRowHook = func() { rowsVisited++ }
	})

	push := func(producerID, dedupKey string) ItemID {
		now = now.Add(libtime.Duration(time.Second))
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(producerID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + producerID),
			DedupKey:        DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         Payload("gate " + dedupKey + "?"),
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item.ItemID
	}

	history := func(limit, offset int, filters ...HistoryFilter) Items {
		body, err := store.HistoryJSON(ctx, limit, offset, filters...)
		Expect(err).To(BeNil())
		var items Items
		Expect(json.Unmarshal(body, &items)).To(BeNil())
		return items
	}

	It(
		"walks only the producer's rows and returns the page the whole-index filter produced",
		func() {
			push("producer-b", "b-1")
			push("producer-b", "b-2")
			a1 := push("producer-a", "a-1")
			push("producer-b", "b-3")
			a2 := push("producer-a", "a-2")
			push("producer-b", "b-4")

			// The control: the unfiltered page visits every row.
			all := history(1000, 0)
			Expect(all).To(HaveLen(6))
			Expect(rowsVisited).To(Equal(6), "the unfiltered walk visits every row")

			// The producer-filtered page visits only producer-a's two rows.
			rowsVisited = 0
			filtered := history(1000, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})
			Expect(rowsVisited).To(Equal(2),
				"a producer-filtered walk must visit only that producer's rows")
			Expect(filtered).To(HaveLen(2))

			// Identical output: the same rows, in the same newest-first order, as
			// filtering the whole page.
			var expected Items
			for _, item := range all {
				if item.ProducerID == ProducerID("producer-a") {
					expected = append(expected, item)
				}
			}
			Expect(filtered).To(Equal(expected))
			Expect(filtered[0].ItemID).To(Equal(a2), "newest first")
			Expect(filtered[1].ItemID).To(Equal(a1))
		},
	)

	It("applies offset and limit over the producer's rows", func() {
		a1 := push("producer-a", "a-1")
		push("producer-b", "b-1")
		a2 := push("producer-a", "a-2")
		push("producer-b", "b-2")
		a3 := push("producer-a", "a-3")

		first := history(2, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})
		Expect(first).To(HaveLen(2))
		Expect(first[0].ItemID).To(Equal(a3))
		Expect(first[1].ItemID).To(Equal(a2))

		second := history(2, 1, HistoryFilter{Producers: []ProducerID{"producer-a"}})
		Expect(second).To(HaveLen(2))
		Expect(second[0].ItemID).To(Equal(a2))
		Expect(second[1].ItemID).To(Equal(a1))
	})

	It("merges several producers newest-first", func() {
		a1 := push("producer-a", "a-1")
		b1 := push("producer-b", "b-1")
		a2 := push("producer-a", "a-2")
		b2 := push("producer-b", "b-2")

		merged := history(10, 0, HistoryFilter{
			Producers: []ProducerID{"producer-a", "producer-b"},
		})
		Expect(merged).To(HaveLen(4))
		Expect([]ItemID{merged[0].ItemID, merged[1].ItemID, merged[2].ItemID, merged[3].ItemID}).
			To(Equal([]ItemID{b2, a2, b1, a1}))
	})

	It("reflects a new item for the producer on the next request", func() {
		push("producer-a", "a-1")
		Expect(history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})).
			To(HaveLen(1))

		push("producer-a", "a-2")
		Expect(history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})).
			To(HaveLen(2), "the committed write must invalidate the cached page and index the new row")
	})

	It("returns an empty page for a producer with no items and visits no row", func() {
		push("producer-b", "b-1")
		rowsVisited = 0
		Expect(history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})).
			To(BeEmpty())
		Expect(rowsVisited).To(Equal(0))
	})

	It("keeps one row when a duplicate re-push moves the created_at", func() {
		first := push("producer-a", "same-key")
		second := push("producer-a", "same-key")
		Expect(second).To(Equal(first), "the re-push collapses onto the open row")

		rows := history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})
		Expect(rows).To(HaveLen(1),
			"a moved created_at must remove the old producer-index key, not duplicate the row")
	})

	It("rebuilds the producer index on the first read after it is lost", func() {
		push("producer-a", "a-1")
		push("producer-b", "b-1")
		err := raw.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			return tx.DeleteBucket(ctx, attentionHistoryByProducerIndexBucketName)
		})
		Expect(err).To(BeNil())

		rows := history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})
		Expect(rows).To(HaveLen(1), "the lost index must be rebuilt from the items bucket")
	})

	dropProducerIndex := func() {
		err := raw.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			if err := tx.DeleteBucket(ctx, attentionHistoryByProducerIndexBucketName); err != nil &&
				!isNotFound(err) {
				return err
			}
			if err := tx.DeleteBucket(ctx, historyByProducerBuildStateBucketName); err != nil &&
				!isNotFound(err) {
				return err
			}
			return nil
		})
		Expect(err).To(BeNil())
	}

	It("resumes an interrupted build from its persisted cursor and completes", func() {
		a1 := push("producer-a", "a-1")
		push("producer-b", "b-1")
		a2 := push("producer-a", "a-2")
		push("producer-b", "b-2")
		dropProducerIndex()

		originalBatch := historyByProducerBuildBatchSize
		originalHook := historyByProducerBatchHook
		DeferCleanup(func() {
			historyByProducerBuildBatchSize = originalBatch
			historyByProducerBatchHook = originalHook
		})
		historyByProducerBuildBatchSize = 1
		readCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		historyByProducerBatchHook = cancel

		// The request context is cancelled after the first batch, as a client
		// timeout cancels a real producer-filtered poll.
		_, err := store.HistoryJSON(
			readCtx, 10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}},
		)
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, context.Canceled)).To(BeTrue())

		// The first batch committed its cursor and the index is not yet marked built.
		built, err := store.historyByProducerIndexBuilt(ctx)
		Expect(err).To(BeNil())
		Expect(built).To(BeFalse(), "a cancelled build must not mark the index built")
		var cursor string
		err = raw.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
			cursor, err = batchedIndexBuildCursor(ctx, tx, store.historyByProducerBuildSpec())
			return err
		})
		Expect(err).To(BeNil())
		Expect(cursor).NotTo(BeEmpty(), "the interrupted build must persist its cursor")

		// The next request resumes from the cursor and finishes.
		historyByProducerBatchHook = nil
		rows := history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})
		Expect(rows).To(HaveLen(2))
		Expect([]ItemID{rows[0].ItemID, rows[1].ItemID}).To(Equal([]ItemID{a2, a1}))
		built, err = store.historyByProducerIndexBuilt(ctx)
		Expect(err).To(BeNil())
		Expect(built).To(BeTrue())
	})

	interruptBuild := func() {
		originalBatch := historyByProducerBuildBatchSize
		originalHook := historyByProducerBatchHook
		DeferCleanup(func() {
			historyByProducerBuildBatchSize = originalBatch
			historyByProducerBatchHook = originalHook
		})
		historyByProducerBuildBatchSize = 1
		readCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		historyByProducerBatchHook = cancel
		_, err := store.HistoryJSON(
			readCtx, 10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}},
		)
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, context.Canceled)).To(BeTrue())
		historyByProducerBatchHook = nil
	}

	dropIndexBucketOnly := func() {
		err := raw.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			if err := tx.DeleteBucket(
				ctx,
				attentionHistoryByProducerIndexBucketName,
			); err != nil && !isNotFound(err) {
				return err
			}
			return nil
		})
		Expect(err).To(BeNil())
	}

	It("starts the build over when the index bucket is dropped after an interruption", func() {
		a1 := push("producer-a", "a-1")
		push("producer-b", "b-1")
		a2 := push("producer-a", "a-2")
		push("producer-b", "b-2")
		dropProducerIndex()
		interruptBuild()
		dropIndexBucketOnly()

		rows := history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})
		Expect(rows).To(HaveLen(2),
			"a cursor whose index bucket is gone must restart the build")
		Expect([]ItemID{rows[0].ItemID, rows[1].ItemID}).To(Equal([]ItemID{a2, a1}))
	})

	It(
		"starts the build over when a write recreates the index bucket after an interruption",
		func() {
			a1 := push("producer-a", "a-1")
			push("producer-b", "b-1")
			a2 := push("producer-a", "a-2")
			push("producer-b", "b-2")
			dropProducerIndex()
			interruptBuild()
			dropIndexBucketOnly()
			// An ordinary write recreates the index bucket with only the new item: the
			// surviving cursor must not be trusted (it would skip a1 and a2 for ever).
			a3 := push("producer-a", "a-3")

			rows := history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})
			Expect(rows).To(HaveLen(3),
				"a recreated index bucket must restart the build, not resume the stale cursor")
			Expect([]ItemID{rows[0].ItemID, rows[1].ItemID, rows[2].ItemID}).
				To(Equal([]ItemID{a3, a2, a1}))
		},
	)

	It("returns ErrHistoryByProducerIndexBuilding to a concurrent caller mid-build", func() {
		push("producer-a", "a-1")
		push("producer-b", "b-1")
		dropProducerIndex()

		originalBatch := historyByProducerBuildBatchSize
		originalHook := historyByProducerBatchHook
		DeferCleanup(func() {
			historyByProducerBuildBatchSize = originalBatch
			historyByProducerBatchHook = originalHook
		})
		historyByProducerBuildBatchSize = 1
		var nestedErr error
		nested := false
		historyByProducerBatchHook = func() {
			if nested {
				return
			}
			nested = true
			nestedErr = store.ensureHistoryByProducerIndex(ctx)
		}

		rows := history(10, 0, HistoryFilter{Producers: []ProducerID{"producer-a"}})
		Expect(rows).To(HaveLen(1), "the builder's own request still completes")
		Expect(stderrors.Is(nestedErr, ErrHistoryByProducerIndexBuilding)).To(BeTrue(),
			"a caller arriving mid-build must get the retryable building error")
	})
})
