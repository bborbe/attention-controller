// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// HistoryEach and DeliveryAttemptsEach are the folding forms of the two
// whole-population reads the stage-delta collector makes. The property that
// matters is not that they are cheaper but that they AGREE with the reads they
// replace: the same items in the same order, and the same attempts. A fold that
// saw a different population would change the histogram it produces, which is
// exactly the drift SC3's capture comparison exists to catch.
var _ = Describe("Folding reads", func() {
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

	push := func(attentionStore pkg.AttentionStore, dedupKey string) *pkg.Item {
		item, err := attentionStore.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("session-a"),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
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

	It("visits exactly the items History returns, in the same order", func() {
		attentionStore := store()
		// Pushed at distinct instants so the newest-first order is deterministic.
		first := push(attentionStore, "gate-1")
		now = now.Add(stdtime.Minute)
		second := push(attentionStore, "gate-2")
		now = now.Add(stdtime.Minute)
		third := push(attentionStore, "gate-3")

		history, err := attentionStore.History(ctx, 0, 0)
		Expect(err).To(BeNil())

		var visited []pkg.ItemID
		err = attentionStore.HistoryEach(ctx, func(item pkg.Item) error {
			visited = append(visited, item.ItemID)
			return nil
		})
		Expect(err).To(BeNil())

		expected := make([]pkg.ItemID, 0, len(history))
		for _, item := range history {
			expected = append(expected, item.ItemID)
		}
		Expect(visited).To(Equal(expected))
		Expect(visited).To(HaveLen(3))
		Expect(visited).To(Equal([]pkg.ItemID{third.ItemID, second.ItemID, first.ItemID}))
	})

	It("stops on a visitor error and returns it unchanged", func() {
		attentionStore := store()
		push(attentionStore, "gate-1")
		now = now.Add(stdtime.Minute)
		push(attentionStore, "gate-2")

		sentinel := errors.New("stop the walk")
		visited := 0
		err := attentionStore.HistoryEach(ctx, func(pkg.Item) error {
			visited++
			return sentinel
		})
		Expect(err).To(MatchError(sentinel))
		Expect(visited).To(Equal(1), "the walk must stop at the first visitor error")
	})

	It("visits exactly the attempts DeliveryAttempts returns", func() {
		attentionStore := store()
		delivered := push(attentionStore, "gate-1")
		held := push(attentionStore, "gate-2")
		_, err := attentionStore.RecordAttempt(
			ctx, delivered.ItemID, "supervisor:attention-next", pkg.DeliveredOutcome,
			"",
		)
		Expect(err).To(BeNil())
		_, err = attentionStore.RecordAttempt(
			ctx, held.ItemID, "supervisor:attention-next", pkg.HeldOutcome,
			"",
		)
		Expect(err).To(BeNil())

		attempts, err := attentionStore.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())

		visited := map[pkg.ItemID]pkg.DeliveryAttempt{}
		err = attentionStore.DeliveryAttemptsEach(
			ctx,
			func(itemID pkg.ItemID, attempt pkg.DeliveryAttempt) error {
				visited[itemID] = attempt
				return nil
			},
		)
		Expect(err).To(BeNil())
		Expect(visited).To(Equal(attempts))
	})
})
