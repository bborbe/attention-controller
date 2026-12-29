// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

var _ = Describe("Record backing middleware on an ended question", func() {
	const sessionID = "44444444-4444-4444-8444-444444444444"
	const questionID = "q-cancelled-record-backing"

	var (
		ctx     context.Context
		db      libkv.DB
		store   pkg.AttentionStore
		records *mocks.SessionRecordStore
		router  *mux.Router
		record  pkg.SessionRecord
	)

	parse := func(s string) libtime.DateTime {
		t, err := time.Parse(time.RFC3339, s)
		Expect(err).NotTo(HaveOccurred())
		return libtime.DateTime(t)
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)

		root := GinkgoT().TempDir()
		projectDir := filepath.Join(root, "project")
		Expect(os.MkdirAll(projectDir, 0o750)).To(Succeed())
		data, err := os.ReadFile(
			filepath.Join("..", "testdata", "question-transcript", "rig-esc.jsonl"),
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(
			filepath.Join(projectDir, sessionID+".jsonl"), data, 0o600,
		)).To(Succeed())
		checker := pkg.NewQuestionTranscriptChecker(pkg.NewTranscriptReader(root), liveness)

		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithQuestionEndedChecker(checker),
		)
		opened := parse("2026-11-03T14:10:01Z")
		record = pkg.SessionRecord{
			SessionID: sessionID,
			Owner:     "operator",
			Role:      pkg.WorkerSessionRecordRole,
			Question: &pkg.SessionRecordQuestion{
				ID:       questionID,
				Kind:     pkg.ChoiceSessionRecordQuestionKind,
				Text:     "Pick a color?",
				Channel:  pkg.PaneSessionRecordQuestionChannel,
				Options:  []string{"Red", "Green"},
				OpenedAt: &opened,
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
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	const redAnswer = `{"answered_by":"attention-board","answer":{"kind":"option","value":"Red"}}`

	postAnswer := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+questionID+"/answer",
			strings.NewReader(redAnswer),
		)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}

	// failureOf reads the error envelope's code and details.reason.
	failureOf := func(resp *httptest.ResponseRecorder) (string, string) {
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Reason string `json:"reason"`
				} `json:"details"`
			} `json:"error"`
		}
		Expect(json.Unmarshal(resp.Body.Bytes(), &envelope)).To(Succeed(), resp.Body.String())
		return envelope.Error.Code, envelope.Error.Details.Reason
	}

	historyForQuestion := func() pkg.Items {
		items, err := store.History(ctx, 50, 0)
		Expect(err).To(BeNil())
		out := pkg.Items{}
		for _, item := range items {
			if item.QuestionID == questionID || string(item.DedupKey) == questionID {
				out = append(out, item)
			}
		}
		return out
	}

	It("writes one failed record for repeated clicks on a cancelled question with no item", func() {
		for i := 0; i < 11; i++ {
			resp := postAnswer()
			Expect(resp.Code).To(Equal(http.StatusConflict))
			code, reason := failureOf(resp)
			Expect(code).To(Equal(pkg.ErrorCodeQuestionEnded))
			Expect(reason).To(Equal(pkg.QuestionCancelledCloseReason.String()),
				"the response carries the reason the question is over")
		}

		history := historyForQuestion()
		Expect(history).To(HaveLen(1),
			"repeated clicks must not write one failed record per click")
		Expect(history[0].State).To(Equal(pkg.ClosedState))
		Expect(history[0].AnswerDelivery).To(Equal(pkg.FailedClosedAnswerDelivery))
		Expect(history[0].CloseReason).To(Equal(pkg.QuestionCancelledCloseReason))
	})

	It("reuses an item the reconciler already closed instead of writing a new one", func() {
		opened := parse("2026-11-03T14:10:01Z")
		created, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			DedupKey:        pkg.DedupKey(questionID),
			InterruptClass:  pkg.InterruptClass("pick"),
			Payload:         pkg.Payload("Pick a color?"),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			QuestionID:      questionID,
			AskTool:         pkg.AskUserQuestionTool,
			AskedAt:         &opened,
			OperatorOnly:    true,
		})
		Expect(err).To(BeNil())
		_, err = store.CloseWithReason(ctx, created.ItemID, pkg.QuestionCancelledCloseReason)
		Expect(err).To(BeNil())

		for i := 0; i < 11; i++ {
			resp := postAnswer()
			Expect(resp.Code).To(Equal(http.StatusConflict))
			code, reason := failureOf(resp)
			Expect(code).To(Equal(pkg.ErrorCodeQuestionEnded))
			Expect(reason).To(Equal(pkg.QuestionCancelledCloseReason.String()))
		}

		history := historyForQuestion()
		Expect(history).To(HaveLen(1),
			"a question whose item already closed must not mint a new item per click")
		Expect(history[0].ItemID).To(Equal(created.ItemID))
	})
})
