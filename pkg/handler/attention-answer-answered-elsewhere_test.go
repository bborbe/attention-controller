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
	libhttp "github.com/bborbe/http"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

var _ = Describe("AttentionAnswerHandler on a duplicate question card", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var httpHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		httpHandler = handler.NewAttentionAnswerHandler(store)
	})

	pushCard := func(dedupKey string, producerKind pkg.ProducerKind) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    producerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     "session:session-a",
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  pkg.PickInterruptClass,
			Risk:            pkg.DecisionRisk,
			Payload:         "Pick a color?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
			QuestionID:      "tu-1",
			Options:         pkg.AnswerOptions{{Label: "Red"}, {Label: "Green"}},
		})
		Expect(err).To(BeNil())
		return item
	}

	postAnswer := func(itemID pkg.ItemID, value string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/answer",
			strings.NewReader(
				`{"answered_by":"attention-board","answer":{"kind":"option","value":"`+value+`"}}`,
			),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		httpHandler.ServeHTTP(rec, req)
		return rec
	}

	It("returns QUESTION_ANSWERED_ELSEWHERE naming the answer that is used", func() {
		hook := pushCard("hook-question", pkg.SessionProducerKind)
		Expect(postAnswer(hook.ItemID, "Green").Code).To(Equal(http.StatusOK))
		park := pushCard("park:11111111", pkg.CronProducerKind)

		rec := postAnswer(park.ItemID, "Red")

		Expect(rec.Code).To(Equal(http.StatusConflict))
		var errorResponse libhttp.ErrorResponse
		Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
		Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeQuestionAnsweredElsewhere))
		Expect(errorResponse.Error.Details["reason"]).To(Equal("duplicate_of_delivered"))
		Expect(errorResponse.Error.Details["close_reason"]).To(Equal("duplicate_of_delivered"))
		Expect(errorResponse.Error.Details["answer"]).To(Equal("Green"))

		closed, err := store.Get(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		Expect(closed.AnsweredAt).NotTo(BeNil())

		twin, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(twin.State).To(Equal(pkg.OpenState))
		Expect(twin.AnsweredAt).NotTo(BeNil())
	})
})
