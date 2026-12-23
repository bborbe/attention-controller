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

type handlerEndedChecker struct {
	reason pkg.CloseReason
	ended  bool
}

func (c handlerEndedChecker) QuestionEnded(_ context.Context, _ pkg.Item) (pkg.CloseReason, bool) {
	return c.reason, c.ended
}

var _ = Describe("AttentionAnswerHandler on an already-ended question", func() {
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
			pkg.WithQuestionEndedChecker(handlerEndedChecker{
				reason: pkg.QuestionTimedOutCloseReason,
				ended:  true,
			}),
		)
		httpHandler = handler.NewAttentionAnswerHandler(store)
	})

	It("returns QUESTION_ENDED with the reason and closes the card failed_closed", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        "question-1",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "Pick a color?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
			QuestionID:      "tu-1",
			Options:         pkg.AnswerOptions{{Label: "Red"}, {Label: "Green"}},
		})
		Expect(err).To(BeNil())

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(
				`{"answered_by":"attention-board","answer":{"kind":"option","value":"Red"}}`,
			),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		httpHandler.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusConflict))
		var errorResponse libhttp.ErrorResponse
		Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
		Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeQuestionEnded))
		Expect(errorResponse.Error.Details["reason"]).To(Equal("question_timed_out"))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.ClosedState))
		Expect(got.AnswerDelivery).To(Equal(pkg.FailedClosedAnswerDelivery))
		Expect(got.CloseReason).To(Equal(pkg.QuestionTimedOutCloseReason))
	})
})
