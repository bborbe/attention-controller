// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

// The close route's optional `reason`: the wrapper's exited-worker close names
// `worker_exited`, and the route routes a reason-bearing body through
// CloseWithReason. An empty body keeps today's Close, so an old wrapper still
// fails safely with 409 on a tier-manager held permission card.
var _ = Describe("worker_exited close route", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var liveness *mocks.SessionLivenessChecker
	var now libtime.DateTime
	var httpHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })

		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())

		liveness = &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(false)

		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
			managerTierStoreOptions()...,
		)
		httpHandler = handler.NewAttentionCloseHandler(store)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	pushPermission := func(dedupKey string) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	pushMessage := func(dedupKey string) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "open the PR?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	holdForManager := func(item *pkg.Item) {
		_, err := store.RecordAttempt(ctx, item.ItemID, "tier-manager", pkg.HeldOutcome, "")
		Expect(err).To(BeNil())
	}

	advancePastGrace := func() {
		now = libtime.DateTime(now.Time().Add(pkg.ManagerTierAnswerGrace + time.Second))
	}

	postClose := func(itemID pkg.ItemID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/close",
			strings.NewReader(body),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		resp := httptest.NewRecorder()
		httpHandler.ServeHTTP(resp, req)
		return resp
	}

	It("closes a tier-manager held permission card with reason worker_exited", func() {
		item := pushPermission("route-worker-exited-close")
		holdForManager(item)
		advancePastGrace()

		resp := postClose(item.ItemID, `{"reason":"worker_exited"}`)
		Expect(resp.Code).To(Equal(http.StatusOK))

		var closed pkg.Item
		Expect(json.NewDecoder(resp.Body).Decode(&closed)).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.CloseReason("worker_exited")))
	})

	// Old wrapper + new store: the empty body still carries no reason, so the
	// tier-manager guard refuses it 409 and the card stays open — no crash.
	It("refuses an empty-body close of a tier-manager permission card with 409", func() {
		item := pushPermission("route-worker-exited-empty-body")
		holdForManager(item)
		advancePastGrace()

		resp := postClose(item.ItemID, "")
		Expect(resp.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("refuses an unknown reason with 409 and leaves the card open", func() {
		item := pushPermission("route-worker-exited-unknown-reason")
		holdForManager(item)
		advancePastGrace()

		resp := postClose(item.ItemID, `{"reason":"not_a_reason"}`)
		Expect(resp.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	// The route accepts only the fixed wrapper reason: another legal CloseReason
	// must not become an HTTP bypass of the manager-tier or liveness guards.
	It("refuses another legal close reason such as question_closed", func() {
		item := pushPermission("route-worker-exited-other-legal-reason")
		holdForManager(item)
		advancePastGrace()

		resp := postClose(item.ItemID, `{"reason":"question_closed"}`)
		Expect(resp.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("refuses worker_exited while the declared session reads live", func() {
		item := pushPermission("route-worker-exited-live")
		holdForManager(item)
		liveness.IsLiveReturns(true)
		advancePastGrace()

		resp := postClose(item.ItemID, `{"reason":"worker_exited"}`)
		Expect(resp.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("keeps a decision card out of reach of worker_exited", func() {
		item := pushMessage("route-worker-exited-decision")
		advancePastGrace()

		resp := postClose(item.ItemID, `{"reason":"worker_exited"}`)
		Expect(resp.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})
})
