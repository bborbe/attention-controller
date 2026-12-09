// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"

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

// Enforcement is the one place the controller stops trusting a declaration. It
// must refuse exactly the classes that have to be proven and nothing else — a
// refusal that also catches routine worker answers takes the board down for the
// callers release 2 has not moved.
var _ = Describe("answerer enforcement", func() {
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

	push := func(interruptClass pkg.InterruptClass) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "enforce-1",
			InterruptClass:  interruptClass,
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	answer := func(h http.Handler, itemID pkg.ItemID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/"+itemID.String()+"/answer",
			strings.NewReader(body))
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	It("refuses an unverified operator claim when enforcement is on", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier)
		item := push(pkg.ApproveInterruptClass)

		rec := answer(h, item.ItemID, `{"answered_by":"operator","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusForbidden))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("accepts an operator claim proved by the board token", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier)
		item := push(pkg.ApproveInterruptClass)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(`{"answered_by":"operator","decision":"allow"}`),
		)
		req.Header.Set(handler.BoardTokenHeader, "s3cret")
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusOK))
	})

	// The scope limit, pinned: a routine card answered by an unverified worker
	// arm must still settle, or enforcement becomes the outage.
	It("does not refuse a routine card answered by a non-operator arm", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier)
		item := push(pkg.AckInterruptClass)

		rec := answer(h, item.ItemID, `{"answered_by":"some-worker"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))
	})

	It("refuses nothing when enforcement is off", func() {
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, nil)
		item := push(pkg.ApproveInterruptClass)

		rec := answer(h, item.ItemID, `{"answered_by":"operator","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))
	})
})
