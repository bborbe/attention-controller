// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const inboxCarrierSession = "11111111-2222-4333-8444-555555555555"

// inboxWrapper is claude-wrapper's inbox route. An answer id that is held returns the
// item that holds it.
type inboxWrapper struct {
	mutex  sync.Mutex
	items  []SessionInboxItem
	keys   map[string]int
	bodies []map[string]any
	// status, when set, answers every post without recording it.
	status int
	// cutOff records the message and then drops the connection.
	cutOff bool
	// turn is the typing turn that is held, "" when none is.
	turn string
}

func (w *inboxWrapper) serveTurn(resp http.ResponseWriter, req *http.Request, turnID string) {
	var body struct {
		Seconds int `json:"seconds"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	switch {
	case w.status != 0:
		resp.WriteHeader(w.status)
	case req.Method == http.MethodDelete:
		_ = json.NewEncoder(resp).Encode(map[string]any{"returned": w.turn == turnID})
		w.turn = ""
	case w.turn != "":
		resp.WriteHeader(http.StatusConflict)
	default:
		w.turn = fmt.Sprintf("turn-%d", body.Seconds)
		_ = json.NewEncoder(resp).Encode(map[string]any{"turn_id": w.turn})
	}
}

func (w *inboxWrapper) ServeHTTP(resp http.ResponseWriter, req *http.Request) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	if turn, ok := strings.CutPrefix(req.URL.Path, "/api/1.0/sessions/"+inboxCarrierSession+"/typing-turn"); ok {
		w.serveTurn(resp, req, strings.TrimPrefix(turn, "/"))
		return
	}
	if req.URL.Path != "/api/1.0/sessions/"+inboxCarrierSession+"/inbox" {
		resp.WriteHeader(http.StatusTeapot)
		return
	}
	if req.Method == http.MethodGet {
		_ = json.NewEncoder(resp).Encode(map[string]any{"items": w.items})
		return
	}
	var body map[string]any
	_ = json.NewDecoder(req.Body).Decode(&body)
	w.bodies = append(w.bodies, body)
	if w.status != 0 {
		resp.WriteHeader(w.status)
		_, _ = resp.Write([]byte(`{"error":{"message":"no such luck"}}`))
		return
	}
	key, _ := body["answer_id"].(string)
	index, held := w.keys[key]
	if key == "" || !held || w.items[index].State == SessionInboxExpired {
		index = len(w.items)
		text, _ := body["text"].(string)
		w.items = append(w.items, SessionInboxItem{
			ID: fmt.Sprintf("item-%d", index+1), Text: text, State: SessionInboxAccepted,
		})
		w.keys[key] = index
	}
	if w.cutOff {
		panic(http.ErrAbortHandler)
	}
	resp.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(resp).Encode(map[string]any{"item": w.items[index], "deduplicated": held})
}

func (w *inboxWrapper) set(change func(w *inboxWrapper)) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	change(w)
}

func (w *inboxWrapper) texts() []string {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	texts := make([]string, 0, len(w.items))
	for _, item := range w.items {
		texts = append(texts, item.Text)
	}
	return texts
}

// inboxPanes fails the spec when anything is typed.
type inboxPanes struct {
	TabCarrier
	verdict DeliveryVerdict
	newest  string
	// typing counts the turns that are held.
	typing *int
}

func (inboxPanes) TypeIntoPane(context.Context, *PaneDelivery, string, bool) (DeliveryVerdict, string) {
	defer GinkgoRecover()
	Fail("the inbox carrier must never type")
	return "", ""
}

func (p inboxPanes) NewestSession(sessionID string) string {
	if p.newest != "" {
		return p.newest
	}
	return sessionID
}

func (p inboxPanes) AcquireTyping(string) (func(), bool) {
	if *p.typing > 0 {
		return nil, false
	}
	*p.typing++
	return func() { *p.typing-- }, true
}

func (p inboxPanes) Locate(context.Context, *PaneDelivery) (DeliveryVerdict, int, string) {
	return p.verdict, 0, "the pane carrier's reason"
}

type inboxSessions string

func (s inboxSessions) SessionEntry(context.Context, string) (SessionEntry, bool) {
	return SessionEntry{Entrypoint: string(s)}, s != ""
}

type onlySession string

func (s onlySession) SessionEntry(_ context.Context, sessionID string) (SessionEntry, bool) {
	return SessionEntry{Entrypoint: "cli"}, sessionID == string(s)
}

type inboxGuard bool

func (g inboxGuard) DeliveryAnswerStillWaiting(context.Context, *PaneDelivery) bool { return bool(g) }

var _ = Describe("inbox carrier", func() {
	var (
		ctx     context.Context
		wrapper *inboxWrapper
		carrier *inboxCarrier
	)

	build := func(entrypoint string, located DeliveryVerdict) *inboxCarrier {
		server := httptest.NewServer(wrapper)
		DeferCleanup(server.Close)
		built, ok := NewInboxCarrier(
			NewSessionInbox(server.URL), inboxPanes{verdict: located}, inboxSessions(entrypoint),
		).(*inboxCarrier)
		Expect(ok).To(BeTrue())
		return built
	}
	answer := func() *PaneDelivery {
		return &PaneDelivery{
			SessionID: inboxCarrierSession, StoreItemID: "card", AnswerID: "answer-1", AnswerStamp: "2026-12-29T10:00:00Z",
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		wrapper = &inboxWrapper{keys: map[string]int{}}
		carrier = build("cli", DeliveryOK)
	})

	It("addresses a continued session by its newest id while that is a live tab", func() {
		old := answer()
		old.SessionID = "aaaaaaaa-2222-4333-8444-555555555555"
		carrier.TabCarrier = inboxPanes{newest: inboxCarrierSession}
		// The stub answers for one session only, any other path is a teapot.
		verdict, _ := carrier.TypeIntoPane(ctx, old, "yes", false)
		Expect(verdict).To(Equal(DeliveryBusy))
		Expect(wrapper.texts()).To(HaveLen(1))
		Expect(old.SessionID).To(Equal("aaaaaaaa-2222-4333-8444-555555555555"))

		carrier.TabCarrier = inboxPanes{newest: "gone"}
		carrier.sessions = onlySession(inboxCarrierSession)
		verdict, _ = carrier.TypeIntoPane(ctx, answer(), "yes", false)
		Expect(verdict).To(Equal(DeliveryBusy))
		Expect(wrapper.texts()).To(HaveLen(1))
	})

	Context("typing turn for menu keys", func() {
		var typing int

		BeforeEach(func() {
			typing = 0
			carrier.TabCarrier = inboxPanes{typing: &typing}
		})

		It("holds both locks until it is released", func() {
			release, ok := carrier.AcquireTyping(inboxCarrierSession)
			Expect(ok).To(BeTrue())
			Expect(wrapper.turn).To(Equal("turn-60"))
			_, ok = carrier.AcquireTyping(inboxCarrierSession)
			Expect(ok).To(BeFalse())
			release()
			Expect(wrapper.turn).To(BeEmpty())
			Expect(typing).To(BeZero())
		})

		It("is busy while the inbox types, and leaves no lock behind", func() {
			wrapper.turn = "the inbox"
			_, ok := carrier.AcquireTyping(inboxCarrierSession)
			Expect(ok).To(BeFalse())
			Expect(typing).To(BeZero())
		})

		It("is busy when claude-wrapper does not answer", func() {
			carrier.inbox = NewSessionInbox("http://127.0.0.1:1")
			_, ok := carrier.AcquireTyping(inboxCarrierSession)
			Expect(ok).To(BeFalse())
			Expect(typing).To(BeZero())
		})

		It("needs only the own lock for a session the inbox does not know", func() {
			wrapper.status = http.StatusNotFound
			release, ok := carrier.AcquireTyping(inboxCarrierSession)
			Expect(ok).To(BeTrue())
			release()
			Expect(typing).To(BeZero())
		})
	})

	It("posts an answer once and is ok only when the session has it", func() {
		for range 3 {
			// A fresh delivery each time, as after a restart.
			verdict, reason := carrier.TypeIntoPane(ctx, answer(), "yes", false)
			Expect(verdict).To(Equal(DeliveryBusy))
			Expect(reason).To(ContainSubstring("session inbox"))
		}
		Expect(wrapper.texts()).To(Equal([]string{renderBoardAnswerLine(answer(), "yes", false)}))
		Expect(wrapper.bodies[0]).To(HaveKeyWithValue("answer_id", "answer-1"))
		Expect(wrapper.bodies[0]).To(HaveKeyWithValue("expires_in_seconds", BeNumerically("==", 300)))

		wrapper.set(func(w *inboxWrapper) { w.items[0].State = SessionInboxDelivered })
		verdict, _ := carrier.TypeIntoPane(ctx, answer(), "yes", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(wrapper.texts()).To(HaveLen(1))
	})

	It("does not lose or repeat an answer whose response was cut off", func() {
		wrapper.set(func(w *inboxWrapper) { w.cutOff = true })
		verdict, reason := carrier.TypeIntoPane(ctx, answer(), "yes", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(IsWaitingReason(reason)).To(BeTrue(), "an unreachable wrapper spends no attempt")
		wrapper.set(func(w *inboxWrapper) { w.cutOff = false })
		verdict, _ = carrier.TypeIntoPane(ctx, answer(), "yes", false)
		Expect(verdict).To(Equal(DeliveryBusy))
		Expect(wrapper.texts()).To(HaveLen(1))
	})

	It("posts an answer again when it expired unsent", func() {
		_, _ = carrier.TypeIntoPane(ctx, answer(), "yes", false)
		wrapper.set(func(w *inboxWrapper) { w.items[0].State = SessionInboxExpired })
		_, _ = carrier.TypeIntoPane(ctx, answer(), "yes", false)
		Expect(wrapper.texts()).To(HaveLen(2))
	})

	It("reports an unproven answer as uncertain", func() {
		_, _ = carrier.TypeIntoPane(ctx, answer(), "yes", false)
		wrapper.set(func(w *inboxWrapper) {
			w.items[0].State, w.items[0].Reason = SessionInboxUnproven, "Enter was pressed"
		})
		verdict, reason := carrier.TypeIntoPane(ctx, answer(), "yes", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(isUncertainDelivery(reason)).To(BeTrue())
	})

	It("posts no answer that was withdrawn", func() {
		carrier.SetAnswerGuard(inboxGuard(false))
		verdict, _ := carrier.TypeIntoPane(ctx, answer(), "yes", false)
		Expect(verdict).To(Equal(DeliveryBusy))
		Expect(wrapper.texts()).To(BeEmpty())
	})

	It("shortens a long answer and keeps the marker", func() {
		_, _ = carrier.TypeIntoPane(ctx, answer(), strings.Repeat("ä\n", 1500), false)
		line := wrapper.texts()[0]
		Expect(utf8.RuneCountInString(line)).To(BeNumerically("<=", inboxTextLimit))
		Expect(line).To(HavePrefix(deliverPrefix))
		Expect(line).To(HaveSuffix("attention-ask poll card) " + answer().marker()))
	})

	It("hands a wake over once and sends the same wake again when asked again", func() {
		for range 2 {
			verdict, _ := carrier.TypeIntoPane(ctx, &PaneDelivery{SessionID: inboxCarrierSession}, "attention gate: a", true)
			Expect(verdict).To(Equal(DeliveryOK))
		}
		Expect(wrapper.texts()).To(Equal([]string{"attention gate: a", "attention gate: a"}))
	})

	It("finds a wake whose response was cut off", func() {
		wrapper.set(func(w *inboxWrapper) { w.cutOff = true })
		delivery := &PaneDelivery{SessionID: inboxCarrierSession}
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "attention gate: a", true)
		Expect(verdict).To(Equal(DeliveryRetry))
		wrapper.set(func(w *inboxWrapper) { w.cutOff = false })
		// The wake job keeps only the line.
		verdict, _ = carrier.TypeIntoPane(ctx,
			&PaneDelivery{SessionID: inboxCarrierSession, PendingLine: delivery.PendingLine}, "attention gate: a", true)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(wrapper.texts()).To(HaveLen(1))
	})

	It("waits until a command has run", func() {
		delivery := &PaneDelivery{SessionID: inboxCarrierSession}
		for range 2 {
			verdict, _ := carrier.TypeIntoPane(ctx, delivery, "/compact", true)
			Expect(verdict).To(Equal(DeliveryBusy))
		}
		wrapper.set(func(w *inboxWrapper) { w.items[0].State = SessionInboxRan })
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "/compact", true)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(wrapper.texts()).To(Equal([]string{"/compact"}))
	})

	DescribeTable("maps what the wrapper refuses",
		func(status int, verdict DeliveryVerdict, reason string) {
			wrapper.set(func(w *inboxWrapper) { w.status = status })
			got, why := carrier.TypeIntoPane(ctx, answer(), "yes", false)
			Expect(got).To(Equal(verdict))
			Expect(why).To(ContainSubstring(reason))
		},
		Entry("no tab here", http.StatusNotFound, DeliveryNoPane, "no tab session"),
		Entry("a bad text", http.StatusBadRequest, DeliveryRefuse, "no such luck"),
		Entry("a full inbox", http.StatusTooManyRequests, DeliveryRetry, "429"),
		Entry("a broken wrapper", http.StatusInternalServerError, DeliveryRetry, "500"),
	)

	DescribeTable("leaves a session that is no tab to the other arm",
		func(entrypoint string, located DeliveryVerdict, reason string) {
			carrier = build(entrypoint, located)
			verdict, why := carrier.TypeIntoPane(ctx, answer(), "yes", false)
			Expect(verdict).NotTo(Equal(DeliveryOK))
			Expect(why).To(ContainSubstring(reason))
			Expect(wrapper.bodies).To(BeEmpty())
		},
		Entry("headless", "sdk-cli", DeliveryNoPane, "the pane carrier's reason"),
		Entry("headless on a reused terminal", "sdk-cli", DeliveryOK, "no tab session"),
		Entry("not running", "", DeliveryRefuse, "the pane carrier's reason"),
	)
})
