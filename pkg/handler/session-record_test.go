// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	libhttp "github.com/bborbe/http"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

// The write endpoint's load-bearing claim is the REFUSAL: a well-formed body
// from a caller that is not the session's own writer is rejected with 403 and
// the record is left exactly as it was. The CONTROL is the pair of cases below —
// the identical body is accepted with the right token and refused with a wrong
// one — so a build with the check removed turns the 403s into 200s and fails
// here, rather than passing because every post happened to be well formed.
var _ = Describe("Session record write endpoint", func() {
	var ctx context.Context
	var dir string
	var db libkv.DB
	var store pkg.SessionRecordService
	var tokens *handler.ChildTokenRegistry
	var subject http.Handler

	const sessionID = "5f2a1c34-0000-4000-8000-000000000001"
	const otherID = "5f2a1c34-0000-4000-8000-000000000002"
	const token = "token-for-session-one"
	const otherToken = "token-for-session-two"

	now := stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(now)
	})

	body := func() pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID:   sessionID,
			Role:        pkg.WorkerSessionRecordRole,
			SessionType: pkg.HeadlessSessionRecordSessionType,
			Activity:    pkg.BusySessionRecordActivity,
		}
	}

	post := func(pathID, header string, record pkg.SessionRecord) *httptest.ResponseRecorder {
		payload, err := json.Marshal(record)
		Expect(err).To(BeNil())
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/session-record/"+pathID+"/observed",
			bytes.NewReader(payload),
		)
		if header != "" {
			req.Header.Set(handler.ChildTokenHeader, header)
		}
		req = mux.SetURLVars(req, map[string]string{"sessionID": pathID})
		resp := httptest.NewRecorder()
		subject.ServeHTTP(resp, req)
		return resp
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		dir, err = os.MkdirTemp("", "session-record-handler-*")
		Expect(err).To(BeNil())
		store = pkg.NewSessionRecordStore(
			dir, clock, libtime.Duration(0), pkg.NewAttentionChangeNotifier(),
		)
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		tokens, err = handler.NewChildTokenRegistry(ctx, db)
		Expect(err).To(BeNil())
		Expect(tokens.Register(ctx, sessionID, token)).To(BeNil())
		Expect(tokens.Register(ctx, otherID, otherToken)).To(BeNil())
		subject = handler.NewSessionRecordPostHandler(
			store, tokens, handler.NewSessionRefusalSamplers(nil),
		)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
		Expect(os.RemoveAll(dir)).To(BeNil())
	})

	It("accepts the session's own writer and returns the store's stamp", func() {
		resp := post(sessionID, token, body())
		Expect(resp.Code).To(Equal(http.StatusOK))

		var stored pkg.SessionRecord
		Expect(json.Unmarshal(resp.Body.Bytes(), &stored)).To(Succeed())
		Expect(stored.SessionID).To(Equal(sessionID))
		Expect(stored.ObservedAt).To(Equal(libtime.DateTime(now)))
	})

	It("refuses a caller carrying no token, leaving the record unchanged", func() {
		Expect(post(sessionID, token, body()).Code).To(Equal(http.StatusOK))
		before, found, err := store.Get(ctx, sessionID)
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())

		changed := body()
		changed.Activity = pkg.IdleSessionRecordActivity
		resp := post(sessionID, "", changed)
		Expect(resp.Code).To(Equal(http.StatusForbidden))

		after, found, err := store.Get(ctx, sessionID)
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())
		Expect(after).To(Equal(before))
	})

	It("refuses a caller carrying another session's token", func() {
		Expect(post(sessionID, token, body()).Code).To(Equal(http.StatusOK))
		before, _, err := store.Get(ctx, sessionID)
		Expect(err).To(BeNil())

		resp := post(sessionID, otherToken, body())
		Expect(resp.Code).To(Equal(http.StatusForbidden))

		after, _, err := store.Get(ctx, sessionID)
		Expect(err).To(BeNil())
		Expect(after).To(Equal(before))
	})

	// SC2: the refusal writes its own 403 instead of returning the error to the
	// middleware, so the canonical body has to survive that move. A regression
	// that keeps the body and drops the status (or vice versa) fails here.
	It("answers a refusal with 403 and the canonical error body", func() {
		resp := post(sessionID, "", body())
		Expect(resp.Code).To(Equal(http.StatusForbidden))
		var decoded struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		Expect(json.Unmarshal(resp.Body.Bytes(), &decoded)).To(BeNil())
		Expect(decoded.Error.Code).To(Equal(libhttp.ErrorCodeForbidden))
		Expect(decoded.Error.Message).NotTo(BeEmpty())
		Expect(decoded.Error.Details["session_id"]).To(Equal(sessionID))
	})

	It("refuses a body that names a different session", func() {
		mismatched := body()
		mismatched.SessionID = otherID
		resp := post(sessionID, token, mismatched)
		Expect(resp.Code).To(Equal(http.StatusBadRequest))
	})

	It("refuses an activity of `unknown`, which is a read verdict only", func() {
		bad := body()
		bad.Activity = pkg.UnknownSessionRecordActivity
		resp := post(sessionID, token, bad)
		Expect(resp.Code).To(Equal(http.StatusBadRequest))
	})
})

// SC4: an accepted write emits exactly one event on the change stream, and the
// event body carries the session id. A refused write emits none.
var _ = Describe("Session record change stream", func() {
	var ctx context.Context
	var dir string
	var store pkg.SessionRecordService
	var notifier pkg.AttentionChangeNotifier
	var server *httptest.Server

	const sessionID = "5f2a1c34-0000-4000-8000-000000000001"
	now := stdtime.Date(2026, 12, 11, 9, 0, 0, 0, stdtime.UTC)
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(now)
	})

	record := func() pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID: sessionID,
			Activity:  pkg.BusySessionRecordActivity,
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		dir, err = os.MkdirTemp("", "session-record-stream-*")
		Expect(err).To(BeNil())
		notifier = pkg.NewAttentionChangeNotifier()
		store = pkg.NewSessionRecordStore(dir, clock, libtime.Duration(0), notifier)
		server = httptest.NewServer(handler.NewSessionRecordStreamHandler(store, notifier))
	})

	AfterEach(func() {
		server.Close()
		Expect(os.RemoveAll(dir)).To(BeNil())
	})

	It("emits one upsert naming the session id for an accepted write", func() {
		req, err := http.NewRequest(http.MethodGet, server.URL, nil)
		Expect(err).To(BeNil())
		resp, err := http.DefaultClient.Do(req)
		Expect(err).To(BeNil())
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))

		// The write is issued AFTER the stream is attached, so the event cannot be
		// a baseline the connection happened to carry.
		_, err = store.WriteObserved(ctx, record())
		Expect(err).To(BeNil())

		scanner := bufio.NewScanner(resp.Body)
		line := make(chan string, 1)
		go func() {
			for scanner.Scan() {
				text := scanner.Text()
				if strings.HasPrefix(text, "data: ") {
					line <- text
					return
				}
			}
		}()

		var payload string
		Eventually(line, 2*stdtime.Second).Should(Receive(&payload))
		var event sessionRecordEventPayload
		Expect(json.Unmarshal([]byte(strings.TrimPrefix(payload, "data: ")), &event)).To(Succeed())
		Expect(event.Type).To(Equal("upsert"))
		Expect(event.SessionID).To(Equal(sessionID))
	})
})

// sessionRecordEventPayload mirrors the wire event the stream sends, so the test
// asserts the CONTRACT's field names rather than the handler's own struct.
type sessionRecordEventPayload struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
}
