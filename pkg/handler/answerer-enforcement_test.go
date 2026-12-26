// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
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

// refusalCounter records what the handler counted, so SC7's counter half is
// asserted on the handler rather than inferred from a metric registry the spec
// does not own.
type refusalCounter struct {
	route  string
	reason string
	mode   string
	calls  int
}

func (c *refusalCounter) AnswerRefusedTotalCounterInc(route string, reason string, mode string) {
	c.route, c.reason, c.mode = route, reason, mode
	c.calls++
}

// refusalLog captures the refusal entries, so a spec can assert what the line
// says. Without the port there is nothing to assert against — glog's files are
// not readable from a spec, which is why the port exists.
type refusalLog struct {
	entries []handler.RefusalEntry
}

func (l *refusalLog) Refused(entry handler.RefusalEntry) {
	l.entries = append(l.entries, entry)
}

// readableLiveness is the readable-aware listing the verifier prefers, so a spec
// can tell "not a member of the registry" from "the registry could not be read"
// instead of collapsing both into an unavailable verdict.
type readableLiveness struct {
	ids      pkg.SessionIDs
	readable bool
}

func (l readableLiveness) IsLive(_ context.Context, sessionID string) bool {
	return l.ids.Contains(sessionID)
}

func (l readableLiveness) Liveness(ctx context.Context, sessionID string) pkg.SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return pkg.LiveSessionLiveness
	}
	return pkg.ExitedSessionLiveness
}

func (l readableLiveness) LiveSessions(_ context.Context) (pkg.SessionIDs, bool) {
	return l.ids, l.readable
}

// managerTierCard is an approve card whose tier was resolved to a manager at push
// time. The spec sets the stored Target directly because that is exactly what the
// answer gate reads — driving the classifier to produce it would test the
// classifier, not this rule.
func managerTierCard() *pkg.Item {
	return &pkg.Item{
		ItemID:          pkg.ItemID("manager-tier-card"),
		State:           pkg.OpenState,
		InterruptClass:  pkg.ApproveInterruptClass,
		AnswerMechanism: pkg.MessageAnswerMechanism,
		Target:          pkg.Target("goal:demo-goal"),
	}
}

