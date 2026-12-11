// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"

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

var _ = Describe("Attention hide handlers", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var hideHandler http.Handler
	var unhideHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// A real boltkv DB and a real store: the assertion that matters is what
		// the store recorded, and a faked store would assert the call shape
		// instead of the persisted outcome.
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
		hideHandler = handler.NewAttentionHideHandler(store)
		unhideHandler = handler.NewAttentionUnhideHandler(store)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// pushPark pushes a card shaped like the manager wake job's park card: an
	// `ack` mechanism under a `park:` dedup key, which is the card the hide
	// control exists for.
	pushPark := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "park:session-a",
			InterruptClass:  "ack",
			Payload:         "this session is parked on a prompt in its own pane",
			AnswerMechanism: pkg.AckAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// post hits one of the two routes. Both take no body; the path var is set
	// with SetURLVars rather than by mounting a router, matching the siblings.
	post := func(h http.Handler, itemID pkg.ItemID, action string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/"+action,
			nil,
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// errorCode decodes the standard error body and returns its machine-readable
	// code. Decoded rather than substring-matched, so a body that merely
	// resembles the shape does not pass.
	errorCode := func(rec *httptest.ResponseRecorder) string {
		var errorResponse libhttp.ErrorResponse
		Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
		return errorResponse.Error.Code
	}

	It("stamps the hide and answers 200 with the item", func() {
		item := pushPark()

		rec := post(hideHandler, item.ItemID, "hide")
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.HiddenAt).NotTo(BeNil())
		// The card must remain open: the hide is not a close, and a close here
		// would silence the gate.
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("clears the stamp on unhide and answers 200", func() {
		item := pushPark()
		Expect(post(hideHandler, item.ItemID, "hide").Code).To(Equal(http.StatusOK))

		rec := post(unhideHandler, item.ItemID, "unhide")
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.HiddenAt).To(BeNil())
	})

	It("refuses to hide a card that is no longer open, with ITEM_NOT_OPEN", func() {
		item := pushPark()
		_, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())

		rec := post(hideHandler, item.ItemID, "hide")
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(errorCode(rec)).To(Equal(pkg.ErrorCodeItemNotOpen))
	})

	It("answers 404 for an unknown item on both routes", func() {
		unknown := pkg.ItemID("no-such-item")

		hideRec := post(hideHandler, unknown, "hide")
		Expect(hideRec.Code).To(Equal(http.StatusNotFound))
		Expect(errorCode(hideRec)).To(Equal(libhttp.ErrorCodeNotFound))

		unhideRec := post(unhideHandler, unknown, "unhide")
		Expect(unhideRec.Code).To(Equal(http.StatusNotFound))
		Expect(errorCode(unhideRec)).To(Equal(libhttp.ErrorCodeNotFound))
	})
})
