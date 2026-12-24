// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

// This file is the SC2 reproduction: an approve-run card the operator answered,
// whose command the helper already ran, must not be carried into the session a
// second time after a delivery-arm restart.
//
// ⚠️ It drives the REAL helper against a REAL store, then a FRESH delivery arm —
// the shape of a controller restart, which drops the in-process pending marker.
// Before the fix the helper left no delivery record, so the arm saw only its own
// failed pane attempts, reopened the card past AttentionDeliveryBound, and the
// operator's next click was typed into the session as a fresh "run it" for a
// command that had already run (measured 2026-12-04 on card 2eda8418). The fix
// records the consumption as a `delivered` attempt, which makes the card
// undeliverable here and unreopenable in the controller.

import (
	"bytes"
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// realStoreClient adapts the in-process store to the helper's storeClient, so
// the reproduction exercises the real Push/Get/RecordAttempt semantics instead
// of a fake that could agree with a broken helper.
type realStoreClient struct{ store pkg.AttentionStore }

func (a realStoreClient) Post(ctx context.Context, req pkg.PushRequest) (pkg.Item, error) {
	item, err := a.store.Push(ctx, req)
	if err != nil {
		return pkg.Item{}, err
	}
	return *item, nil
}

func (a realStoreClient) Get(ctx context.Context, itemID pkg.ItemID) (*pkg.Item, error) {
	return a.store.Get(ctx, itemID)
}

// List reads the store's board items, answered ones included.
func (a realStoreClient) List(ctx context.Context) ([]pkg.Item, error) {
	items, err := a.store.ReadBoard(ctx)
	if err != nil {
		return nil, err
	}
	return []pkg.Item(items), nil
}

// Delivery reads the card's derived delivery report.
func (a realStoreClient) Delivery(
	ctx context.Context,
	itemID pkg.ItemID,
) (*pkg.DeliveryReport, error) {
	return a.store.Delivery(ctx, itemID)
}

func (a realStoreClient) RecordAttempt(
	ctx context.Context,
	itemID pkg.ItemID,
	carrier string,
	outcome pkg.DeliveryOutcome,
	reason string,
	targetSession string,
	executedBy string,
	expectedAnsweredAt *libtime.DateTime,
) error {
	_, err := a.store.RecordAttemptForAnswerWithExecutor(
		ctx, itemID, carrier, outcome, reason, targetSession, executedBy, expectedAnsweredAt,
	)
	return err
}

// recordingCarrier counts how many times the delivery arm would type an answer.
type recordingCarrier struct{ deliveries int }

func (c *recordingCarrier) TypeIntoPane(
	context.Context,
	*pkg.PaneDelivery,
	string,
	bool,
) (pkg.DeliveryVerdict, string) {
	c.deliveries++
	return pkg.DeliveryOK, "typed"
}

// nopHeadless is a HeadlessAnswerDeliverer that never carries anything; the
// reproduction uses a message card, so the headless arm is never reached.
type nopHeadless struct{}

func (nopHeadless) DeliverHeadless(context.Context, pkg.Item) pkg.HeadlessDeliveryResult {
	return pkg.HeadlessDeliveryResult{}
}

func (nopHeadless) CanResume(context.Context, string) pkg.ResumeCheck {
	return pkg.ResumeCheck{Reason: "no session-ledger record for this session"}
}

var _ = Describe("an answered approve-run card is not delivered twice", func() {
	It("records the answer as consumed, so a fresh delivery cycle does not carry it again", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = db.Close() })

		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store := pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)

		dir := GinkgoT().TempDir()
		cmd := "echo hi"
		session := "session-1"

		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(session),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:" + session),
			DedupKey:        pkg.DedupKey("command-approval:redelivery-test"),
			InterruptClass:  "approve",
			Risk:            pkg.ElevatedRisk,
			Payload:         pkg.Payload(renderPayload(cmd, dir, "")),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: approveLabel, Recommended: true},
				{Label: declineLabel},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		automation := false
		_, err = store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: approveLabel},
			nil,
			&pkg.AnsweredClient{
				UserAgent:  "board",
				RemoteAddr: "127.0.0.1",
				Automation: &automation,
			},
		)
		Expect(err).NotTo(HaveOccurred())

		// The helper runs the approved command, exactly as the asking session
		// would, and records the answer as consumed.
		runner := &fakeRunner{}
		opts := options{
			Resume:    item.ItemID.String(),
			Cwd:       dir,
			Wait:      0,
			Interval:  minInterval,
			SessionID: session,
			StateDir:  dir,
			Stdout:    &bytes.Buffer{},
			Stderr:    &bytes.Buffer{},
			Store:     realStoreClient{store: store},
			Runner:    runner,
			Clock:     &fakeClock{now: time.Now()},
		}
		Expect(run(ctx, opts)).To(Equal(0))
		Expect(runner.calls).To(Equal([]string{cmd}))

		// A FRESH delivery arm past the bound — the exact shape that reopened the
		// card in the incident — must neither re-deliver nor reopen it.
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(settled.AnsweredAt).NotTo(BeNil())
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.DateTime(
			settled.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
		))

		carrier := &recordingCarrier{}
		job := pkg.NewAttentionWatcherJob(
			store, carrier, nopHeadless{}, time.Hour, clock,
		)
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		Expect(carrier.deliveries).To(Equal(0),
			"the answer was already consumed by the helper; a restart past the bound must not re-deliver it")

		after, err := store.Get(ctx, item.ItemID)
		Expect(err).NotTo(HaveOccurred())
		Expect(after.AnswerDelivery).NotTo(Equal(pkg.FailedReturnedAnswerDelivery),
			"the card must not be reopened")
		Expect(after.State).To(Equal(pkg.AnsweredState),
			"a delivered card past the bound is settled, not reopened")
	})
})
