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

// The request-id join a permission-integrity investigation needs: a park's
// request id is what the wrapper logs, and the item carrying the answer must
// stay reachable by it after that item closes. Before this filter the only
// route was a direct read of the live BoltDB.
var _ = Describe("AttentionStore History request_id filter", func() {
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

	// pushPermission stores one permission card bound to a wrapper request id.
	pushPermission := func(producer pkg.ProducerID, dedup pkg.DedupKey, requestID string) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      producer,
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + producer.String()),
			DedupKey:        dedup,
			InterruptClass:  "approve",
			Payload:         "Bash: kubectl delete pod",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			RequestID:       requestID,
		})
		Expect(err).To(BeNil())
		return item
	}

	requestIDsOf := func(items pkg.Items) []string {
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.RequestID)
		}
		return ids
	}

	It("resolves a CLOSED item by its request id", func() {
		// The whole point of the filter: the item must still be reachable once it
		// has left the queue, which Read and ReadBoard exclude by design.
		item := pushPermission("session-a", "park:1", "dnfc19wabg5s")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "session-a",
			pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		// ⚠️ An attempt FIRST, since 2026-12-13: a held card may be closed only
		// once a delivery arm has looked at the answer (see heldCloseAllowed).
		_, err = store.RecordAttempt(
			ctx, item.ItemID, "watcher:attention-watcher:retrying", pkg.RetriedOutcome, "",
		)
		Expect(err).To(BeNil())
		closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))

		items, err := store.History(
			ctx, 0, 0,
			pkg.HistoryFilter{RequestID: "dnfc19wabg5s"},
		)
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(1))
		Expect(items[0].ItemID).To(Equal(item.ItemID))
		Expect(items[0].State).To(Equal(pkg.ClosedState))
		// SC2: the resolved item answers "who answered this park" on its own.
		Expect(items[0].AnsweredAt).NotTo(BeNil())
		Expect(items[0].AnsweredBy).To(Equal("attention-board"))
	})

	It("resolves an open item too", func() {
		item := pushPermission("session-a", "park:1", "dnfdgn7x2cps")
		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{RequestID: "dnfdgn7x2cps"})
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(1))
		Expect(items[0].ItemID).To(Equal(item.ItemID))
	})

	It("does not match a request id that is only a prefix of another", func() {
		// The raw-byte pre-check must anchor on the closing quote. Without it a
		// lookup for one gate answers with every gate sharing its first characters.
		pushPermission("session-a", "park:1", "dnfc19wabg5s")
		pushPermission("session-a", "park:2", "dnfc19wabg5s2")

		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{RequestID: "dnfc19wabg5s"})
		Expect(err).To(BeNil())
		Expect(requestIDsOf(items)).To(Equal([]string{"dnfc19wabg5s"}))
	})

	It("never returns an item that carries no request id", func() {
		// `request_id` is omitempty, so a non-permission card omits the key
		// entirely and the needle rules it out rather than matching an empty value.
		_, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        "plain-1",
			InterruptClass:  "approve",
			Payload:         "a plain question",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())

		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{RequestID: "dnfc19wabg5s"})
		Expect(err).To(BeNil())
		Expect(items).To(BeEmpty())
	})

	It("matches a request id JSON escapes", func() {
		pushPermission("session-a", "park:1", "gate<&>")
		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{RequestID: "gate<&>"})
		Expect(err).To(BeNil())
		Expect(requestIDsOf(items)).To(Equal([]string{"gate<&>"}))
	})

	It("treats an empty request id as no filter", func() {
		pushPermission("session-a", "park:1", "dnfc19wabg5s")
		pushPermission("session-b", "park:2", "dnfcglzlrcv4")
		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{RequestID: ""})
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(2))
	})

	It("requires every set field to hold", func() {
		pushPermission("session-a", "park:1", "dnfc19wabg5s")
		pushPermission("session-b", "park:2", "dnfcglzlrcv4")

		items, err := store.History(ctx, 0, 0, pkg.HistoryFilter{
			Producers: []pkg.ProducerID{"session-b"},
			RequestID: "dnfc19wabg5s",
		})
		Expect(err).To(BeNil())
		Expect(items).To(BeEmpty())
	})
})
