// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

// fixedOwnerTier routes every non-operator-only card to one goal manager, so a
// card pushed without `operator_only` lands on a manager target — the population
// the operator's board deliberately withholds.
type fixedOwnerTier struct {
	target pkg.Target
}

func (f fixedOwnerTier) OwnerTier(context.Context, string) (pkg.Target, bool) {
	return f.target, true
}

// The two read endpoints serve different populations, and the trap this spec
// pins is that their names do not say so: `GET /api/1.0/attention/board` reads
// as "the board" but is the OPERATOR board's population (operator-targeted open
// rows plus the answered records it dims), while `GET /api/1.0/attention` is the
// arms' read (every open item, any target, including one the board withholds).
//
// Both directions are asserted, because the misread ran both ways: a card can be
// on the board and absent from `/attention` (it was answered), and a card can be
// in `/attention` and absent from the board (a manager owns it). Each fails
// against the shape the misread assumed.
var _ = Describe("The board read and the arms' read serve different populations", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var pushHandler http.Handler
	var readHandler http.Handler
	var boardHandler http.Handler
	var answerHandler http.Handler

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// A real boltkv store: the assertion is about which items the store's own
		// two read views return, so a faked store would assert the call shape
		// instead of the population.
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })

		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)

		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(fixedOwnerTier{target: pkg.Target("goal:Some Goal")}),
		)
		pushHandler = handler.NewAttentionPushHandler(store)
		readHandler = handler.NewAttentionReadHandler(store)
		answerHandler = handler.NewAttentionAnswerHandler(store)

		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		boardHandler = handler.NewAttentionBoardReadHandler(
			store,
			nil,
			provenance,
			false,
			filepath.Join(GinkgoT().TempDir(), "Personal"),
		)
	})

	// push posts one message card through the push handler and returns what the
	// store created, so the spec's fixture is the same path a producer takes.
	push := func(dedupKey string, operatorOnly bool) pkg.Item {
		body := `{
			"producer_id": "worker-1",
			"producer_kind": "session",
			"liveness_ref": "session:worker-1",
			"dedup_key": "` + dedupKey + `",
			"interrupt_class": "pick",
			"payload": "Which file should the batch write to?",
			"answer_mechanism": "message"` + operatorOnlySuffix(operatorOnly) + `
		}`
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention", strings.NewReader(body))
		resp := httptest.NewRecorder()
		pushHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusCreated), resp.Body.String())

		var item pkg.Item
		Expect(json.Unmarshal(resp.Body.Bytes(), &item)).To(Succeed())
		return item
	}

	// openReadIDs serves the arms' read and returns the ids it carries.
	openReadIDs := func() map[pkg.ItemID]bool {
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention", nil)
		resp := httptest.NewRecorder()
		readHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())

		var items []pkg.Item
		Expect(json.Unmarshal(resp.Body.Bytes(), &items)).To(Succeed())
		ids := make(map[pkg.ItemID]bool, len(items))
		for _, item := range items {
			ids[item.ItemID] = true
		}
		return ids
	}

	answer := func(itemID pkg.ItemID) {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+itemID.String()+"/answer",
			strings.NewReader(
				`{"answered_by":"attention-board","answer":{"kind":"skip"}}`,
			),
		)
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		resp := httptest.NewRecorder()
		answerHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())

		// The hold's second half: an answered-but-held card is still `open` until
		// the delivery arm settles it, and the board shows the record either way.
		_, err := store.SettleAnswer(ctx, itemID)
		Expect(err).To(BeNil())
	}

	It("carries a manager-targeted open card in the arms' read but not the board", func() {
		operatorCard := push("operator-card", true)
		managerCard := push("manager-card", false)

		// The fixture is what makes the spec discriminating: without these two
		// assertions a store that ignored ownership would route both to the
		// operator and the board assertion would pass for the wrong reason.
		Expect(operatorCard.Target.IsOperator()).To(BeTrue())
		Expect(managerCard.Target).To(Equal(pkg.Target("goal:Some Goal")))

		open := openReadIDs()
		Expect(open).To(HaveKey(operatorCard.ItemID))
		Expect(open).To(HaveKey(managerCard.ItemID))

		board := readBoardByID(boardHandler)
		Expect(board).To(HaveKey(operatorCard.ItemID))
		Expect(board).NotTo(
			HaveKey(managerCard.ItemID),
			"the board renders only operator-targeted rows; a manager's card belongs on its gate feed",
		)
	})

	It("drops an answered card from the arms' read but keeps it on the board", func() {
		operatorCard := push("answered-card", true)

		Expect(openReadIDs()).To(HaveKey(operatorCard.ItemID))
		Expect(readBoardByID(boardHandler)).To(HaveKey(operatorCard.ItemID))

		answer(operatorCard.ItemID)

		Expect(openReadIDs()).NotTo(
			HaveKey(operatorCard.ItemID),
			"the arms' read excludes answered items",
		)
		entry := boardEntryOf(boardHandler, operatorCard.ItemID)
		Expect(entry.State).To(Equal(pkg.AnsweredState))
	})
})

// operatorOnlySuffix emits the `operator_only` member when set, keeping the
// JSON well-formed for the manager-targeted fixture that must omit it.
func operatorOnlySuffix(operatorOnly bool) string {
	if !operatorOnly {
		return ""
	}
	return `, "operator_only": true`
}
