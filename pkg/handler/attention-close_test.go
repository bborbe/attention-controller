// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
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

var _ = Describe("AttentionCloseHandler", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var httpHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// A real boltkv DB and a real store, not a fake of either: the assertion
		// that matters is what the store ended up recording, and a faked store
		// would assert the call shape instead of the persisted outcome.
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
		httpHandler = handler.NewAttentionCloseHandler(store)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// pushAck pushes a report-only item, which is the class an arm may
	// acknowledge: it asks nothing and routes nothing back, so the close is the
	// whole of its resolution.
	pushAck := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "report-1",
			InterruptClass:  "approve",
			Payload:         "the nightly sweep failed",
			AnswerMechanism: pkg.AckAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// pushQuestion pushes a `message` item, the class whose close rides the
	// answered -> closed row rather than the open -> closed one.
	pushQuestion := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-b",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-b"),
			DedupKey:        "gate-1",
			InterruptClass:  "pick",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// pushPermission pushes a `permission` item: a gate the operator alone may
	// answer, so the close route's arm-caused write is not a way to end it.
	pushPermission := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-c",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-c"),
			DedupKey:        "gate-permission-1",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// pushApproveMessage pushes a message-class `approve` card: operator-tier, so
	// only an operator arm may close it.
	pushApproveMessage := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-d",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-d"),
			DedupKey:        "approve-message-1",
			InterruptClass:  "approve",
			Payload:         "open the PR?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// closeItem posts a body to the item's close route. The path var is set with
	// SetURLVars rather than by mounting a router: the handler reads it through
	// mux.Vars, and a router would add a second thing to get wrong without
	// testing anything the handler owns.
	//
	// An empty body is passed as an empty reader rather than a nil one, because
	// that is the shape a real request carries — the decoder sees EOF either way,
	// and a nil Body would panic before reaching the code under test.
	closeItem := func(itemID pkg.ItemID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/close",
			strings.NewReader(body),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		resp := httptest.NewRecorder()
		httpHandler.ServeHTTP(resp, req)
		return resp
	}

	It("closes an item on an empty body, the shape every existing caller sends", func() {
		item := pushAck()

		resp := closeItem(item.ItemID, "")

		// ⚠️ This is the regression guard for the body becoming optional. Before
		// the arm was recorded this route took no body at all, so a caller that
		// sends none must still close the item rather than being rejected as
		// malformed.
		Expect(resp.Code).To(Equal(http.StatusOK))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.ClosedState))
		Expect(stored.ClosedAt).NotTo(BeNil())
		// No arm was named, so none is recorded — which is what a producer
		// withdrawing its own item reads as.
		Expect(stored.AnsweredBy).To(BeEmpty())
	})

	It("records the arm that caused the close, and leaves answered_at unset", func() {
		item := pushAck()

		resp := closeItem(item.ItemID, `{"answered_by":"attention-board"}`)

		Expect(resp.Code).To(Equal(http.StatusOK))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.ClosedState))
		Expect(stored.AnsweredBy).To(Equal("attention-board"))
		// The schema's evidence for an `ack` item is that its state reaches
		// closed with answered_at unset, because an ack routes nothing back to
		// its producer. Asserted rather than assumed: a close that stamped
		// answered_at would make an acknowledgement indistinguishable from an
		// answer on every reader that counts them.
		Expect(stored.AnsweredAt).To(BeNil())
	})

	It("rejects a body that is present but malformed", func() {
		item := pushAck()

		resp := closeItem(item.ItemID, `{"answered_by":`)

		Expect(resp.Code).To(Equal(http.StatusBadRequest))
		// The item is untouched — a rejected request must not have closed it.
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
	})

	It("does not overwrite the arm that answered when closing an answered item", func() {
		item := pushQuestion()
		_, err := store.Answer(ctx, item.ItemID, "supervisor:attention-next", "", "", nil, nil, nil)
		Expect(err).To(BeNil())
		_, err = store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())

		resp := closeItem(item.ItemID, `{"answered_by":"attention-board"}`)

		Expect(resp.Code).To(Equal(http.StatusOK))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.ClosedState))
		// ⚠️ The answered -> closed row must keep the arm that *answered*. The
		// arm is written on the open -> closed row only, so closing an item that
		// was already answered leaves the answering arm in place rather than
		// replacing it with whoever closed it.
		Expect(stored.AnsweredBy).To(Equal("supervisor:attention-next"))
	})

	It("answers the close route's own code for a decision-less permission close", func() {
		item := pushPermission()

		// ⚠️ A LIVE claim is what makes a decision-less close a refusal. With no
		// claim (or an expired one) the park is gone and the close is the
		// operator's dismissal, which the route now allows.
		claimClock := libtime.NewCurrentDateTime()
		claims := pkg.NewClaimStore(db, claimClock)
		_, err := claims.Claim(ctx, pkg.Claim{
			ItemID:       item.ItemID,
			InvocationID: "inv-live",
			ProducerID:   "session-a",
			StartedAt:    claimClock.Now(),
			ExpiresAt:    libtime.DateTime(claimClock.Now().Time().Add(time.Minute)),
		})
		Expect(err).To(BeNil())

		resp := closeItem(item.ItemID, `{"answered_by":"attention-board"}`)

		// ⚠️ The status alone is not the assertion. A 409 still carrying
		// VALIDATION_ERROR would be the same defect wearing the right number: the
		// caller could not tell "this transition does not exist" from "this close
		// is not an acceptable way to end a gate", which is the whole point of the
		// refusal having its own code.
		Expect(resp.Code).To(Equal(http.StatusConflict))
		Expect(resp.Body.String()).To(ContainSubstring(pkg.ErrorCodePermissionCloseWithoutDecision))
		Expect(resp.Body.String()).NotTo(ContainSubstring("VALIDATION_ERROR"))
		// The refusal wrote nothing through the route either.
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
		Expect(stored.ClosedAt).To(BeNil())
	})

	It(
		"answers the close route's own code for an operator-tier card closed by a lower arm",
		func() {
			item := pushApproveMessage()

			resp := closeItem(item.ItemID, `{"answered_by":"manager"}`)

			// The wire mapping, not only the store refusal: a 409 carrying
			// VALIDATION_ERROR would leave the caller unable to tell "this arm may
			// not settle it" from "this request is malformed".
			Expect(resp.Code).To(Equal(http.StatusConflict))
			Expect(resp.Body.String()).To(ContainSubstring(pkg.ErrorCodeOperatorTierLowerArm))
			Expect(resp.Body.String()).NotTo(ContainSubstring("VALIDATION_ERROR"))
			stored, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(stored.State).To(Equal(pkg.OpenState))
		},
	)

	// pushOptionQuestion pushes the card the 2026-12-01 incident carried: a
	// message-class pick carrying options, unanswered. `cron` keeps it below the
	// operator tier, so the operator-tier refusal does not fire and the
	// unanswered-question rule is the only thing standing between it and an
	// arm's dismissal.
	pushOptionQuestion := func() *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "sweep-gate",
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     pkg.LivenessRef("session:sweep-gate"),
			DedupKey:        "decide-group-1",
			InterruptClass:  "pick",
			Payload:         "three groups need a decision",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "retire", Recommended: true},
				{Label: "keep"},
			},
		})
		Expect(err).To(BeNil())
		return item
	}

	// ⚠️ The wire proof for SC1. The store-level spec pins the refusal; this pins
	// that the route reports it as its OWN code on a 409, because a 409 still
	// carrying VALIDATION_ERROR would leave the caller unable to tell "this arm
	// may not retire a live question" from "this request is malformed".
	It(
		"answers the unanswered-question code when a manager closes an unanswered option card",
		func() {
			item := pushOptionQuestion()

			resp := closeItem(item.ItemID, `{"answered_by":"Fleet Manager"}`)

			Expect(resp.Code).To(Equal(http.StatusConflict))
			Expect(resp.Body.String()).To(ContainSubstring(pkg.ErrorCodeUnansweredQuestionClose))
			Expect(resp.Body.String()).NotTo(ContainSubstring("VALIDATION_ERROR"))
			stored, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(stored.State).To(Equal(pkg.OpenState))
			Expect(stored.ClosedAt).To(BeNil())
		},
	)

	// The wire proof for the park-card refusal: the board's own arm closing an
	// open manager park card gets its OWN code on a 409, and the card stays open
	// for the wake job's retract.
	It("answers the park-card code when the board acknowledges an open park card", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "4046cac2-0000-0000-0000-000000000000",
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     pkg.LivenessRef("session:4046cac2-0000-0000-0000-000000000000"),
			DedupKey:        "park:4046cac2",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "parked on a prompt in its own pane",
			AnswerMechanism: pkg.AckAnswerMechanism,
		})
		Expect(err).To(BeNil())

		resp := closeItem(item.ItemID, `{"answered_by":"attention-board"}`)

		Expect(resp.Code).To(Equal(http.StatusConflict))
		Expect(resp.Body.String()).To(ContainSubstring(pkg.ErrorCodeParkCardCloseWhileParked))
		Expect(resp.Body.String()).NotTo(ContainSubstring("VALIDATION_ERROR"))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
	})

	It("still closes an unanswered option card when the corner X names its arm", func() {
		item := pushOptionQuestion()

		resp := closeItem(item.ItemID, `{"answered_by":"attention-board"}`)

		Expect(resp.Code).To(Equal(http.StatusOK))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.ClosedState))
	})

	// ⚠️ Added 2026-11-22 with the close-path fix. A held card — open with
	// answered_at set — holds an answer the delivery arm has not carried. A
	// close naming no arm is the producer-side clear, and it must be refused
	// with its own code rather than reading as a validation failure.
	It("answers the held-card code when a close names no arm", func() {
		item := pushPermission()
		_, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-watch-auto",
			"",
			pkg.AllowDecision,
			nil,
			nil,
			nil,
		)
		Expect(err).To(BeNil())

		resp := closeItem(item.ItemID, "")

		Expect(resp.Code).To(Equal(http.StatusConflict))
		Expect(resp.Body.String()).To(ContainSubstring(pkg.ErrorCodeHeldCardCloseNeedsArm))
		Expect(resp.Body.String()).NotTo(ContainSubstring("VALIDATION_ERROR"))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
		Expect(stored.ClosedAt).To(BeNil())
	})

	It("still closes a held card when the corner X names its arm", func() {
		item := pushPermission()
		_, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-watch-auto",
			"",
			pkg.AllowDecision,
			nil,
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		// ⚠️ An attempt FIRST, since 2026-12-13: the corner X may retire a held
		// card only once a delivery arm has looked at the answer.
		_, err = store.RecordAttempt(
			ctx, item.ItemID, "watcher:attention-watcher:retrying", pkg.RetriedOutcome, "",
		)
		Expect(err).To(BeNil())

		resp := closeItem(item.ItemID, `{"answered_by":"attention-board"}`)

		Expect(resp.Code).To(Equal(http.StatusOK))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.ClosedState))
		// The arm that answered survives the close; the corner X only closes.
		Expect(stored.AnsweredBy).To(Equal("attention-watch-auto"))
	})

	// ⚠️ Added 2026-12-13 on the operator's ruling. The corner X names its arm,
	// so it passed HELD_CARD_CLOSE_NEEDS_ARM — and retired an answer no delivery
	// arm had ever looked at, which `countLostAnswer` then counted as lost from
	// the trail's absence alone. Measured live: eight such closes since the
	// 2026-12-03 baseline.
	It("refuses the corner X on a held card no arm has looked at", func() {
		item := pushPermission()
		_, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-watch-auto",
			"",
			pkg.AllowDecision,
			nil,
			nil,
			nil,
		)
		Expect(err).To(BeNil())

		resp := closeItem(item.ItemID, `{"answered_by":"attention-board"}`)

		Expect(resp.Code).To(Equal(http.StatusConflict))
		Expect(resp.Body.String()).To(ContainSubstring(pkg.ErrorCodeHeldCardNeverAttempted))
		Expect(resp.Body.String()).NotTo(ContainSubstring("VALIDATION_ERROR"))
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
		Expect(stored.ClosedAt).To(BeNil())
		Expect(stored.AnsweredAt).NotTo(BeNil())
	})

	It("returns 404 for an item that does not exist", func() {
		resp := closeItem(pkg.ItemID("00000000000000000000000000000000"), "")

		Expect(resp.Code).To(Equal(http.StatusNotFound))
	})
})
