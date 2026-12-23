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

// A board answer on a permission card is admitted only while a hook invocation
// holds a live claim. Without one there is no prompt to release it to, and
// recording it would manufacture an answer the operator is told landed — the
// defect measured on card 049c338e (2026-12-03).
var _ = Describe("AttentionClaimHandler", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var claims pkg.ClaimStore
	var answerHandler http.Handler
	var claimHandler http.Handler
	var releaseHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// Real boltkv and a real store: the assertion is on what the store
		// recorded, not on the call shape.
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
		answerHandler = handler.NewAttentionAnswerHandler(store)
		claimHandler = handler.NewAttentionClaimHandler(claims)
		releaseHandler = handler.NewAttentionClaimReleaseHandler(claims)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	pushGateAs := func(mode pkg.WorkerMode) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "gate-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			RequestID:       "req-1",
			WorkerMode:      mode,
		})
		Expect(err).To(BeNil())
		return item
	}

	// pushHeldGate is a headless permission card whose park has not registered
	// yet: no request id, so the card is held and not answerable.
	pushHeldGate := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "gate-held-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			GateHeld:        true,
			WorkerMode:      pkg.HeadlessWorkerMode,
		})
		Expect(err).To(BeNil())
		return item
	}

	// pushParkedGate keeps the LEGACY shape (no worker_mode), which is the card a
	// pre-#395 producer writes: the store still admits its claimless answer.
	pushParkedGate := func() *pkg.Item {
		return pushGateAs("")
	}

	answer := func(itemID pkg.ItemID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/answer",
			strings.NewReader(body),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		answerHandler.ServeHTTP(rec, req)
		return rec
	}

	It("refuses a claimless board answer on a held permission card", func() {
		item := pushHeldGate()

		rec := answer(item.ItemID, `{"answered_by":"attention-board","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(rec.Body.String()).To(ContainSubstring("waiting behind another permission prompt"))

		var errorResponse libhttp.ErrorResponse
		Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
		Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeGateHeld))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("refuses an arm answer naming its own session on a held permission card", func() {
		item := pushHeldGate()

		rec := answer(
			item.ItemID,
			`{"answered_by":"telegram","resolved_by":"manager-1","decision":"deny"}`,
		)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		var errorResponse libhttp.ErrorResponse
		Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
		Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeGateHeld))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).To(BeNil())
		Expect(got.ResolvedBy).To(BeEmpty())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	claim := func(itemID pkg.ItemID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/claim",
			strings.NewReader(body),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		claimHandler.ServeHTTP(rec, req)
		return rec
	}

	release := func(itemID pkg.ItemID, invocationID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/1.0/attention/"+itemID.String()+"/claim?invocation_id="+invocationID,
			nil,
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		releaseHandler.ServeHTTP(rec, req)
		return rec
	}

	It("refuses an answer on a held permission card even while a claim is live", func() {
		item := pushHeldGate()
		Expect(claim(item.ItemID, `{"invocation_id":"abc123"}`).Code).To(Equal(http.StatusOK))

		rec := answer(item.ItemID, `{"answered_by":"attention-board","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		var errorResponse libhttp.ErrorResponse
		Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
		Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeGateHeld))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).To(BeNil())
		Expect(got.ResolvedBy).To(BeEmpty())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	// ⚠️ KNOWN RESIDUAL, stated rather than hidden: with no live claim the answer
	// is admitted exactly as before. The store cannot tell a headless card from a
	// tab card — no field records the worker mode — so refusing here would break
	// the headless release path. Closed only when a push-time worker_mode exists.
	It("admits a claimless board answer (known residual)", func() {
		item := pushParkedGate()

		rec := answer(item.ItemID, `{"answered_by":"attention-board","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Decision).To(Equal(pkg.AllowDecision))
		// The caller's resolver is kept as given — there is no claim to derive one.
		Expect(got.ResolvedBy).To(BeEmpty())
	})

	It("admits a board answer for a live claim and derives resolved_by", func() {
		item := pushParkedGate()

		rec := claim(item.ItemID, `{"invocation_id":"abc123","producer_id":"session-a"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))

		rec = answer(item.ItemID, `{"answered_by":"attention-board","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Decision).To(Equal(pkg.AllowDecision))
		// Derived by the store from the claim, never posted by the page.
		Expect(got.ResolvedBy).To(Equal("invocation:abc123"))
		Expect(got.AnsweredAt).NotTo(BeNil())
	})

	It("still admits an arm answer that names its own session", func() {
		item := pushParkedGate()

		rec := answer(
			item.ItemID,
			`{"answered_by":"telegram","resolved_by":"manager-1","decision":"deny"}`,
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.ResolvedBy).To(Equal("manager-1"))
	})

	It("refuses a second live claim on the same item", func() {
		item := pushParkedGate()

		Expect(claim(item.ItemID, `{"invocation_id":"first"}`).Code).To(Equal(http.StatusOK))
		Expect(claim(item.ItemID, `{"invocation_id":"second"}`).Code).To(Equal(http.StatusConflict))
	})

	It("releases the claim so the board is refused again", func() {
		item := pushParkedGate()
		Expect(claim(item.ItemID, `{"invocation_id":"abc123"}`).Code).To(Equal(http.StatusOK))

		Expect(release(item.ItemID, "abc123").Code).To(Equal(http.StatusNoContent))

		live, err := claims.LiveClaim(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(live).To(BeNil())
	})

	It("refuses a resolver that does not match the live claim", func() {
		item := pushParkedGate()
		Expect(claim(item.ItemID, `{"invocation_id":"abc123"}`).Code).To(Equal(http.StatusOK))

		rec := answer(
			item.ItemID,
			`{"answered_by":"telegram","resolved_by":"session-other","decision":"allow"}`,
		)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		// Nothing recorded, so a held verdict can never be rebound.
		Expect(got.AnsweredAt).To(BeNil())
		Expect(got.ResolvedBy).To(BeEmpty())
	})

	// ⚠️ A dedup re-push reuses the row, so a click queued for prompt A can arrive
	// while prompt B holds the card — the replacement-prompt race, identical tool
	// call included, since the row is the same item id. The click carries the
	// invocation it was made on; the store refuses it rather than binding A's
	// verdict to B. Both decisions are exercised: neither may leak into B.
	DescribeTable(
		"refuses a click naming an invocation that no longer holds the card",
		func(decision string) {
			item := pushParkedGate()
			Expect(
				claim(item.ItemID, `{"invocation_id":"new-prompt"}`).Code,
			).To(Equal(http.StatusOK))

			rec := answer(
				item.ItemID,
				`{"answered_by":"attention-board","invocation_id":"old-prompt","decision":"`+decision+`"}`,
			)
			Expect(rec.Code).To(Equal(http.StatusConflict))

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.AnsweredAt).To(BeNil())
			Expect(got.ResolvedBy).To(BeEmpty())
		},
		Entry("allow", "allow"),
		Entry("deny", "deny"),
	)

	// ⚠️ The same refusal when the hook has already given up: an invocation-named
	// answer with no live claim is a verdict for a prompt nobody is waiting on.
	// The claim expired BEFORE the answer — the other half of the expiry race.
	DescribeTable(
		"refuses an invocation-named click with no live claim",
		func(decision string) {
			item := pushParkedGate()

			rec := answer(
				item.ItemID,
				`{"answered_by":"attention-board","invocation_id":"old-prompt","decision":"`+decision+`"}`,
			)
			Expect(rec.Code).To(Equal(http.StatusConflict))

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.AnsweredAt).To(BeNil())
		},
		Entry("allow", "allow"),
		Entry("deny", "deny"),
	)

	// ⚠️ SC4: a board-shaped decision on an INTERACTIVE card with no live
	// invocation has no channel the board can deliver through. Refusing it is what
	// stops a stale board tab or a script recording an answer that will never land.
	// Headless and legacy cards keep the claimless path — the next two specs.
	It("refuses a claimless board answer on an interactive card, naming the pane", func() {
		item := pushGateAs(pkg.InteractiveWorkerMode)

		rec := answer(item.ItemID, `{"answered_by":"attention-board","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		Expect(rec.Body.String()).To(ContainSubstring("answer in the pane"))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("admits a claimless board answer on a headless card", func() {
		item := pushGateAs(pkg.HeadlessWorkerMode)

		rec := answer(item.ItemID, `{"answered_by":"attention-board","decision":"deny"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Decision).To(Equal(pkg.DenyDecision))
	})

	// ⚠️ The human answered in the pane first: the card already carries a verdict
	// and is held for delivery. A later board click must not overwrite it — a
	// second answer is a lost race, not a correction.
	It("refuses a board click on a card the human already answered in the pane", func() {
		item := pushGateAs(pkg.InteractiveWorkerMode)
		_, err := store.Answer(
			ctx, item.ItemID, "operator", "session-a", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())

		rec := answer(item.ItemID, `{"answered_by":"attention-board","decision":"deny"}`)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Decision).To(Equal(pkg.AllowDecision),
			"the human's in-pane verdict must survive a later board click")
	})

	It("admits a click naming the live invocation and derives resolved_by", func() {
		item := pushParkedGate()
		Expect(claim(item.ItemID, `{"invocation_id":"abc123"}`).Code).To(Equal(http.StatusOK))

		rec := answer(
			item.ItemID,
			`{"answered_by":"attention-board","invocation_id":"abc123","decision":"deny"}`,
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Decision).To(Equal(pkg.DenyDecision))
		Expect(got.ResolvedBy).To(Equal("invocation:abc123"))
	})

	It("rejects a body whose resolved_by and invocation_id disagree", func() {
		item := pushParkedGate()

		rec := answer(
			item.ItemID,
			`{"answered_by":"attention-board","resolved_by":"invocation:a",`+
				`"invocation_id":"b","decision":"allow"}`,
		)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).To(BeNil())
	})

	// ⚠️ The claim records the card it was made on by payload digest, and the
	// answer guard compares it with the item's CURRENT payload. This is what makes
	// the digest a guard: a dedup re-push reuses the item id, so without the
	// comparison a claim for one prompt would still be live for its replacement.
	It("admits an answer while the claimed payload is unchanged", func() {
		item := pushParkedGate()
		body := `{"invocation_id":"abc123","expect_digest":"` +
			pkg.PayloadDigest(item.Payload) + `"}`
		Expect(claim(item.ItemID, body).Code).To(Equal(http.StatusOK))

		rec := answer(item.ItemID, `{"answered_by":"attention-board","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))
	})

	It("refuses an answer when the card's payload changed under the claim", func() {
		item := pushParkedGate()
		// A digest of a payload this item does not carry is exactly what a claim
		// made on the PREVIOUS prompt looks like after a re-push replaced the card.
		body := `{"invocation_id":"abc123","expect_digest":"` +
			pkg.PayloadDigest(pkg.Payload("an earlier prompt")) + `"}`
		Expect(claim(item.ItemID, body).Code).To(Equal(http.StatusOK))

		rec := answer(item.ItemID, `{"answered_by":"attention-board","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredAt).To(BeNil())
		Expect(got.ResolvedBy).To(BeEmpty())
	})
})
