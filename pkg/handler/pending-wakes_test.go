// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

// The drain endpoint's specs. It is the manager's ONLY read path to the
// in-process store, so what matters is not the JSON shape but the two
// properties the hook depends on: the call empties the record, and a second
// call returns nothing.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

var _ = Describe("PendingWakesHandler", func() {
	var ctx context.Context
	var store pkg.AttentionStore
	var httpHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// A real boltkv DB and a real store: the assertion that matters is what
		// the store recorded and what it holds after the call, and a fake would
		// assert the call shape instead of the persisted outcome.
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})

		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		httpHandler = handler.NewPendingWakesHandler(store)
	})

	push := func(dedupKey string) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:session-a",
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// drain POSTs the endpoint and returns the decoded item ids.
	drain := func(session string) []string {
		request := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/pending-wakes/drain?session="+session,
			nil,
		)
		recorder := httptest.NewRecorder()
		httpHandler.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusOK))

		var body struct {
			Items []struct {
				ItemID string `json:"item_id"`
			} `json:"items"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		ids := make([]string, 0, len(body.Items))
		for _, item := range body.Items {
			ids = append(ids, item.ItemID)
		}
		return ids
	}

	It("returns the owed items and empties the record", func() {
		item := push("gate-1")
		Expect(
			store.PutPendingWake(ctx, "mgr-1", item.ItemID, libtime.NewCurrentDateTime().Now()),
		).To(Succeed())

		Expect(drain("mgr-1")).To(ConsistOf(item.ItemID.String()))

		remaining, err := store.PendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(remaining).To(BeEmpty())
	})

	It("returns nothing on a second call, so a replayed hook cannot double-deliver", func() {
		item := push("gate-1")
		Expect(
			store.PutPendingWake(ctx, "mgr-1", item.ItemID, libtime.NewCurrentDateTime().Now()),
		).To(Succeed())

		Expect(drain("mgr-1")).To(HaveLen(1))
		Expect(drain("mgr-1")).To(BeEmpty())
	})

	It("drops an item answered since it was queued, and still deletes its record", func() {
		item := push("gate-1")
		Expect(
			store.PutPendingWake(ctx, "mgr-1", item.ItemID, libtime.NewCurrentDateTime().Now()),
		).To(Succeed())
		_, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())

		Expect(drain("mgr-1")).To(BeEmpty())

		remaining, err := store.PendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(remaining).To(BeEmpty())
	})

	It("drains only the named session", func() {
		item := push("gate-1")
		Expect(
			store.PutPendingWake(ctx, "mgr-1", item.ItemID, libtime.NewCurrentDateTime().Now()),
		).To(Succeed())
		Expect(
			store.PutPendingWake(ctx, "mgr-2", item.ItemID, libtime.NewCurrentDateTime().Now()),
		).To(Succeed())

		Expect(drain("mgr-1")).To(HaveLen(1))

		other, err := store.PendingWakes(ctx, "mgr-2")
		Expect(err).To(BeNil())
		Expect(other).To(HaveLen(1))
	})

	It("refuses a call with no session", func() {
		request := httptest.NewRequest(http.MethodPost, "/api/1.0/pending-wakes/drain", nil)
		recorder := httptest.NewRecorder()
		httpHandler.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})
})
