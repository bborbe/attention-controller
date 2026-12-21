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

var _ = Describe("AttentionAnswerHandler", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var httpHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// A real boltkv DB and a real store, not a fake of either. The handler's
		// own job is to decode a body and hand it on, so the assertion that
		// matters is what the store ended up recording — a faked store would
		// assert the call shape instead of the persisted outcome, and would not
		// notice a field decoded into the wrong slot.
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
			managerTierStoreOptions()...,
		)
		httpHandler = handler.NewAttentionAnswerHandler(store)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// pushParkedGate pushes a `permission`-class item, which is the class the
	// decision field exists for.
	pushParkedGate := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "gate-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// answer posts a body to the item's answer route. The path var is set with
	// SetURLVars rather than by mounting a router: the handler reads it through
	// mux.Vars, and a router would add a second thing to get wrong without
	// testing anything the handler owns.
	answer := func(itemID pkg.ItemID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/answer",
			strings.NewReader(body),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		httpHandler.ServeHTTP(rec, req)
		return rec
	}

	It("decodes the decision and the store records it", func() {
		item := pushParkedGate()

		rec := answer(
			item.ItemID,
			`{"answered_by":"telegram","resolved_by":"manager-1","decision":"allow"}`,
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		_, err := store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Decision).To(Equal(pkg.AllowDecision))
		Expect(got.AnsweredBy).To(Equal("telegram"))
		Expect(got.ResolvedBy).To(Equal("manager-1"))
		Expect(got.State).To(Equal(pkg.AnsweredState))
	})

	// ⚠️ The route is what makes an answer auditable against the gate it moved,
	// so the assertion is on the STORED item, not on the call shape: a handler
	// that decoded the fields into the wrong slot would still make the call.
	It("decodes the answer route and the store records it", func() {
		item := pushParkedGate()

		rec := answer(
			item.ItemID,
			`{"answered_by":"attention-watcher","decision":"allow",`+
				`"request_id":"dmhc3urrw8uo","policy":"routine-tool:Read"}`,
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.RequestID).To(Equal("dmhc3urrw8uo"))
		Expect(got.Policy).To(Equal("routine-tool:Read"))
	})

	// An answer carrying no route leaves both fields absent rather than blanking
	// something, which is the same present-only rule the store applies.
	It("leaves the route absent when the body carries none", func() {
		item := pushParkedGate()

		rec := answer(item.ItemID, `{"answered_by":"telegram","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.RequestID).To(BeEmpty())
		Expect(got.Policy).To(BeEmpty())
	})

	// Negative control for the spec above: if the handler ignored the body and
	// the store defaulted to allow, the allow case would still pass. A deny must
	// read back as a deny.
	It("records a deny as a deny", func() {
		item := pushParkedGate()

		rec := answer(item.ItemID, `{"answered_by":"telegram","decision":"deny"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Decision).To(Equal(pkg.DenyDecision))
	})

	// `hidden` is what the board's corner X writes on a message card: the
	// operator handled the card elsewhere and only wanted it off the board. It
	// is a fourth legal kind, and it is a KIND rather than a state — the store
	// holds three states and gains no fourth, so the item makes the ordinary
	// open -> answered transition and the distinction lives in `answer.kind`.
	pushMessage := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        dedupKey,
			InterruptClass:  "pick",
			Payload:         "which one?",
			Options:         pkg.AnswerOptions{{Label: "alpha"}, {Label: "beta"}},
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// pushApproveMessage pushes a message-class `approve` card: operator-tier, so
	// only an operator arm may answer it.
	pushApproveMessage := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        dedupKey,
			InterruptClass:  "approve",
			Payload:         "open the PR?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// The answerer decides the voice every carrier delivers in, so both
	// answerers are asserted on the STORED item, one card each.
	DescribeTable("records the answerer the body names",
		func(dedup pkg.DedupKey, answerer string, want pkg.Answerer) {
			item := pushMessage(dedup)

			rec := answer(
				item.ItemID,
				`{"answered_by":"supervisor","answer":{"kind":"text","value":"Approve","answerer":"`+answerer+`"}}`,
			)
			Expect(rec.Code).To(Equal(http.StatusOK))

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Answer).NotTo(BeNil())
			Expect(got.Answer.Answerer).To(Equal(want))
		},
		Entry("manager", pkg.DedupKey("answerer-manager"), "manager", pkg.ManagerAnswerer),
		Entry("operator", pkg.DedupKey("answerer-operator"), "operator", pkg.OperatorAnswerer),
	)

	It("rejects an unknown answerer and leaves the item open", func() {
		item := pushMessage("answerer-unknown")

		rec := answer(
			item.ItemID,
			`{"answered_by":"supervisor","answer":{"kind":"text","value":"Approve","answerer":"boss"}}`,
		)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("records a hidden answer as a kind, leaving the state at answered", func() {
		item := pushMessage("hidden-1")

		rec := answer(
			item.ItemID,
			`{"answered_by":"attention-board","answer":{"kind":"hidden"}}`,
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		_, err := store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.Answer).NotTo(BeNil())
		Expect(got.Answer.Kind).To(Equal(pkg.HiddenAnswerKind))
		Expect(got.Answer.Value).To(BeEmpty())
		Expect(got.State).To(Equal(pkg.AnsweredState))
	})

	// Negative control: `hidden` carries no content, and a value here would be a
	// second, invisible answer beside the one the operator actually gave in the
	// pane — the ambiguity the kind exists to remove.
	It("rejects a hidden answer carrying a value and leaves the item open", func() {
		item := pushMessage("hidden-2")

		rec := answer(
			item.ItemID,
			`{"answered_by":"attention-board","answer":{"kind":"hidden","value":"sneaky"}}`,
		)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	// The schema adds no write-time rejection for an omitted decision, so a body
	// without one must still answer the item — it records no verdict rather than
	// failing the request.
	It("answers an item whose body omits the decision, recording no verdict", func() {
		item := pushParkedGate()

		rec := answer(item.ItemID, `{"answered_by":"telegram"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))

		_, err := store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.AnsweredState))
		Expect(got.Decision).To(BeEmpty())
	})

	// A decision outside the enum is the one value here the store could not
	// notice, so it is rejected before the store is touched and the item stays
	// open — the same shape validatePushRequest gives a bad declaration.
	It("rejects a decision outside AvailableDecisions and leaves the item open", func() {
		item := pushParkedGate()

		rec := answer(item.ItemID, `{"answered_by":"telegram","decision":"maybe"}`)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(got.Decision).To(BeEmpty())
	})

	// The render-snapshot race, which is the failure the operator actually hit:
	// the item was open when the arm drew it, and the producer's exit closed it
	// before the answer arrived. The response must name the terminal state and
	// when it happened — reporting a well-formed answer to a real item as a
	// malformed request sends the caller looking for a bug in its own body.
	It("reports an answer to a closed item as ITEM_CLOSED, carrying its closed_at", func() {
		item := pushParkedGate()
		closed, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())
		Expect(closed.ClosedAt).NotTo(BeNil())

		rec := answer(item.ItemID, `{"answered_by":"attention-board"}`)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		// Decoded rather than substring-matched, so a body that merely resembles
		// the standard shape does not pass: the code is the machine-readable
		// point and the timestamp is the only part the caller can act on.
		var errorResponse libhttp.ErrorResponse
		Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
		Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeItemClosed))
		Expect(errorResponse.Error.Details).To(HaveKeyWithValue("state", pkg.ClosedState.String()))
		Expect(errorResponse.Error.Details).
			To(HaveKeyWithValue("closed_at", closed.ClosedAt.String()))
		// The message carries the timestamp too, so a reader who has only the
		// log is not left asking when the item left. Asserted rather than left
		// to the details, because the two travel to different readers.
		Expect(errorResponse.Error.Message).To(ContainSubstring("already closed at"))
		Expect(errorResponse.Error.Message).To(ContainSubstring(closed.ClosedAt.String()))

		// A rejected answer writes nothing. Without this the next reader would
		// see an answered item that was never answered.
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.ClosedState))
		Expect(got.AnsweredAt).To(BeNil())
		Expect(got.AnsweredBy).To(BeEmpty())
	})

	// The discriminator that keeps the new code from swallowing the lost race.
	// An item another arm answered is a different failure and must still say so,
	// naming the arm that won: "already handled" and "no longer exists" are the
	// two readings the operator has to be able to tell apart, and a handler that
	// mapped every non-open state to ITEM_CLOSED would pass the spec above while
	// erasing the second one.
	It("still reports a lost race as ALREADY_ANSWERED, naming the arm that won", func() {
		item := pushParkedGate()
		_, err := store.Answer(ctx, item.ItemID, "telegram", "", "", nil, nil, nil)
		Expect(err).To(BeNil())

		rec := answer(item.ItemID, `{"answered_by":"attention-board"}`)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		var errorResponse libhttp.ErrorResponse
		Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
		Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeAlreadyAnswered))
		Expect(errorResponse.Error.Message).To(ContainSubstring("telegram"))
	})

	It(
		"answers the answer route's own code for an operator-tier card answered by a lower arm",
		func() {
			item := pushApproveMessage(pkg.DedupKey("approve-message-answer"))

			rec := answer(item.ItemID, `{"answered_by":"manager"}`)

			Expect(rec.Code).To(Equal(http.StatusConflict))

			var errorResponse libhttp.ErrorResponse
			Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
			Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeOperatorTierLowerArm))
			Expect(errorResponse.Error.Code).NotTo(Equal(libhttp.ErrorCodeValidation))

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.AnsweredAt).To(BeNil())
		},
	)

	It(
		"answers MANAGER_TIER_ANSWER_GRACE for a tier-manager held card answered by an automated arm",
		func() {
			item := pushParkedGate()
			_, err := store.RecordAttempt(ctx, item.ItemID, "tier-manager", pkg.HeldOutcome, "")
			Expect(err).To(BeNil())

			rec := answer(
				item.ItemID,
				`{"answered_by":"attention-watch-auto","decision":"allow"}`,
			)

			Expect(rec.Code).To(Equal(http.StatusConflict))

			var errorResponse libhttp.ErrorResponse
			Expect(json.NewDecoder(rec.Body).Decode(&errorResponse)).To(BeNil())
			Expect(errorResponse.Error.Code).To(Equal(pkg.ErrorCodeManagerTierAnswerGrace))
			Expect(errorResponse.Error.Code).NotTo(Equal(libhttp.ErrorCodeValidation))

			got, getErr := store.Get(ctx, item.ItemID)
			Expect(getErr).To(BeNil())
			Expect(got.AnsweredAt).To(BeNil())
		},
	)
})
