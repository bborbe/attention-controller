// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"sync"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attention store history answered_at filter", func() {
	var (
		ctx   context.Context
		db    libkv.DB
		store *attentionStore
		now   time.Time
	)

	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = db.Close() })
		now = base
		concrete, ok := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
				return libtime.DateTime(now)
			}),
			libtime.Duration(15*60*1e9),
		).(*attentionStore)
		Expect(ok).To(BeTrue())
		store = concrete
	})

	pushAt := func(created time.Time, producer, dedup string) Item {
		now = created
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(producer),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + producer),
			DedupKey:        DedupKey(dedup),
			InterruptClass:  "pick",
			Payload:         "Pick one",
			AnswerMechanism: MessageAnswerMechanism,
			Options:         AnswerOptions{{Label: "allow"}},
		})
		Expect(err).NotTo(HaveOccurred())
		return *item
	}

	answerAt := func(answered time.Time, itemID ItemID) Item {
		now = answered
		answeredItem, err := store.Answer(
			ctx, itemID, "attention-board", "",
			AllowDecision,
			&Answer{Kind: OptionAnswerKind, Value: "allow"}, nil, nil,
		)
		Expect(err).NotTo(HaveOccurred())
		return *answeredItem
	}

	idsOf := func(items Items) []string {
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.ItemID.String())
		}
		return ids
	}

	// clientSideWindow is the reference: the unfiltered full walk classified by
	// answered_at, which is what the filtered read must equal.
	clientSideWindow := func(from, to time.Time) []string {
		all, err := store.History(ctx, 0, 0)
		Expect(err).NotTo(HaveOccurred())
		var ids []string
		for _, item := range all {
			if item.AnsweredAt == nil {
				continue
			}
			answered := item.AnsweredAt.Time()
			if answered.Before(from) || answered.After(to) {
				continue
			}
			ids = append(ids, item.ItemID.String())
		}
		return ids
	}

	It("returns exactly the inclusive window, including a card created before it", func() {
		from := base
		to := base.Add(time.Hour)
		before := pushAt(base.Add(-2*time.Hour), "session-a", "before")
		answerAt(base.Add(-time.Second), before.ItemID)
		atFrom := pushAt(base.Add(-3*time.Hour), "session-a", "at-from")
		answerAt(from, atFrom.ItemID)
		inside := pushAt(base.Add(-2*time.Hour), "session-a", "inside")
		answerAt(base.Add(30*time.Minute), inside.ItemID)
		atTo := pushAt(base.Add(-2*time.Hour), "session-b", "at-to")
		answerAt(to, atTo.ItemID)
		after := pushAt(base.Add(-2*time.Hour), "session-a", "after")
		answerAt(to.Add(time.Second), after.ItemID)
		unanswered := pushAt(base.Add(-2*time.Hour), "session-a", "unanswered")

		// The filtered read runs FIRST so a cache key that omitted the time bounds
		// would answer the unfiltered read below from this page.
		items, err := store.History(ctx, 0, 0, HistoryFilter{
			AnsweredFrom: ptrUTCTime(from),
			AnsweredTo:   ptrUTCTime(to),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(idsOf(items)).To(ConsistOf(
			atFrom.ItemID.String(),
			inside.ItemID.String(),
			atTo.ItemID.String(),
		))
		Expect(idsOf(items)).NotTo(ContainElement(before.ItemID.String()))
		Expect(idsOf(items)).NotTo(ContainElement(after.ItemID.String()))
		Expect(idsOf(items)).NotTo(ContainElement(unanswered.ItemID.String()))
		Expect(idsOf(items)).To(ConsistOf(clientSideWindow(from, to)))

		// The unfiltered read is unchanged: every item, newest creation first.
		all, err := store.History(ctx, 0, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(all).To(HaveLen(6))

		// Additive with the existing filters.
		onlyB, err := store.History(ctx, 0, 0, HistoryFilter{
			Producers:    []ProducerID{"session-b"},
			AnsweredFrom: ptrUTCTime(from),
			AnsweredTo:   ptrUTCTime(to),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(idsOf(onlyB)).To(ConsistOf(atTo.ItemID.String()))
	})

	It("moves and removes the index entry when an answer is reopened and re-answered", func() {
		item := pushAt(base.Add(-3*time.Hour), "session-a", "reopen")
		answerAt(base, item.ItemID)
		_, err := store.SettleAnswer(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(settled.AnsweredAt).NotTo(BeNil())

		reopened, err := store.ReopenAfterFailedDelivery(
			ctx, item.ItemID, "attempt-1", "delivery failed", settled.AnsweredAt,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(reopened.AnsweredAt).To(BeNil())

		// The cleared answer leaves the index: the old window no longer sees it.
		cleared, err := store.History(ctx, 0, 0, HistoryFilter{
			AnsweredFrom: ptrUTCTime(base),
			AnsweredTo:   ptrUTCTime(base.Add(time.Hour)),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(cleared).To(BeEmpty())

		// A re-answer lands under the NEW answered_at, not the old one.
		answerAt(base.Add(2*time.Hour), item.ItemID)
		oldWindow, err := store.History(ctx, 0, 0, HistoryFilter{
			AnsweredFrom: ptrUTCTime(base),
			AnsweredTo:   ptrUTCTime(base.Add(time.Hour)),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(oldWindow).To(BeEmpty())
		newWindow, err := store.History(ctx, 0, 0, HistoryFilter{
			AnsweredFrom: ptrUTCTime(base.Add(2 * time.Hour)),
			AnsweredTo:   ptrUTCTime(base.Add(3 * time.Hour)),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(idsOf(newWindow)).To(ConsistOf(item.ItemID.String()))
	})

	It("rebuilds the answered-at index from the items and returns the same set", func() {
		from := base
		to := base.Add(time.Hour)
		answered := pushAt(base.Add(-2*time.Hour), "session-a", "answered")
		answerAt(base.Add(30*time.Minute), answered.ItemID)
		pushAt(base.Add(-2*time.Hour), "session-a", "open-only")
		filter := HistoryFilter{
			AnsweredFrom: ptrUTCTime(from),
			AnsweredTo:   ptrUTCTime(to),
		}
		first, err := store.History(ctx, 0, 0, filter)
		Expect(err).NotTo(HaveOccurred())
		Expect(idsOf(first)).To(ConsistOf(answered.ItemID.String()))

		// Drop the index (marker included) and the build state, so the next
		// filtered read rebuilds from the items bucket alone.
		err = db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			if err := tx.DeleteBucket(ctx, attentionAnsweredAtIndexBucketName); err != nil &&
				!isNotFound(err) {
				return err
			}
			if err := tx.DeleteBucket(ctx, answeredAtIndexBuildStateBucketName); err != nil &&
				!isNotFound(err) {
				return err
			}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		// One write drops the cached page, so the read below is served by the
		// rebuilt index rather than the pre-drop cache entry.
		pushAt(base.Add(-2*time.Hour), "session-a", "open-after-drop")

		rebuilt, err := store.History(ctx, 0, 0, filter)
		Expect(err).NotTo(HaveOccurred())
		Expect(idsOf(rebuilt)).To(ConsistOf(answered.ItemID.String()))
		Expect(idsOf(rebuilt)).To(ConsistOf(clientSideWindow(from, to)))
	})

	It("indexes an answer written mid-build, errors concurrent filtered reads, and blocks no read", func() {
		from := base
		to := base.Add(time.Hour)
		first := pushAt(base.Add(-2*time.Hour), "session-a", "first")
		answerAt(base.Add(10*time.Minute), first.ItemID)
		second := pushAt(base.Add(-2*time.Hour), "session-a", "second")
		answerAt(base.Add(20*time.Minute), second.ItemID)
		midBuild := pushAt(base.Add(-2*time.Hour), "session-a", "mid-build")

		// Simulate a migrated store: the fresh-store pushes above marked the index
		// built, so drop it to force the lazy batched build on the next read.
		err := db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			if err := tx.DeleteBucket(ctx, attentionAnsweredAtIndexBucketName); err != nil &&
				!isNotFound(err) {
				return err
			}
			if err := tx.DeleteBucket(ctx, answeredAtIndexBuildStateBucketName); err != nil &&
				!isNotFound(err) {
				return err
			}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		originalBatch := answeredAtIndexBuildBatchSize
		originalHook := answeredAtIndexBatchHook
		DeferCleanup(func() {
			answeredAtIndexBuildBatchSize = originalBatch
			answeredAtIndexBatchHook = originalHook
		})
		answeredAtIndexBuildBatchSize = 1
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		answeredAtIndexBatchHook = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}

		filter := HistoryFilter{
			AnsweredFrom: ptrUTCTime(from),
			AnsweredTo:   ptrUTCTime(to),
		}
		type result struct {
			items Items
			err   error
		}
		done := make(chan result, 1)
		go func() {
			items, err := store.History(ctx, 0, 0, filter)
			done <- result{items: items, err: err}
		}()
		<-entered

		// A filtered caller arriving mid-build gets a retryable error, never a
		// partial page.
		_, err = store.History(ctx, 0, 0, filter)
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, ErrAnsweredAtIndexBuilding)).To(BeTrue())

		// An unfiltered read is not blocked by the paused build.
		all, err := store.History(ctx, 0, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(all).To(HaveLen(3))

		// An answer arriving mid-build must still be in the index.
		answerAt(base.Add(30*time.Minute), midBuild.ItemID)
		close(release)

		got := <-done
		Expect(got.err).NotTo(HaveOccurred())
		Expect(idsOf(got.items)).To(ConsistOf(
			first.ItemID.String(),
			second.ItemID.String(),
			midBuild.ItemID.String(),
		))
	})
})

// ptrUTCTime is the pointer form HistoryFilter's optional bounds take.
func ptrUTCTime(t time.Time) *libtime.DateTime {
	d := libtime.DateTime(t)
	return &d
}