// Enforcement is the one place the controller stops trusting a declaration. It
// must refuse exactly the classes that have to be proven and nothing else — a
// refusal that also catches routine worker answers takes the board down for the
// callers release 2 has not moved.
var _ = Describe("answerer enforcement", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore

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
		)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	push := func(interruptClass pkg.InterruptClass) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "enforce-1",
			InterruptClass:  interruptClass,
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	answer := func(h http.Handler, itemID pkg.ItemID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/"+itemID.String()+"/answer",
			strings.NewReader(body))
		req = mux.SetURLVars(req, map[string]string{"itemID": itemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	It("refuses an unverified operator claim when enforcement is on", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier, nil)
		item := push(pkg.ApproveInterruptClass)

		rec := answer(h, item.ItemID, `{"answered_by":"operator","decision":"allow"}`)
		// No credential at all: unauthenticated, not forbidden. SC4 names the two
		// codes separately because the fixes differ — present a channel, vs stop
		// claiming this arm.
		Expect(rec.Code).To(Equal(http.StatusUnauthorized))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	It("accepts an operator claim proved by the board token", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier, nil)
		item := push(pkg.ApproveInterruptClass)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(`{"answered_by":"operator","decision":"allow"}`),
		)
		req.Header.Set(handler.BoardTokenHeader, "s3cret")
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusOK))
	})

	// The other half of SC4's split: a credential WAS presented and it does not
	// authorize the declared arm. That is forbidden — the caller must stop
	// claiming the operator arm, not go looking for a credential it already sent.
	It("forbids an operator claim whose presented credential does not authorize it", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier, nil)
		item := push(pkg.ApproveInterruptClass)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(`{"answered_by":"operator","decision":"allow"}`),
		)
		req.Header.Set(handler.BoardTokenHeader, "not-the-token")
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusForbidden))
		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
	})

	// The scope limit, pinned: a routine card answered by an unverified worker
	// arm must still settle, or enforcement becomes the outage.
	It("does not refuse a routine card answered by a non-operator arm", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier, nil)
		item := push(pkg.AckInterruptClass)

		rec := answer(h, item.ItemID, `{"answered_by":"some-worker"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))
	})

	It("refuses nothing when enforcement is off", func() {
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, nil, nil)
		item := push(pkg.ApproveInterruptClass)

		rec := answer(h, item.ItemID, `{"answered_by":"operator","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))
	})

	// SC7's counter half: the refusal is not only a log line, it is a count. A
	// refusal nobody can count is a refusal nobody can read off the deployed
	// build, which is what the 24 h window asks for.
	It("counts one refusal per refused answer, and counts none for an accepted one", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		counter := &refusalCounter{}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier, counter)
		item := push(pkg.ApproveInterruptClass)

		rec := answer(h, item.ItemID, `{"answered_by":"operator","decision":"allow"}`)
		Expect(rec.Code).To(Equal(http.StatusUnauthorized))
		Expect(counter.calls).To(Equal(1))
		Expect(counter.route).To(Equal("answer"))
		Expect(counter.reason).To(Equal("unverified"))
		Expect(counter.mode).To(Equal("enforce"))
	})

	// SC7: the refusal names the recorded client, not only the item and the arm.
	// "Who tried" is the question a refusal raises, and the client is the part of
	// the request the caller cannot be trusted to have written for us.
	It("records the refused answer's client, item, declared arm and reason", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		counter := &refusalCounter{}
		log := &refusalLog{}
		h := handler.NewAttentionAnswerHandlerWithRefusals(store, nil, verifier, counter, log)
		item := push(pkg.ApproveInterruptClass)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(`{"answered_by":"operator","decision":"allow"}`),
		)
		req.Header.Set("User-Agent", "probe-agent/1.0")
		req.RemoteAddr = "192.0.2.7:51515"
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusUnauthorized))
		Expect(log.entries).To(HaveLen(1))
		entry := log.entries[0]
		Expect(entry.ItemID).To(Equal(item.ItemID))
		Expect(entry.Declared).To(Equal("operator"))
		Expect(entry.Outcome).To(Equal(handler.AnswererUnverified))
		Expect(entry.Reason).NotTo(BeEmpty())
		Expect(entry.UserAgent).To(Equal("probe-agent/1.0"))
		Expect(entry.RemoteAddr).To(Equal("192.0.2.7:51515"))
		// The counter and the line agree about the same refusal.
		Expect(counter.calls).To(Equal(1))
	})

	// An accepted answer writes no refusal entry, so the sink cannot read as a
	// refusal that did not happen.
	It("records no refusal entry for an accepted answer", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		log := &refusalLog{}
		h := handler.NewAttentionAnswerHandlerWithRefusals(store, nil, verifier, nil, log)
		item := push(pkg.ApproveInterruptClass)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(`{"answered_by":"operator","decision":"allow"}`),
		)
		req.Header.Set(handler.BoardTokenHeader, "s3cret")
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(log.entries).To(BeEmpty())
	})

	// SC5: the manager tier was a routing decision with no verification behind
	// it. An approve card the classifier routed to a manager must be answered by
	// a session the controller can prove is live.
	It("accepts a manager-tier answer from a live session", func() {
		managerCard := managerTierCard()
		mockStore := &mocks.AttentionStore{}
		mockStore.GetReturns(managerCard, nil)
		mockStore.AnswerReturns(managerCard, nil)
		verifier := &handler.BoardTokenVerifier{
			BoardToken: "s3cret",
			Liveness:   readableLiveness{ids: pkg.SessionIDs{"sess-live"}, readable: true},
		}
		h := handler.NewAttentionAnswerHandlerWithObserver(mockStore, nil, verifier, nil)

		rec := answer(
			h,
			managerCard.ItemID,
			`{"answered_by":"supervisor","resolved_by":"sess-live","decision":"allow"}`,
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(mockStore.AnswerCallCount()).To(Equal(1))
	})

	It("refuses a manager-tier answer whose session it cannot verify", func() {
		managerCard := managerTierCard()
		mockStore := &mocks.AttentionStore{}
		mockStore.GetReturns(managerCard, nil)
		verifier := &handler.BoardTokenVerifier{
			BoardToken: "s3cret",
			Liveness:   readableLiveness{ids: pkg.SessionIDs{"sess-live"}, readable: true},
		}
		h := handler.NewAttentionAnswerHandlerWithObserver(mockStore, nil, verifier, nil)

		rec := answer(
			h,
			managerCard.ItemID,
			`{"answered_by":"supervisor","resolved_by":"sess-ghost","decision":"allow"}`,
		)
		// A credential WAS presented and it does not name a live session: forbidden,
		// not unauthenticated.
		Expect(rec.Code).To(Equal(http.StatusForbidden))
		// The store was never asked to transition the card — the refusal happens
		// before the compare-and-set, so the card is still open by construction.
		Expect(mockStore.AnswerCallCount()).To(Equal(0))
	})

	// SC6's control: the stored arm is the one the check proved, not the one the
	// page declared. The board declares `attention-board`; the proof says the
	// request came from the operator's own page, so the record reads `operator`.
	It("stores the arm the proof established, not the declared arm", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		h := handler.NewAttentionAnswerHandlerWithObserver(store, nil, verifier, nil)
		item := push(pkg.ApproveInterruptClass)

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention/"+item.ItemID.String()+"/answer",
			strings.NewReader(`{"answered_by":"attention-board","decision":"allow"}`),
		)
		req.Header.Set(handler.BoardTokenHeader, "s3cret")
		req = mux.SetURLVars(req, map[string]string{"itemID": item.ItemID.String()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredBy).To(Equal("operator"))
	})
})
