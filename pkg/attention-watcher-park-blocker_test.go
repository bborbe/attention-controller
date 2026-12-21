// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// SC6 on a REAL store: a live-but-detached dtach session parks on the
// `no pane on …` blocker, the park record keeps the carrier's verdict and
// reason verbatim, and further ticks neither grow the attempt count nor clear
// the park. Once the wrapper resolves the pane again, the park is released and
// the answer is delivered.

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("a live-but-detached dtach session park on a real store", func() {
	var (
		ctx     context.Context
		clock   libtime.CurrentDateTime
		store   pkg.AttentionStore
		carrier *recordingCarrier
		job     pkg.AttentionWatcherJob
		item    pkg.Item
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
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

		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:1da93b8e-1111-2222-3333-444455556666"),
			DedupKey:        pkg.DedupKey("detached-dtach-park"),
			InterruptClass:  "pick",
			Payload:         "review: `bborbe/claude-supervisor#1435` — approve it on GitHub and I merge",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "review", Recommended: true},
				{Label: "not now"},
			},
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx,
			pushed.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "review"},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		item = *answered

		carrier = &recordingCarrier{
			verdict:     pkg.DeliveryRefuse,
			reason:      "no pane on /dev/ttys096 for session 1da93b8e",
			sessionPane: pkg.SessionPaneResult{Found: false},
		}
		job = pkg.NewAttentionWatcherJob(store, carrier, nopHeadless{}, time.Hour, clock)
	})

	It("keeps the park and its reason across ticks, then delivers once the pane resolves", func() {
		for i := 0; i < pkg.DeliveryAttemptParkThreshold; i++ {
			if i > 0 {
				clock.SetNow(libtime.DateTime(
					clock.Now().Time().Add(pkg.DeliveryAttemptBackoff + time.Second),
				))
			}
			Expect(job.DeliverOnce(ctx)).To(Succeed())
		}
		Expect(carrier.calls).To(HaveLen(pkg.DeliveryAttemptParkThreshold))

		parks, err := store.DeliveryParks(ctx)
		Expect(err).To(BeNil())
		park, parked := parks[item.ItemID]
		Expect(parked).To(BeTrue(), "the threshold parks the item")
		Expect(park.Verdict).To(Equal(pkg.DeliveryRefuse))
		Expect(park.Reason).To(ContainSubstring("no pane on "),
			"the park keeps the blocker's own reason verbatim")
		Expect(park.Attempts).To(Equal(pkg.DeliveryAttemptParkThreshold))

		counts, err := store.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts[item.ItemID].Count).To(Equal(pkg.DeliveryAttemptParkThreshold))

		// Further ticks with the session still live and the pane still unresolved:
		// the park holds, the count does not grow, and nothing is attempted.
		for i := 0; i < 2; i++ {
			clock.SetNow(libtime.DateTime(
				clock.Now().Time().Add(pkg.DeliveryAttemptBackoff + time.Second),
			))
			Expect(job.DeliverOnce(ctx)).To(Succeed())
		}
		Expect(carrier.calls).To(HaveLen(pkg.DeliveryAttemptParkThreshold))
		parks, err = store.DeliveryParks(ctx)
		Expect(err).To(BeNil())
		park, parked = parks[item.ItemID]
		Expect(parked).To(BeTrue(), "the park record stays while the pane does not resolve")
		Expect(park.Verdict).To(Equal(pkg.DeliveryRefuse))
		Expect(park.Reason).To(ContainSubstring("no pane on "))
		counts, err = store.DeliveryAttemptCounts(ctx)
		Expect(err).To(BeNil())
		Expect(counts[item.ItemID].Count).To(Equal(pkg.DeliveryAttemptParkThreshold),
			"no attempt count growth while parked")

		// The wrapper resolves the session's pane again: release and deliver.
		carrier.sessionPane = pkg.SessionPaneResult{PaneID: 5, Found: true}
		carrier.verdict = pkg.DeliveryOK
		carrier.reason = "typed into pane 5 and submitted (Enter attempt 1)"
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		Expect(carrier.calls).To(HaveLen(pkg.DeliveryAttemptParkThreshold + 1))
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState))
		Expect(settled.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))
		parks, err = store.DeliveryParks(ctx)
		Expect(err).To(BeNil())
		Expect(parks).NotTo(HaveKey(item.ItemID), "the park is cleared on release")
	})
})
