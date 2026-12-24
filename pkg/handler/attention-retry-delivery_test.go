// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	bberrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

type retryCarrier struct {
	verdict pkg.DeliveryVerdict
	reason  string
}

func (c *retryCarrier) TypeIntoPane(
	_ context.Context,
	_ *pkg.PaneDelivery,
	_ string,
	_ bool,
) (pkg.DeliveryVerdict, string) {
	return c.verdict, c.reason
}

func (c *retryCarrier) SessionPane(
	_ context.Context,
	_ string,
) pkg.SessionPaneResult {
	return pkg.SessionPaneResult{}
}

type retryNopHeadless struct{}

func (retryNopHeadless) DeliverHeadless(
	context.Context,
	pkg.Item,
) pkg.HeadlessDeliveryResult {
	return pkg.HeadlessDeliveryResult{}
}

func (retryNopHeadless) CanResume(context.Context, string) pkg.ResumeCheck {
	return pkg.ResumeCheck{Reason: "no session-ledger record for this session"}
}

var _ = Describe("Attention retry-delivery handler", func() {
	var (
		ctx          context.Context
		clock        libtime.CurrentDateTime
		store        pkg.AttentionStore
		item         pkg.Item
		retryHandler http.Handler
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
			db, pkg.NewItemIDGenerator(), liveness, clock, libtime.Duration(15*60*1e9),
		)
		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "5537e816-a008-4c6a-896e-fb2b3a8d11ea",
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			DedupKey:        "retry-delivery-dedup",
			InterruptClass:  "pick",
			Payload:         "retry delivery spec",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "review", Recommended: true}},
		})
		Expect(err).To(BeNil())
		item = *pushed
		retryHandler = handler.NewAttentionRetryDeliveryHandler(store, nil, clock)
	})

	answer := func() pkg.Item {
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "review"}, nil, nil,
		)
		Expect(err).To(BeNil())
		return *answered
	}

	post := func(itemID pkg.ItemID) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/retry-delivery", nil)
		req = mux.SetURLVars(req, map[string]string{"itemID": string(itemID)})
		rec := httptest.NewRecorder()
		retryHandler.ServeHTTP(rec, req)
		return rec
	}

	It("resets the schedule and delivers on the next attempt (RetryDelivery)", func() {
		carrier := &retryCarrier{verdict: pkg.DeliveryRetry, reason: "composer holds text"}
		answered := answer()
		job := pkg.NewAttentionWatcherJob(store, carrier, retryNopHeadless{}, time.Hour, clock)
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		clock.SetNow(libtime.DateTime(
			answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
		))
		rec := post(item.ItemID)
		Expect(rec.Code).To(Equal(http.StatusOK))

		pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting))
		Expect(pending.NextAttemptAt.Time().After(clock.Now().Time())).To(BeFalse())

		carrier.verdict = pkg.DeliveryOK
		carrier.reason = ""
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		attempt, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(attempt.Outcome).To(Equal(pkg.DeliveredOutcome))

		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.AnsweredAt.Time().Equal(answered.AnsweredAt.Time())).To(BeTrue())
		Expect(stored.Answer).NotTo(BeNil())
		Expect(stored.Answer.Value).To(Equal("review"))
	})

	It("refuses when a delivered receipt exists", func() {
		answered := answer()
		_, err := store.RecordAttemptForAnswer(
			ctx, item.ItemID, "watcher:attention-watcher", pkg.DeliveredOutcome, "",
			"5537e816-a008-4c6a-896e-fb2b3a8d11ea", answered.AnsweredAt,
		)
		Expect(err).To(BeNil())
		rec := post(item.ItemID)
		Expect(rec.Code).To(Equal(http.StatusConflict))
	})

	It("refuses when an operator hold is active", func() {
		answered := answer()
		_, err := store.RecordAttemptForAnswer(
			ctx, item.ItemID, "menu-arm", pkg.HeldOutcome, "held for manager",
			"5537e816-a008-4c6a-896e-fb2b3a8d11ea", answered.AnsweredAt,
		)
		Expect(err).To(BeNil())
		rec := post(item.ItemID)
		Expect(rec.Code).To(Equal(http.StatusConflict))
	})

	It("refuses when the time-sensitive answer has expired", func() {
		expiry := clock.Now().Time().Add(time.Hour)
		gate, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "retry-delivery-expired-gate",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			ExpiresAt:       (*libtime.DateTime)(&expiry),
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, gate.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		clock.SetNow(libtime.DateTime(expiry.Add(time.Second)))
		_, err = store.ExpirePendingDeliveries(ctx)
		Expect(err).To(BeNil())
		rec := post(gate.ItemID)
		Expect(rec.Code).To(Equal(http.StatusConflict))
	})

	It("refuses when the deadline passed before the expiry sweep ran", func() {
		expiry := clock.Now().Time().Add(time.Hour)
		gate, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "retry-delivery-unswept-expiry",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			ExpiresAt:       (*libtime.DateTime)(&expiry),
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, gate.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		clock.SetNow(libtime.DateTime(expiry.Add(time.Second)))
		// No ExpirePendingDeliveries call: the status is still waiting, the
		// deadline is what refuses.
		rec := post(gate.ItemID)
		Expect(rec.Code).To(Equal(http.StatusConflict))
	})

	It("refuses a sent_unrecorded answer and leaves the generation unchanged", func() {
		answered := answer()
		_, err := store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())
		rec := post(item.ItemID)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.AnsweredAt.Time().Equal(answered.AnsweredAt.Time())).To(BeTrue())
	})

	It("refuses a non-recoverable blocker and leaves the schedule unchanged", func() {
		answered := answer()
		_, err := store.RecordAttemptForAnswer(
			ctx, item.ItemID, "watcher:attention-watcher", pkg.FailedOutcome,
			"target \"not-a-session\" is not a session id — no pane to deliver to",
			"5537e816-a008-4c6a-896e-fb2b3a8d11ea", answered.AnsweredAt,
		)
		Expect(err).To(BeNil())
		rec := post(item.ItemID)
		Expect(rec.Code).To(Equal(http.StatusConflict))
	})

	It("refuses an unknown item with 404", func() {
		rec := post(pkg.ItemID("does-not-exist"))
		Expect(rec.Code).To(Equal(http.StatusNotFound))
	})

	It("refuses an unanswered item with 409", func() {
		rec := post(item.ItemID)
		Expect(rec.Code).To(Equal(http.StatusConflict))
	})

	It("refuses a superseded answer generation", func() {
		fake := &mocks.AttentionStore{}
		stale := clock.Now()
		current := libtime.DateTime(stale.Time().Add(time.Minute))
		fake.GetReturns(&pkg.Item{ItemID: item.ItemID, AnsweredAt: &current}, nil)
		fake.DeliveryReturns(nil, pkg.ErrItemNotFound)
		fake.PendingDeliveryForReturns(&pkg.PendingDelivery{
			ItemID:     item.ItemID,
			Status:     pkg.PendingWaiting,
			ReasonCode: pkg.PendingReasonSessionBusy,
			AnsweredAt: &stale,
		}, nil)
		h := handler.NewAttentionRetryDeliveryHandler(fake, nil, clock)
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/retry-delivery", nil)
		req = mux.SetURLVars(req, map[string]string{"itemID": string(item.ItemID)})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(fake.SetPendingDeliveryWaitingCallCount()).To(Equal(0))
	})

	It("refuses when no pending-delivery entry exists", func() {
		fake := &mocks.AttentionStore{}
		answered := clock.Now()
		fake.GetReturns(&pkg.Item{ItemID: item.ItemID, AnsweredAt: &answered}, nil)
		fake.DeliveryReturns(nil, pkg.ErrItemNotFound)
		fake.PendingDeliveryForReturns(nil, nil)
		h := handler.NewAttentionRetryDeliveryHandler(fake, nil, clock)
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/retry-delivery", nil)
		req = mux.SetURLVars(req, map[string]string{"itemID": string(item.ItemID)})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(fake.SetPendingDeliveryWaitingCallCount()).To(Equal(0))
	})

	It("refuses a pending record that is cancelled or already delivered", func() {
		for _, status := range []pkg.PendingDeliveryStatus{
			pkg.PendingCancelled, pkg.PendingDelivered,
		} {
			fake := &mocks.AttentionStore{}
			answered := clock.Now()
			fake.GetReturns(&pkg.Item{ItemID: item.ItemID, AnsweredAt: &answered}, nil)
			fake.DeliveryReturns(nil, pkg.ErrItemNotFound)
			fake.PendingDeliveryForReturns(&pkg.PendingDelivery{
				ItemID:        item.ItemID,
				TargetSession: "5537e816-a008-4c6a-896e-fb2b3a8d11ea",
				Status:        status,
				AnsweredAt:    &answered,
			}, nil)
			h := handler.NewAttentionRetryDeliveryHandler(fake, nil, clock)
			req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/retry-delivery", nil)
			req = mux.SetURLVars(req, map[string]string{"itemID": string(item.ItemID)})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			Expect(rec.Code).To(Equal(http.StatusConflict), "status %s", status)
			Expect(fake.SetPendingDeliveryWaitingCallCount()).To(Equal(0))
		}
	})

	It("refuses a waiting entry whose durable reason is submission_uncertain", func() {
		fake := &mocks.AttentionStore{}
		answered := clock.Now()
		fake.GetReturns(&pkg.Item{ItemID: item.ItemID, AnsweredAt: &answered}, nil)
		fake.DeliveryReturns(nil, pkg.ErrItemNotFound)
		fake.PendingDeliveryForReturns(&pkg.PendingDelivery{
			ItemID:        item.ItemID,
			TargetSession: "5537e816-a008-4c6a-896e-fb2b3a8d11ea",
			Status:        pkg.PendingWaiting,
			ReasonCode:    pkg.PendingReasonSubmissionUncertain,
			AnsweredAt:    &answered,
		}, nil)
		h := handler.NewAttentionRetryDeliveryHandler(fake, nil, clock)
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/retry-delivery", nil)
		req = mux.SetURLVars(req, map[string]string{"itemID": string(item.ItemID)})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(fake.SetPendingDeliveryWaitingCallCount()).To(Equal(0))
	})

	It("retries after a re-answer despite an earlier generation's failed report", func() {
		fake := &mocks.AttentionStore{}
		oldAttempt := clock.Now()
		current := libtime.DateTime(oldAttempt.Time().Add(time.Minute))
		fake.GetReturns(&pkg.Item{ItemID: item.ItemID, AnsweredAt: &current}, nil)
		fake.DeliveryReturns(&pkg.DeliveryReport{
			ItemID:      item.ItemID,
			Status:      pkg.FailedStatus,
			Reason:      "a non-recoverable reason",
			AttemptedAt: &oldAttempt,
		}, nil)
		fake.PendingDeliveryForReturns(&pkg.PendingDelivery{
			ItemID:        item.ItemID,
			TargetSession: "5537e816-a008-4c6a-896e-fb2b3a8d11ea",
			Status:        pkg.PendingWaiting,
			ReasonCode:    pkg.PendingReasonDelivering,
			AnsweredAt:    &current,
		}, nil)
		fake.SetPendingDeliveryWaitingReturns(nil)
		h := handler.NewAttentionRetryDeliveryHandler(fake, nil, clock)
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/retry-delivery", nil)
		req = mux.SetURLVars(req, map[string]string{"itemID": string(item.ItemID)})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(fake.SetPendingDeliveryWaitingCallCount()).To(Equal(1))
	})

	It("refuses with 409 when the pending entry leaves the waiting set mid-request", func() {
		fake := &mocks.AttentionStore{}
		answered := clock.Now()
		fake.GetReturns(&pkg.Item{ItemID: item.ItemID, AnsweredAt: &answered}, nil)
		fake.DeliveryReturns(nil, pkg.ErrItemNotFound)
		fake.PendingDeliveryForReturns(&pkg.PendingDelivery{
			ItemID:        item.ItemID,
			TargetSession: "5537e816-a008-4c6a-896e-fb2b3a8d11ea",
			Status:        pkg.PendingWaiting,
			ReasonCode:    pkg.PendingReasonSessionBusy,
			AnsweredAt:    &answered,
		}, nil)
		fake.SetPendingDeliveryWaitingReturns(
			bberrors.Wrap(ctx, pkg.ErrPendingDeliveryNotWaiting, "raced"),
		)
		h := handler.NewAttentionRetryDeliveryHandler(fake, nil, clock)
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/retry-delivery", nil)
		req = mux.SetURLVars(req, map[string]string{"itemID": string(item.ItemID)})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusConflict))
	})
})
