// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

// The history endpoint is the one counting surface, and it is paginated now, so
// the bounds are asserted at the HTTP layer rather than only in the store: what
// a caller gets for an absent, a malformed and a valid bound are three different
// answers, and only the third is a page.
var _ = Describe("Attention history over HTTP", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var pushHandler http.Handler
	var historyHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())

		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)

		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		pushHandler = handler.NewAttentionPushHandler(store)
		historyHandler = handler.NewAttentionHistoryHandler(store)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// seed pushes n items, so the ordering and paging specs have a population
	// with a known creation order.
	seed := func(n int) {
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{
				"producer_id": "session-a",
				"producer_kind": "session",
				"liveness_ref": "session:session-a",
				"dedup_key": "gate-%d",
				"interrupt_class": "pick",
				"payload": "Which surface should the answer land on?",
				"answer_mechanism": "message"
			}`, i)
			req := httptest.NewRequest(
				http.MethodPost, "/api/1.0/attention", strings.NewReader(body),
			)
			rec := httptest.NewRecorder()
			pushHandler.ServeHTTP(rec, req)
			Expect(rec.Code).To(Equal(http.StatusCreated))
		}
	}

	get := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention/history"+query, nil)
		rec := httptest.NewRecorder()
		historyHandler.ServeHTTP(rec, req)
		return rec
	}

	itemsOf := func(rec *httptest.ResponseRecorder) []pkg.Item {
		var items []pkg.Item
		Expect(json.Unmarshal(rec.Body.Bytes(), &items)).To(BeNil())
		return items
	}

	// ⚠️ The response shape is a compatibility contract, not a detail: three
	// callers in the wild unmarshal this endpoint as a bare array, and the REST
	// guide records that a pagination envelope is not yet standardized. A spec
	// that only counted items would pass on an envelope that broke all three.
	It("returns a bare JSON array, not an envelope", func() {
		seed(2)
		rec := get("")
		Expect(rec.Code).To(Equal(http.StatusOK))

		var envelope map[string]any
		Expect(json.Unmarshal(rec.Body.Bytes(), &envelope)).NotTo(BeNil(),
			"history must not be a JSON object")
		Expect(itemsOf(rec)).To(HaveLen(2))
	})

	It("returns every item when no limit is given and the store is small", func() {
		seed(3)
		rec := get("")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(itemsOf(rec)).To(HaveLen(3))
	})

	It("bounds the page to limit", func() {
		seed(3)
		rec := get("?limit=1")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(itemsOf(rec)).To(HaveLen(1))
	})

	It("narrows to the named producer_id values", func() {
		seed(2) // two items from session-a
		body := `{
			"producer_id": "session-b",
			"producer_kind": "session",
			"liveness_ref": "session:session-b",
			"dedup_key": "gate-b",
			"interrupt_class": "pick",
			"payload": "Which surface should the answer land on?",
			"answer_mechanism": "message"
		}`
		rec := httptest.NewRecorder()
		pushHandler.ServeHTTP(rec, httptest.NewRequest(
			http.MethodPost, "/api/1.0/attention", strings.NewReader(body),
		))
		Expect(rec.Code).To(Equal(http.StatusCreated))

		onlyB := itemsOf(get("?producer_id=session-b"))
		Expect(onlyB).To(HaveLen(1))
		Expect(onlyB[0].ProducerID).To(Equal(pkg.ProducerID("session-b")))

		Expect(itemsOf(get("?producer_id=session-a&producer_id=session-b"))).To(HaveLen(3))
		Expect(itemsOf(get("?producer_id="))).To(HaveLen(3))
		Expect(itemsOf(get(""))).To(HaveLen(3))

		// seed's keys are gate-0 and gate-1; session-b's is gate-b.
		Expect(itemsOf(get("?dedup_key_prefix=gate-b"))).To(HaveLen(1))
		Expect(itemsOf(get("?dedup_key_prefix=gate-"))).To(HaveLen(3))
		Expect(itemsOf(get("?dedup_key_prefix=park:"))).To(BeEmpty())
	})

	// ⚠️ The rated filter is what makes the daily ratings readout O(rated)
	// instead of O(all) — the read is O(offset) on the index, so walking every
	// page to find a few hundred rated rows is what timed it out against a
	// 150k-item store. The order below is load-bearing: the rated read runs
	// FIRST, so a cache key that omitted the filter would answer the later
	// unfiltered reads from the rated page and fail here rather than in
	// production.
	It("narrows to rated items when rated=true", func() {
		seed(3)
		all := itemsOf(get(""))
		Expect(all).To(HaveLen(3))
		_, err := store.Rate(ctx, all[0].ItemID, pkg.UpRating)
		Expect(err).To(BeNil())
		_, err = store.Rate(ctx, all[2].ItemID, pkg.DownRating)
		Expect(err).To(BeNil())

		rated := itemsOf(get("?rated=true"))
		Expect(rated).To(HaveLen(2))
		for _, item := range rated {
			Expect(item.Rating).NotTo(Equal(pkg.NoRating))
		}

		Expect(itemsOf(get("?rated=false"))).To(HaveLen(3))
		Expect(itemsOf(get(""))).To(HaveLen(3))
		Expect(itemsOf(get("?rated=true&limit=1"))).To(HaveLen(1))
	})

	It("rejects a non-boolean rated value with 400", func() {
		seed(1)
		Expect(get("?rated=ture").Code).To(Equal(http.StatusBadRequest))
	})

	// The join a permission-integrity investigation starts from: the wrapper logs
	// a park's request id, and the card carrying the answer must still be
	// reachable by it after the card closes. Read and the board exclude `closed`
	// by design, so history is the only route — and it must be reachable over
	// HTTP, not only through the store.
	It("narrows to one request_id, including a closed item", func() {
		body := `{
			"producer_id": "session-a",
			"producer_kind": "session",
			"liveness_ref": "session:session-a",
			"dedup_key": "park:1",
			"interrupt_class": "approve",
			"payload": "Bash: kubectl delete pod",
			"answer_mechanism": "permission",
			"request_id": "dnfc19wabg5s"
		}`
		rec := httptest.NewRecorder()
		pushHandler.ServeHTTP(rec, httptest.NewRequest(
			http.MethodPost, "/api/1.0/attention", strings.NewReader(body),
		))
		Expect(rec.Code).To(Equal(http.StatusCreated))

		// ⚠️ The unfiltered read runs FIRST. The history page cache keys on the
		// bounds and filters, so a key that omitted request_id would answer the
		// filtered read below from this unfiltered page — and the spec would fail
		// here rather than in production.
		Expect(itemsOf(get(""))).To(HaveLen(1))
		Expect(itemsOf(get("?request_id=dnfc19wabg5s"))).To(HaveLen(1))

		open := itemsOf(get("?request_id=dnfc19wabg5s"))[0]
		_, err := store.Answer(
			ctx, open.ItemID, "attention-board", "session-a",
			pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		// ⚠️ An attempt FIRST, since 2026-12-13: a held card may be closed only
		// once a delivery arm has looked at the answer (see heldCloseAllowed).
		_, err = store.RecordAttempt(
			ctx, open.ItemID, "watcher:attention-watcher:retrying", pkg.RetriedOutcome, "",
		)
		Expect(err).To(BeNil())
		_, err = store.Close(ctx, open.ItemID, "attention-board", nil)
		Expect(err).To(BeNil())

		// The closed item has left the open-only read and is still resolvable by
		// request id — the whole point of the filter.
		openItems, err := store.Read(ctx)
		Expect(err).To(BeNil())
		Expect(openItems).To(BeEmpty())

		closed := itemsOf(get("?request_id=dnfc19wabg5s"))
		Expect(closed).To(HaveLen(1))
		Expect(closed[0].State).To(Equal(pkg.ClosedState))
		Expect(closed[0].AnsweredAt).NotTo(BeNil())

		Expect(itemsOf(get("?request_id=dnfc19wabg5"))).To(BeEmpty())
	})

	It("skips the first offset", func() {
		seed(3)
		all := itemsOf(get(""))
		page := itemsOf(get("?offset=1"))
		Expect(page).To(HaveLen(2))
		Expect(page[0].ItemID).To(Equal(all[1].ItemID))
		Expect(page[1].ItemID).To(Equal(all[2].ItemID))
	})

	It("returns items newest-first", func() {
		seed(3)
		items := itemsOf(get(""))
		Expect(items).To(HaveLen(3))
		for i := 1; i < len(items); i++ {
			Expect(
				items[i].CreatedAt.Time().After(items[i-1].CreatedAt.Time()),
			).To(BeFalse(), "history is not newest-first at index %d", i)
		}
	})

	// ⚠️ A malformed bound is a 400 rather than a fallback, and that is the
	// assertion worth having. Falling back would answer a typo with a plausible
	// page, so a caller counting resolutions would silently count a page — the
	// failure this endpoint exists to avoid, arriving as a wrong number rather
	// than an error.
	It("rejects a non-numeric limit with 400", func() {
		seed(1)
		rec := get("?limit=1o00")
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
	})

	It("rejects a negative limit with 400", func() {
		seed(1)
		rec := get("?limit=-1")
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
	})

	It("rejects a negative offset with 400", func() {
		seed(1)
		rec := get("?offset=-1")
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
	})

	// `limit=0` no longer means "the whole store": it resolves to the maximum
	// page (historyMaxLimit), so an unbounded response cannot be requested. This
	// seed is far under the cap, so the page it returns is every item.
	It("returns every item when the limit is explicitly zero", func() {
		seed(3)
		rec := get("?limit=0")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(itemsOf(rec)).To(HaveLen(3))
	})
})
