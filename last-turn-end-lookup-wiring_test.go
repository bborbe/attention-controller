// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("kept-answer flood wiring", func() {
	It("dates a card held at the first start from the session ledger", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()

		const sessionID = "11111111-2222-4333-8444-555555555555"
		ledger := pkg.NewSessionLedgerStore(db)
		app := &application{
			HeartbeatWindow:   "15m",
			DataDir:           GinkgoT().TempDir(),
			AttentionStateDir: GinkgoT().TempDir(),
			ProbeMode:         true, // reads nothing of this host
		}
		store, err := app.createAttentionStore(
			ctx, db, &mocks.SessionLivenessChecker{}, nil, ledger, // every session gone
			pkg.NewVaultAPITaskIndex(ctx, emptyVaultClient{}, "", libtime.NewCurrentDateTime()),
			nil, // no record store: the owner tier falls back to the ledger walk
		)
		Expect(err).To(BeNil())
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      sessionID,
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.ExplicitProvenanceClass,
			LivenessRef:     "session:" + sessionID,
			DedupKey:        "wired-last-turn-end",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "which way?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "left"}, {Label: "right"}},
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "right"}, nil, nil,
		)
		Expect(err).To(BeNil())
		turnEnd := libtime.NewCurrentDateTime().Now()
		Expect(ledger.Post(ctx, pkg.SessionLedgerEntry{
			SessionID: sessionID,
			Location:  pkg.LocalSessionHeartbeatLocation,
			SpawnedAt: item.CreatedAt,
			EndedAt:   &turnEnd,
		})).To(Succeed())
		firstSighting := libtime.NewCurrentDateTime().Now()
		_, err = store.MarkSessionEnded(ctx, item.ItemID, &firstSighting)
		Expect(err).To(BeNil())
		_, err = store.PrepareUndeliveredNotices(ctx)
		Expect(err).To(BeNil())

		got, err := store.ReconcileSessionEndedHeld(
			ctx, item.ItemID, pkg.QuestionSessionEndedCloseReason, answered.AnsweredAt,
		)

		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).NotTo(BeNil())
		Expect(got.SessionEndedAt.Time()).To(BeTemporally("==", turnEnd.Time()))
	})
})
