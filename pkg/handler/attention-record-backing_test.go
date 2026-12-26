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

var _ = Describe("Record backing middleware", func() {
	const sessionID = "0f35dc14-ec67-43ec-bdab-658a85c9cd08"
	const questionID = sessionID + ":closer:1798276394.128395"

	var (
		ctx     context.Context
		db      libkv.DB
		store   pkg.AttentionStore
		records *mocks.SessionRecordStore
		router  *mux.Router
		record  pkg.SessionRecord
	)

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
		record = pkg.SessionRecord{
			SessionID: sessionID,
			Owner:     "operator",
			Role:      pkg.WorkerSessionRecordRole,
			Question: &pkg.SessionRecordQuestion{
				ID:      questionID,
				Kind:    pkg.CloserSessionRecordQuestionKind,
				Text:    "you run: reply here",
				Channel: pkg.PaneSessionRecordQuestionChannel,
				Options: []string{"done", "not now"},
			},
		}
		records = &mocks.SessionRecordStore{}
		records.ListStub = func(context.Context) (pkg.SessionRecords, error) {
			return pkg.SessionRecords{record}, nil
		}
		router = mux.NewRouter()
		router.Use(handler.NewRecordBackingMiddleware(store, records))
		router.Path("/api/1.0/attention/{itemID}/answer").
			Methods(http.MethodPost).
			Handler(handler.NewAttentionAnswerHandler(store))
		router.Path("/api/1.0/attention/{itemID}/hide").
			Methods(http.MethodPost).
			Handler(handler.NewAttentionHideHandler(store))
		router.Path("/api/1.0/attention/{itemID}/seen").
			Methods(http.MethodPost).
			Handler(handler.NewAttentionSeenHandler(store))
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	post := func(id, action, body string) int {
		req := httptest.NewRequest(
			http.MethodPost, "/api/1.0/attention/"+id+"/"+action, strings.NewReader(body),
		)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp.Code
	}
	openItems := func() pkg.Items {
		items, err := store.Read(ctx)
		Expect(err).To(BeNil())
		return items
	}
	const doneAnswer = `{"answered_by":"attention-board","answer":{"kind":"option","value":"done"}}`

	It("creates the item on a hide and joins it to the question", func() {
		Expect(post(questionID, "hide", "")).To(Equal(http.StatusOK))
		items := openItems()
		Expect(items).To(HaveLen(1))
		Expect(items[0].HiddenAt).NotTo(BeNil())
		Expect(items[0].QuestionID).To(Equal(questionID))
		Expect(items[0].Target.IsOperator()).To(BeTrue())
		Expect(pkg.SessionIDOf(items[0])).To(Equal(sessionID))
	})

	It("reuses the item on a second hide", func() {
		Expect(post(questionID, "hide", "")).To(Equal(http.StatusOK))
		Expect(post(questionID, "hide", "")).To(Equal(http.StatusOK))
		Expect(openItems()).To(HaveLen(1))
	})

	It("creates the item on an answer and records it", func() {
		Expect(post(questionID, "answer", doneAnswer)).To(Equal(http.StatusOK))
		history, err := store.History(ctx, 10, 0)
		Expect(err).To(BeNil())
		Expect(history).To(HaveLen(1))
		Expect(history[0].AnsweredAt).NotTo(BeNil())
		Expect(history[0].Answer.Value).To(Equal("done"))
		Expect(history[0].ProvenanceClass).To(Equal(pkg.HookProvenanceClass))
	})

	It("refuses a second answer instead of creating a second item", func() {
		Expect(post(questionID, "answer", doneAnswer)).To(Equal(http.StatusOK))
		Expect(post(questionID, "answer", doneAnswer)).To(Equal(http.StatusConflict))
	})

	It("refuses a stale page's answer after the first one was delivered", func() {
		Expect(post(questionID, "answer", doneAnswer)).To(Equal(http.StatusOK))
		history, err := store.History(ctx, 10, 0)
		Expect(err).To(BeNil())
		Expect(history).To(HaveLen(1))
		_, err = store.SettleAnswer(ctx, history[0].ItemID)
		Expect(err).To(BeNil())
		Expect(post(questionID, "answer", doneAnswer)).To(Equal(http.StatusConflict))
		history, err = store.History(ctx, 10, 0)
		Expect(err).To(BeNil())
		Expect(history).To(HaveLen(1))
	})

	It("creates nothing when the page reports the card as seen", func() {
		Expect(post(questionID, "seen", "")).To(Equal(http.StatusNotFound))
		Expect(openItems()).To(BeEmpty())
	})

	It("creates nothing for an unknown question", func() {
		Expect(post("no-such-question", "hide", "")).To(Equal(http.StatusNotFound))
		Expect(openItems()).To(BeEmpty())
	})

	It("creates nothing for a question routed to a manager", func() {
		record.Owner = "goal:Some Goal"
		Expect(post(questionID, "hide", "")).To(Equal(http.StatusNotFound))
		Expect(openItems()).To(BeEmpty())
	})

	It("hides a permission question but creates no item for a verdict on it", func() {
		record.Question.Kind = pkg.PermissionSessionRecordQuestionKind
		record.Question.Options = nil
		Expect(post(questionID, "answer", `{"answered_by":"attention-board","decision":"allow"}`)).
			To(Equal(http.StatusNotFound))
		Expect(openItems()).To(BeEmpty())
		Expect(post(questionID, "hide", "")).To(Equal(http.StatusOK))
		Expect(openItems()).To(HaveLen(1))
	})
})
