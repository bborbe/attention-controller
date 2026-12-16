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

// A cron producer's card has no session to deliver into: the producer drains
// its own answer by polling (`attention-ask.py poll`), never by an arm typing
// into a pane. Holding the answer open waiting for a `delivered` attempt that
// can never exist left the card `state: open` forever and poll printed OPEN —
// measured 2026-12-16: 85 stalled-tab cards and 47 other cron cards sat open
// with answers set.
var _ = Describe("a cron producer's answer", func() {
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

	push := func(kind pkg.ProducerKind, producerID string, ref pkg.LivenessRef) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(producerID),
			ProducerKind:    kind,
			LivenessRef:     ref,
			DedupKey:        "stuck-tab:demo:0",
			InterruptClass:  "pick",
			Payload:         "STALLED TAB WORKER: demo has made no progress for 2+ sweeps. Restart it now?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "restart it"}, {Label: "leave it"}},
		})
		Expect(err).To(BeNil())
		return item
	}

	It("settles to answered instead of holding a cron card with no session target", func() {
		item := push(
			pkg.CronProducerKind,
			"stalled-tab:demo",
			pkg.LivenessRef("owner:stalled-tab:demo"),
		)

		got, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "restart it"}, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.AnsweredState),
			"a cron card has no arm to deliver to, so the answer must settle at once")
		Expect(got.AnsweredAt).NotTo(BeNil())
	})

	It("still holds a cron card whose liveness ref names a real session", func() {
		item := push(
			pkg.CronProducerKind,
			"cron-probe",
			pkg.LivenessRef("owner:11111111-2222-3333-4444-555555555555"),
		)

		got, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "restart it"}, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState),
			"a deliverable target keeps the hold until an arm observes delivery")
	})

	It("settles a legacy session-kind card whose target is a producer label", func() {
		// The 85 stalled-tab cards were posted before the producer declared
		// `cron`, so their producer_kind is `session` while their liveness ref is
		// `owner:stalled-tab:<slug>` — still no deliverable session.
		item := push(
			pkg.SessionProducerKind,
			"stalled-tab:legacy",
			pkg.LivenessRef("owner:stalled-tab:legacy"),
		)

		got, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "restart it"}, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.AnsweredState))
	})

	It("settles a cron card whose target is not its own producer label", func() {
		// Isolates the notDeliverableByDesign branch: the liveness ref is a
		// non-session label that does NOT equal the producer id, so only the
		// cron-kind rule can exempt the hold.
		item := push(
			pkg.CronProducerKind,
			"cron-probe",
			pkg.LivenessRef("owner:close-obsolete-agent-tasks"),
		)

		got, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "restart it"}, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.AnsweredState))
	})

	It("still holds a session-kind card whose label ref is not its own producer id", func() {
		// Isolates the legacy-label branch's equality check: the ref names a
		// non-UUID label, but not the producer's own id, so it is not a
		// producer-label card and the answer keeps its hold.
		item := push(
			pkg.SessionProducerKind,
			"session-a",
			pkg.LivenessRef("owner:some-other-label"),
		)

		got, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "restart it"}, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("still holds a session-kind card whose own owner ref is a UUID", func() {
		// Isolates the UUID guard: the ref equals the producer id, but the id is
		// a real session id, so the card is deliverable and keeps its hold.
		const session = "11111111-2222-3333-4444-555555555555"
		item := push(
			pkg.SessionProducerKind,
			session,
			pkg.LivenessRef("owner:"+session),
		)

		got, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "restart it"}, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})
})
