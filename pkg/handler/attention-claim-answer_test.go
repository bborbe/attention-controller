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
	"github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

var _ = Describe("AttentionClaimAnswerHandler", func() {
	const sessionID = "5537e816-a008-4c6a-896e-fb2b3a8d11ea"

	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var claimHandler http.Handler
	var consumeHandler http.Handler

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
			managerTierStoreOptions()...,
		)
		claimHandler = handler.NewAttentionClaimAnswerHandler(store)
		consumeHandler = handler.NewAttentionConsumeAnswerHandler(store)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	pushPick := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			DedupKey:        dedupKey,
			InterruptClass:  "pick",
			Payload:         "Which surface should the answer land on?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "the board", Recommended: true},
				{Label: "the tab"},
			},
		})
		Expect(err).To(BeNil())
		return item
	}

	answer := func(itemID pkg.ItemID) *pkg.Item {
		answered, err := store.Answer(
			ctx, itemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "the board"}, nil, nil,
		)
		Expect(err).To(BeNil())
		return answered
	}

	post := func(h http.Handler, itemID pkg.ItemID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/claim-answer",
			strings.NewReader(body),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	It("claims the answer, consumes it and settles the card", func() {
		item := pushPick("claim-consume-1")
		answered := answer(item.ItemID)

		rec := post(
			claimHandler,
			item.ItemID,
			fmt.Sprintf(`{"answer_id":%q,"session_id":%q}`, answered.AnswerID, sessionID),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var claimResp struct {
			AnswerID   string      `json:"answer_id"`
			ClaimToken string      `json:"claim_token"`
			Answer     *pkg.Answer `json:"answer"`
		}
		Expect(json.Unmarshal(rec.Body.Bytes(), &claimResp)).To(BeNil())
		Expect(claimResp.AnswerID).To(Equal(string(answered.AnswerID)))
		Expect(claimResp.ClaimToken).NotTo(BeEmpty())
		Expect(claimResp.Answer).NotTo(BeNil())
		Expect(claimResp.Answer.Value).To(Equal("the board"))

		rec = post(
			consumeHandler,
			item.ItemID,
			fmt.Sprintf(
				`{"answer_id":%q,"claim_token":%q}`,
				answered.AnswerID,
				claimResp.ClaimToken,
			),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var receipt pkg.AnswerConsumption
		Expect(json.Unmarshal(rec.Body.Bytes(), &receipt)).To(BeNil())
		Expect(receipt.AnswerID).To(Equal(answered.AnswerID))
		Expect(receipt.Carrier).To(Equal(pkg.AnswerConsumedByClaim))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.AnsweredState))

		// A repeat consume returns the previous receipt.
		rec = post(
			consumeHandler,
			item.ItemID,
			fmt.Sprintf(
				`{"answer_id":%q,"claim_token":%q}`,
				answered.AnswerID,
				claimResp.ClaimToken,
			),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var repeat pkg.AnswerConsumption
		Expect(json.Unmarshal(rec.Body.Bytes(), &repeat)).To(BeNil())
		Expect(repeat.AnswerID).To(Equal(answered.AnswerID))
	})

	It("refuses a claim from another session and a consume with a wrong token", func() {
		item := pushPick("claim-consume-refusals")
		answered := answer(item.ItemID)

		rec := post(
			claimHandler,
			item.ItemID,
			fmt.Sprintf(
				`{"answer_id":%q,"session_id":"11111111-1111-4111-8111-111111111111"}`,
				answered.AnswerID,
			),
		)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		rec = post(
			claimHandler,
			item.ItemID,
			fmt.Sprintf(`{"answer_id":%q,"session_id":%q}`, answered.AnswerID, sessionID),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		rec = post(
			consumeHandler,
			item.ItemID,
			fmt.Sprintf(`{"answer_id":%q,"claim_token":"wrong"}`, answered.AnswerID),
		)
		Expect(rec.Code).To(Equal(http.StatusConflict))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("returns the claimed answer generation's content even when a revision races", func() {
		item := pushPick("claim-consume-race")
		answered := answer(item.ItemID)

		// ⚠️ The revising store reproduces the second-transaction read the old
		// claim handler made after ClaimAnswer committed: the read triggers a
		// revision (reopen + re-answer with "the tab", a new answer id). A
		// handler that reads the item separately would pair the lease for the
		// old generation with the new generation's answer text.
		revising := &revisingStore{
			AttentionStore: store,
			ctx:            ctx,
			itemID:         item.ItemID,
		}
		racingClaimHandler := handler.NewAttentionClaimAnswerHandler(revising)

		rec := post(
			racingClaimHandler,
			item.ItemID,
			fmt.Sprintf(`{"answer_id":%q,"session_id":%q}`, answered.AnswerID, sessionID),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var resp struct {
			AnswerID string      `json:"answer_id"`
			Answer   *pkg.Answer `json:"answer"`
		}
		Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(BeNil())
		Expect(resp.AnswerID).To(Equal(string(answered.AnswerID)))
		Expect(resp.Answer).NotTo(BeNil())
		Expect(resp.Answer.Value).To(Equal("the board"),
			"the lease and the answer content must come from the same transaction")
		Expect(revising.revised).To(BeFalse(),
			"the claim handler must not read the item in a second transaction")
	})
})

// revisingStore revises the item's answer on the first Get — the second
// transaction the old claim handler made after ClaimAnswer committed.
type revisingStore struct {
	pkg.AttentionStore
	ctx     context.Context
	itemID  pkg.ItemID
	revised bool
}

func (s *revisingStore) Get(ctx context.Context, itemID pkg.ItemID) (*pkg.Item, error) {
	if !s.revised && itemID == s.itemID {
		s.revised = true
		item, err := s.underlying().Get(ctx, itemID)
		if err == nil {
			if _, err := s.underlying().ReopenAfterFailedDelivery(
				ctx, itemID, "attempt-race", "delivery failed", item.AnsweredAt,
			); err == nil {
				_, _ = s.underlying().Answer(
					ctx, itemID, "attention-board", "", "",
					&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "the tab"}, nil, nil,
				)
			}
		}
	}
	return s.underlying().Get(ctx, itemID)
}

// underlying returns the wrapped store. A helper keeps the embedded selector
// out of the Get override, where a plain s.Get would recurse.
func (s *revisingStore) underlying() pkg.AttentionStore {
	return s.AttentionStore
}
