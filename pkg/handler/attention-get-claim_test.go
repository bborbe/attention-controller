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

// The single-item read carries the live claim's `invocation_id`, because the
// board is not the only arm that answers a permission card. An arm reading the
// item alone could not name the invocation it was settling, so it posted its
// own session as `resolved_by` and the claim guard refused it 409 — measured
// 2026-12-06 on 102 of 110 woken tier-manager gates, every one of which then
// closed unanswered and read as a DENY to the worker.
var _ = Describe("AttentionGetHandler claim fields", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var claims pkg.ClaimStore
	var getHandler http.Handler
	var claimHandler http.Handler
	var answerHandler http.Handler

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
			managerTierStoreOptions()...,
		)
		claims = pkg.NewClaimStore(db, libtime.NewCurrentDateTime())
		getHandler = handler.NewAttentionGetHandler(store, claims)
		claimHandler = handler.NewAttentionClaimHandler(claims)
		answerHandler = handler.NewAttentionAnswerHandler(store)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	pushItem := func(mechanism pkg.AnswerMechanism) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "gate-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: mechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	read := func(itemID pkg.ItemID) map[string]any {
		req := httptest.NewRequest(
			http.MethodGet,
			"/api/1.0/attention/"+itemID.String(),
			nil,
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		getHandler.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))

		var body map[string]any
		Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(BeNil())
		return body
	}

	It("exposes the live claim so a non-board arm can name the invocation", func() {
		item := pushItem(pkg.PermissionAnswerMechanism)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/claim",
			strings.NewReader(`{"invocation_id":"abc123","producer_id":"session-a"}`),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		claimHandler.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))

		body := read(item.ItemID)
		Expect(body["can_release"]).To(BeTrue())
		Expect(body["invocation_id"]).To(Equal("abc123"))
	})

	It("reports no claim on a permission card no hook is waiting on", func() {
		item := pushItem(pkg.PermissionAnswerMechanism)

		body := read(item.ItemID)
		Expect(body["can_release"]).To(BeFalse())
		Expect(body["invocation_id"]).To(BeEmpty())
	})

	It("reports no claim on a message card", func() {
		item := pushItem(pkg.MessageAnswerMechanism)

		body := read(item.ItemID)
		Expect(body["can_release"]).To(BeFalse())
		Expect(body["invocation_id"]).To(BeEmpty())
	})

	// The point of exposing the field: the id the read hands back is the id the
	// answer route accepts. This is the path that was 409-ing, exercised with the
	// manager arm that hit it.
	It("accepts an answer that names the invocation the read returned", func() {
		item := pushItem(pkg.PermissionAnswerMechanism)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/claim",
			strings.NewReader(`{"invocation_id":"abc123","producer_id":"session-a"}`),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		claimHandler.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))

		invocationID, _ := read(item.ItemID)["invocation_id"].(string)
		Expect(invocationID).To(Equal("abc123"))

		body := `{"answered_by":"manager","invocation_id":"` + invocationID +
			`","decision":"allow"}`
		req = httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(body),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec = httptest.NewRecorder()
		answerHandler.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Decision).To(Equal(pkg.AllowDecision))
		// The hook releases only on an exact match, so this is the value that
		// decides whether the worker unblocks.
		Expect(got.ResolvedBy).To(Equal(pkg.InvocationResolverPrefix + "abc123"))
	})

	// The guard the change must not weaken: a caller that posts its OWN session
	// as the resolver is still refused while a claim holds the card.
	It("still refuses an answer whose resolver is the answering session", func() {
		item := pushItem(pkg.PermissionAnswerMechanism)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/claim",
			strings.NewReader(`{"invocation_id":"abc123","producer_id":"session-a"}`),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		claimHandler.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))

		body := `{"answered_by":"manager","resolved_by":"manager-session","decision":"allow"}`
		req = httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(body),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec = httptest.NewRecorder()
		answerHandler.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusConflict))
	})
})
