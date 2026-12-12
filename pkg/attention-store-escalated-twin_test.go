// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// This file covers the 2026-12-11 defect: an operator-targeted, open, unexpired
// item was absent from the board because suppressAnsweredTwins matched a durable
// answered record from a byte-identical earlier ask. The item that exposed it
// (`2d0d8e01`, `fleet-keeper-lapse-1800000000-d0`) had been ESCALATED at
// 10:43:42Z, after its answered twin (`ccb08806`) was answered at 09:38:50Z.
//
// ⚠️ The rule these specs pin is narrow on purpose. Suppression still withholds
// an un-escalated byte-identical re-raise — that is the 2026-11-15 one-ask-one-card
// property, and it is the negative control below. Only an ESCALATED item is
// exempt, because escalation is the store's own act of raising the ask to a
// higher tier and withholding it defeats that act.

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

var _ = Describe("AttentionStore escalated re-raise", func() {
	var ctx context.Context
	var db libkv.DB
	var clock libtime.CurrentDateTime
	var store pkg.AttentionStore
	var liveness *mocks.SessionLivenessChecker

	const (
		heartbeatWindow = libtime.Duration(15 * 60 * 1e9)
		oneHour         = libtime.Duration(60 * 60 * 1e9)

		// A dashed lowercase UUID: § Escalation refuses anything else.
		escalatingSession = "02b9b907-f905-4bbb-a0d8-8ec536d5366d"
	)

	// The live card's own text, verbatim. Byte-identical across the answered twin
	// and the re-raise is what makes the ask identity match.
	lapsePayload := pkg.Payload(
		"The fleet round has been stale for 60 min (no registered fleet manager). " +
			"That is past the longest healthy round measured, so this is a lapse, " +
			"not a slow round. Check its tab and re-arm its loop " +
			"(/supervisor:fleet-loop), or restart it deliberately. ",
	)

	cronPush := func(dedup pkg.DedupKey) pkg.ItemID {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "fleet-keeper",
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:fleet-keeper"),
			DedupKey:        dedup,
			InterruptClass:  "pick",
			Payload:         lapsePayload,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			OperatorOnly:    true,
		})
		Expect(err).To(BeNil())
		return item.ItemID
	}

	sessionPush := func(dedup pkg.DedupKey) pkg.ItemID {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-manager-1",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-manager-1"),
			DedupKey:        dedup,
			InterruptClass:  "pick",
			Payload:         lapsePayload,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			OperatorOnly:    true,
		})
		Expect(err).To(BeNil())
		return item.ItemID
	}

	answer := func(id pkg.ItemID) {
		_, err := store.Answer(
			ctx, id, "attention-board", "", pkg.Decision(""), nil, nil, nil,
		)
		Expect(err).To(BeNil())
	}

	escalate := func(id pkg.ItemID) {
		_, err := store.Escalate(ctx, id, escalatingSession)
		Expect(err).To(BeNil())
	}

	board := func() map[pkg.ItemID]struct{} {
		items, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		out := make(map[pkg.ItemID]struct{}, len(items))
		for _, item := range items {
			out[item.ItemID] = struct{}{}
		}
		return out
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())

		liveness = &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)

		clock = libtime.NewCurrentDateTime()
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			heartbeatWindow,
		)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// SC1, SC2 — the defect. Pre-fix this FAILS: the board withholds the item.
	It("cards an escalated re-raise of an already-answered ask", func() {
		twin := cronPush(pkg.DedupKey("fleet-keeper-lapse-1800000000-d0"))
		answer(twin)

		reRaise := cronPush(pkg.DedupKey("fleet-keeper-lapse-1800000000-d0"))
		Expect(reRaise).NotTo(Equal(twin))

		escalate(reRaise)
		escalated, err := store.Get(ctx, reRaise)
		Expect(err).To(BeNil())
		Expect(escalated.EscalatedAt).NotTo(BeNil())
		Expect(escalated.Target.IsOperator()).To(BeTrue())

		// The escalation is what the board must honour.
		Expect(board()).To(HaveKey(reRaise))
	})

	// SC3 — the negative control the fix must not break. The 2026-11-15
	// one-ask-one-card property: an un-escalated byte-identical re-raise is still
	// withheld.
	It("still withholds an un-escalated re-raise of an already-answered ask", func() {
		twin := cronPush(pkg.DedupKey("fleet-keeper-lapse-1796991850-d0"))
		answer(twin)

		reRaise := cronPush(pkg.DedupKey("fleet-keeper-lapse-1796991850-d0"))
		Expect(reRaise).NotTo(Equal(twin))

		Expect(board()).NotTo(HaveKey(reRaise))
	})

	// SC3 — the write-side half. closeRedundantReraises closes a non-cron
	// redundant re-raise; an escalated one must survive, or the read-side
	// exemption is undone a sweep later.
	It("does not close an escalated re-raise in the answered sweep", func() {
		twin := sessionPush(pkg.DedupKey("lapse:sweep"))
		answer(twin)

		reRaise := sessionPush(pkg.DedupKey("lapse:sweep"))
		Expect(reRaise).NotTo(Equal(twin))
		escalate(reRaise)

		// maxAge is long, so the answered twin is not swept here — only the
		// redundant-re-raise pass runs.
		_, err := store.SweepAnswered(ctx, oneHour)
		Expect(err).To(BeNil())

		survivor, err := store.Get(ctx, reRaise)
		Expect(err).To(BeNil())
		Expect(survivor.State).To(Equal(pkg.OpenState))
		Expect(board()).To(HaveKey(reRaise))
	})

	// SC3 — the fix must not hand back the no-writer-lock property.
	It("takes no write transaction on a steady-state board read", func() {
		twin := cronPush(pkg.DedupKey("fleet-keeper-lapse-1800000000-d0"))
		answer(twin)
		escalate(cronPush(pkg.DedupKey("fleet-keeper-lapse-1800000000-d0")))

		counting := &countingDB{DB: db}
		countingStore := pkg.NewAttentionStore(
			counting,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			heartbeatWindow,
		)

		// Warm-up builds the answered index; that one build is allowed to write.
		_, err := countingStore.ReadBoard(ctx)
		Expect(err).To(BeNil())

		counting.updates = 0
		_, err = countingStore.ReadBoard(ctx)
		Expect(err).To(BeNil())
		Expect(counting.updates).To(Equal(0))
	})
})
