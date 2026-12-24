// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the pending-delivery population cache: unchanged input
// reuses the cached map with zero extra read transactions, and a committed
// pending write invalidates it so the next read reflects the change.

import (
	"context"
	"strconv"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// countingTxnDB counts both read and write transactions so a spec can prove
// the cached path opens neither.
type countingTxnDB struct {
	libkv.DB
	views   int
	updates int
}

func (c *countingTxnDB) View(
	ctx context.Context,
	fn func(ctx context.Context, tx libkv.Tx) error,
) error {
	c.views++
	return c.DB.View(ctx, fn)
}

func (c *countingTxnDB) Update(
	ctx context.Context,
	fn func(ctx context.Context, tx libkv.Tx) error,
) error {
	c.updates++
	return c.DB.Update(ctx, fn)
}

var _ = Describe("pendingDeliveriesCache", func() {
	const sessionID = "11111111-2222-4333-8444-555555555555"

	var (
		ctx   context.Context
		clock libtime.CurrentDateTime
		db    *countingTxnDB
		store AttentionStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		raw, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(raw.Close()).To(BeNil())
		})
		db = &countingTxnDB{DB: raw}
		clock = libtime.NewCurrentDateTime()
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	seq := 0
	answerCard := func(expiresAt *libtime.DateTime, permission bool) ItemID {
		seq++
		mechanism := MessageAnswerMechanism
		interrupt := InterruptClass("pick")
		if permission {
			mechanism = PermissionAnswerMechanism
			interrupt = InterruptClass("approve")
		}
		request := PushRequest{
			ProducerID:      ProducerID(sessionID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + sessionID),
			DedupKey:        DedupKey("pending-cache-" + strconv.Itoa(seq)),
			InterruptClass:  interrupt,
			Payload:         "cache spec card",
			AnswerMechanism: mechanism,
			ExpiresAt:       expiresAt,
		}
		if !permission {
			request.Options = AnswerOptions{
				{Label: "yes", Recommended: true},
				{Label: "no"},
			}
		}
		pushed, err := store.Push(ctx, request)
		Expect(err).To(BeNil())
		if permission {
			_, err = store.Answer(
				ctx, pushed.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
			)
		} else {
			_, err = store.Answer(
				ctx, pushed.ItemID, "attention-board", "", "",
				&Answer{Kind: OptionAnswerKind, Value: "yes"}, nil, nil,
			)
		}
		Expect(err).To(BeNil())
		return pushed.ItemID
	}

	It("reuses the cached population when unchanged and reflects a write on the next read", func() {
		a, ok := store.(*attentionStore)
		Expect(ok).To(BeTrue())
		first, err := a.pendingDeliveriesSnapshot(ctx)
		Expect(err).To(BeNil())
		Expect(first).To(BeEmpty())
		views := db.views
		again, err := a.pendingDeliveriesSnapshot(ctx)
		Expect(err).To(BeNil())
		Expect(again).To(BeEmpty())
		Expect(db.views).To(Equal(views),
			"an unchanged population must not open another read transaction")

		itemID := answerCard(nil, false)
		after, err := a.pendingDeliveriesSnapshot(ctx)
		Expect(err).To(BeNil())
		Expect(after).To(HaveKey(itemID.String()),
			"the committed pending write invalidated the cache and the next read sees it")
		Expect(after[itemID.String()].Status).To(Equal(PendingWaiting))

		views = db.views
		cached, err := a.pendingDeliveriesSnapshot(ctx)
		Expect(err).To(BeNil())
		Expect(cached).To(HaveKey(itemID.String()))
		Expect(db.views).To(Equal(views))
	})

	It("reflects an expiry written by ExpirePendingDeliveries on the next read", func() {
		a, ok := store.(*attentionStore)
		Expect(ok).To(BeTrue())
		expiry := clock.Now().Time().Add(time.Hour)
		expiresAt := libtime.DateTime(expiry)
		itemID := answerCard(&expiresAt, true)

		// Prime the cache with the waiting entry.
		before, err := a.pendingDeliveriesSnapshot(ctx)
		Expect(err).To(BeNil())
		Expect(before[itemID.String()].Status).To(Equal(PendingWaiting))

		clock.SetNow(libtime.DateTime(expiry.Add(time.Second)))
		expired, err := store.ExpirePendingDeliveries(ctx)
		Expect(err).To(BeNil())
		Expect(expired).To(Equal(1))

		after, err := a.pendingDeliveriesSnapshot(ctx)
		Expect(err).To(BeNil())
		Expect(after[itemID.String()].Status).To(Equal(PendingExpiredBeforeDelivery),
			"the expiry write invalidated the cache")
	})
})
