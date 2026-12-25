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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

var _ = Describe("Attention history answered_at filter over HTTP", func() {
	var (
		ctx            context.Context
		db             libkv.DB
		store          pkg.AttentionStore
		historyHandler http.Handler
		now            time.Time
	)

	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = db.Close() })
		now = base
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
				return libtime.DateTime(now)
			}),
			libtime.Duration(15*60*1e9),
		)
		historyHandler = handler.NewAttentionHistoryHandler(store)
	})

	pushAt := func(created time.Time, dedup string) pkg.Item {
		now = created
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        pkg.DedupKey(dedup),
			InterruptClass:  "pick",
			Payload:         "Pick one",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "allow"}},
		})
		Expect(err).To(BeNil())
		return *item
	}

	answerAt := func(answered time.Time, itemID pkg.ItemID) {
		now = answered
		_, err := store.Answer(
			ctx, itemID, "attention-board", "",
			pkg.AllowDecision,
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "allow"}, nil, nil,
		)
		Expect(err).To(BeNil())
	}

	get := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention/history"+query, nil)
		rec := httptest.NewRecorder()
		historyHandler.ServeHTTP(rec, req)
		return rec
	}

	idsOf := func(rec *httptest.ResponseRecorder) []string {
		var items []pkg.Item
		Expect(json.Unmarshal(rec.Body.Bytes(), &items)).To(BeNil())
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.ItemID.String())
		}
		return ids
	}

	It("returns the inclusive window and excludes one second outside and unanswered cards", func() {
		before := pushAt(base.Add(-2*time.Hour), "before")
		answerAt(base.Add(-time.Second), before.ItemID)
		atFrom := pushAt(base.Add(-3*time.Hour), "at-from")
		answerAt(base, atFrom.ItemID)
		atTo := pushAt(base.Add(-2*time.Hour), "at-to")
		answerAt(base.Add(time.Hour), atTo.ItemID)
		after := pushAt(base.Add(-2*time.Hour), "after")
		answerAt(base.Add(time.Hour+time.Second), after.ItemID)
		unanswered := pushAt(base.Add(-2*time.Hour), "unanswered")

		window := "?answered_at_from=2026-12-01T12:00:00Z&answered_at_to=2026-12-01T13:00:00Z"
		rec := get(window)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(idsOf(rec)).To(ConsistOf(atFrom.ItemID.String(), atTo.ItemID.String()))

		// No time parameter: the same unfiltered page as before, all five rows.
		all := get("")
		Expect(all.Code).To(Equal(http.StatusOK))
		Expect(idsOf(all)).To(HaveLen(5))
		Expect(idsOf(all)).To(ContainElement(unanswered.ItemID.String()))

		// Paging applies to the filtered walk too, newest answered first.
		firstPage := get(window + "&limit=1")
		Expect(firstPage.Code).To(Equal(http.StatusOK))
		Expect(idsOf(firstPage)).To(Equal([]string{atTo.ItemID.String()}))
		secondPage := get(window + "&limit=1&offset=1")
		Expect(secondPage.Code).To(Equal(http.StatusOK))
		Expect(idsOf(secondPage)).To(Equal([]string{atFrom.ItemID.String()}))
	})

	It("rejects an invalid answered_at bound with 400", func() {
		Expect(get("?answered_at_from=not-a-time").Code).To(Equal(http.StatusBadRequest))
		Expect(get("?answered_at_to=2026-13-99").Code).To(Equal(http.StatusBadRequest))
	})

	It("clamps limit on a filtered request and passes both bounds to the store", func() {
		fake := &mocks.AttentionStore{}
		fake.HistoryJSONReturns([]byte("[]"), nil)
		h := handler.NewAttentionHistoryHandler(fake)
		req := httptest.NewRequest(
			http.MethodGet,
			"/api/1.0/attention/history?limit=99999&answered_at_from=2026-12-01T12:00:00Z"+
				"&answered_at_to=2026-12-01T13:00:00Z",
			nil,
		)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(fake.HistoryJSONCallCount()).To(Equal(1))
		_, limit, offset, filters := fake.HistoryJSONArgsForCall(0)
		Expect(limit).To(Equal(10000))
		Expect(offset).To(Equal(0))
		Expect(filters).To(HaveLen(1))
		Expect(filters[0].AnsweredFrom).NotTo(BeNil())
		Expect(filters[0].AnsweredTo).NotTo(BeNil())
		Expect(filters[0].AnsweredFrom.Time().UTC().Format(time.RFC3339)).
			To(Equal("2026-12-01T12:00:00Z"))
		Expect(filters[0].AnsweredTo.Time().UTC().Format(time.RFC3339)).
			To(Equal("2026-12-01T13:00:00Z"))
	})

	It("answers 503 with Retry-After while the answered-at index is building", func() {
		fake := &mocks.AttentionStore{}
		fake.HistoryJSONReturns(nil, pkg.ErrAnsweredAtIndexBuilding)
		h := handler.NewAttentionHistoryHandler(fake)
		req := httptest.NewRequest(
			http.MethodGet,
			"/api/1.0/attention/history?answered_at_from=2026-12-01T12:00:00Z",
			strings.NewReader(""),
		)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(rec.Header().Get("Retry-After")).To(Equal("2"))
	})

	It("answers 503 with Retry-After while the history-by-producer index is building", func() {
		fake := &mocks.AttentionStore{}
		fake.HistoryJSONReturns(nil, pkg.ErrHistoryByProducerIndexBuilding)
		h := handler.NewAttentionHistoryHandler(fake)
		req := httptest.NewRequest(
			http.MethodGet,
			"/api/1.0/attention/history?producer_id=session-a",
			strings.NewReader(""),
		)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(rec.Header().Get("Retry-After")).To(Equal("2"))
	})
})
