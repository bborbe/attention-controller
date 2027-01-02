// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal spec for the decoded read snapshot: repeated ReadBoard/Read calls
// between writes reuse the decoded item list, and a committed write drops it so
// the next read reflects the change.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("readSnapshotCache", func() {
	It("drops a decode that started before a write", func() {
		cache := newReadSnapshotCache()
		items, gen := cache.snapshot(true)
		Expect(items).To(BeNil())
		cache.invalidate()
		cache.store(true, gen, []storedItem{{key: "k", item: Item{ItemID: "k"}}})
		after, _ := cache.snapshot(true)
		Expect(after).To(BeNil(), "a decode from before the write must not be stored")
	})
})

var _ = Describe("decoded read snapshot", func() {
	const sessionID = "11111111-2222-4333-8444-555555555555"

	var (
		ctx   context.Context
		store AttentionStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		raw, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(raw.Close()).To(BeNil())
		})
		clock := libtime.NewCurrentDateTime()
		store = NewAttentionStore(
			raw,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	push := func(dedup string) Item {
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        DedupKey(dedup),
			InterruptClass:  "pick",
			Payload:         "pick — 1. A · 2. B",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "A", Recommended: true},
				{Label: "B"},
			},
		})
		Expect(err).To(BeNil())
		return *pushed
	}

	snapshot := func(live bool) []storedItem {
		concrete, ok := store.(*attentionStore)
		Expect(ok).To(BeTrue())
		items, _ := concrete.readSnapshot.snapshot(live)
		return items
	}

	It("reuses the decoded live list between writes and drops it on a write", func() {
		first := push("snapshot-1")
		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(board).To(HaveLen(1))

		board2, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(board2).To(HaveLen(1))
		cached := snapshot(true)
		Expect(cached).To(HaveLen(1), "a read after the indexes exist must cache the decoded list")

		board3, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(board3).To(HaveLen(1))
		Expect(&snapshot(true)[0]).To(BeIdenticalTo(&cached[0]),
			"a second read between writes must reuse the decoded list")

		second := push("snapshot-2")
		Expect(snapshot(true)).To(BeNil(), "a committed write must drop the decoded list")

		board4, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(board4).To(HaveLen(2))
		Expect([]ItemID{board4[0].ItemID, board4[1].ItemID}).To(
			ContainElements(first.ItemID, second.ItemID))
	})

	It("reuses the decoded open list between writes and drops it on a write", func() {
		first := push("snapshot-open-1")
		open, err := store.Read(ctx)
		Expect(err).To(BeNil())
		Expect(open).To(HaveLen(1))

		open2, err := store.Read(ctx)
		Expect(err).To(BeNil())
		Expect(open2).To(HaveLen(1))
		cached := snapshot(false)
		Expect(
			cached,
		).To(HaveLen(1), "a read after the open index exists must cache the decoded list")

		open3, err := store.Read(ctx)
		Expect(err).To(BeNil())
		Expect(open3).To(HaveLen(1))
		Expect(&snapshot(false)[0]).To(BeIdenticalTo(&cached[0]),
			"a second read between writes must reuse the decoded list")

		second := push("snapshot-open-2")
		Expect(snapshot(false)).To(BeNil(), "a committed write must drop the decoded list")

		open4, err := store.Read(ctx)
		Expect(err).To(BeNil())
		Expect(open4).To(HaveLen(2))
		Expect([]ItemID{open4[0].ItemID, open4[1].ItemID}).To(
			ContainElements(first.ItemID, second.ItemID))
	})
})
