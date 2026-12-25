// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/factory"
	"github.com/bborbe/attention-controller/pkg/windows"
)

// recordingIngestStore is a scripted store that records what the sink asked it
// to do.
type recordingIngestStore struct {
	requests          []pkg.PushRequest
	board             pkg.Items
	closed            []pkg.ItemID
	questionEnded     []pkg.ItemID
	questionEndedReas []pkg.CloseReason
	sessionEnded      []pkg.ItemID
	sessionEndedAt    []*libtime.DateTime
	gateClosed        []pkg.ItemID
	gateClosedReasons []pkg.CloseReason
	pushErr           error
	claim             *pkg.AnswerClaim
}

func (s *recordingIngestStore) Push(
	_ context.Context,
	request pkg.PushRequest,
) (*pkg.Item, error) {
	if s.pushErr != nil {
		return nil, s.pushErr
	}
	s.requests = append(s.requests, request)
	return &pkg.Item{ItemID: pkg.ItemID("store-1")}, nil
}

func (s *recordingIngestStore) ReadBoard(_ context.Context) (pkg.Items, error) {
	return s.board, nil
}

func (s *recordingIngestStore) Close(
	_ context.Context,
	itemID pkg.ItemID,
	_ string,
	_ *pkg.AnsweredClient,
) (*pkg.Item, error) {
	s.closed = append(s.closed, itemID)
	return &pkg.Item{ItemID: itemID}, nil
}

func (s *recordingIngestStore) CloseUndeliveredQuestionEnded(
	_ context.Context,
	itemID pkg.ItemID,
	reason pkg.CloseReason,
	_ *libtime.DateTime,
) (*pkg.Item, error) {
	s.questionEnded = append(s.questionEnded, itemID)
	s.questionEndedReas = append(s.questionEndedReas, reason)
	return &pkg.Item{ItemID: itemID}, nil
}

func (s *recordingIngestStore) CloseWithReason(
	_ context.Context,
	itemID pkg.ItemID,
	reason pkg.CloseReason,
) (*pkg.Item, error) {
	s.gateClosed = append(s.gateClosed, itemID)
	s.gateClosedReasons = append(s.gateClosedReasons, reason)
	return &pkg.Item{ItemID: itemID}, nil
}

func (s *recordingIngestStore) MarkSessionEnded(
	_ context.Context,
	itemID pkg.ItemID,
	at *libtime.DateTime,
) (*pkg.Item, error) {
	s.sessionEnded = append(s.sessionEnded, itemID)
	s.sessionEndedAt = append(s.sessionEndedAt, at)
	return &pkg.Item{ItemID: itemID}, nil
}

func (s *recordingIngestStore) AnswerClaimFor(
	_ context.Context,
	_ pkg.ItemID,
) (*pkg.AnswerClaim, error) {
	return s.claim, nil
}

// fakeGateProber is a scripted wrapper probe.
type fakeGateProber struct {
	state   pkg.WrapperProbeState
	session *pkg.WrapperSession
}

func (p fakeGateProber) Probe(
	_ context.Context,
	_ string,
) (pkg.WrapperProbeState, *pkg.WrapperSession) {
	return p.state, p.session
}

// scriptedGateProber answers each Probe with the next scripted session, then
// repeats the last one — the shape a registration race takes: the first probe
// sees the wrapper before the park for this ask exists, a later one sees it.
type scriptedGateProber struct {
	sessions []*pkg.WrapperSession
	calls    int
}

func (p *scriptedGateProber) Probe(
	_ context.Context,
	_ string,
) (pkg.WrapperProbeState, *pkg.WrapperSession) {
	i := p.calls
	if i >= len(p.sessions) {
		i = len(p.sessions) - 1
	}
	p.calls++
	return pkg.WrapperProbeOK, p.sessions[i]
}

// scriptedSessionRecordStore answers each Get with the next scripted record,
// then repeats the last one — the shape a lagging tab writer takes: the first
// read sees the record before it names the new question, a later one sees it.
type scriptedSessionRecordStore struct {
	records []pkg.SessionRecord
	founds  []bool
	calls   int
}

func (s *scriptedSessionRecordStore) WriteObserved(
	_ context.Context,
	record pkg.SessionRecord,
) (pkg.SessionRecord, error) {
	return record, nil
}

func (s *scriptedSessionRecordStore) Get(
	_ context.Context,
	_ string,
) (pkg.SessionRecord, bool, error) {
	i := s.calls
	if i >= len(s.records) {
		i = len(s.records) - 1
	}
	s.calls++
	return s.records[i], s.founds[i], nil
}

func (s *scriptedSessionRecordStore) List(
	_ context.Context,
) (pkg.SessionRecords, error) {
	return nil, nil
}

var _ = Describe("StoreEventSink", func() {
	var ctx context.Context
	var store *recordingIngestStore

	record := func(kind string, detail string, raw string) pkg.EventIngestRecord {
		ts := float64(1700000000)
		return pkg.EventIngestRecord{
			ItemID:    "iid-1",
			SessionID: "sid-1",
			Kind:      kind,
			TS:        &ts,
			Open:      true,
			Detail:    detail,
			Raw:       []byte(raw),
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		store = &recordingIngestStore{}
	})

	It("maps a permission record onto the store schema", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record("permission", "run rm -rf", `{}`))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		request := store.requests[0]
		Expect(request.ProducerID).To(Equal(pkg.ProducerID("sid-1")))
		Expect(request.ProducerKind).To(Equal(pkg.SessionProducerKind))
		Expect(request.ProvenanceClass).To(Equal(pkg.ProvenanceClass("hook")))
		Expect(request.LivenessRef).To(Equal(pkg.LivenessRef("session:sid-1")))
		Expect(request.DedupKey).To(Equal(pkg.DedupKey("iid-1")))
		Expect(request.InterruptClass).To(Equal(pkg.InterruptClass("approve")))
		Expect(request.AnswerMechanism).To(Equal(pkg.AnswerMechanism("permission")))
		Expect(request.Payload).To(Equal(pkg.Payload("run rm -rf")))
		Expect(request.AskedAt).NotTo(BeNil())
	})

	It("binds a permission card's expiry to its park deadline", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record("permission", "run rm -rf", `{}`))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		request := store.requests[0]
		Expect(request.AskedAt).NotTo(BeNil())
		Expect(request.ExpiresAt).NotTo(BeNil(),
			"a permission card must not carry the store's 24 h default — it outlives its park")
		want := request.AskedAt.Add(libtime.Duration(windows.Default.HeadlessPark()))
		Expect(request.ExpiresAt.Time().Equal(want.Time())).To(BeTrue(),
			"the card must expire at its park deadline, not ~24 h later")
	})

	It("leaves a question card's expiry to the store default", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record("question", "which option?", `{}`))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].ExpiresAt).To(BeNil(),
			"a question's park is the child tool's own hold, not the wrapper timeout")
	})

	It("binds a permission card to the wrapper's pending request at creation", func() {
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(fakeGateProber{
				state:   pkg.WrapperProbeOK,
				session: &pkg.WrapperSession{Question: &pkg.WrapperQuestion{RequestID: "req-42"}},
			}),
		)

		Expect(sink.Open(ctx, record("permission", "run rm -rf", `{}`))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-42"),
			"the card must carry the gate it is about from creation, not from delivery")
	})

	It("leaves a permission card unbound when the wrapper holds no pending question", func() {
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK}),
		)

		Expect(sink.Open(ctx, record("permission", "run rm -rf", `{}`))).To(Succeed())

		Expect(store.requests[0].RequestID).To(BeEmpty())
	})

	// The ask time every binding spec is written against. A park is legitimate
	// only when it was registered around it.
	const askUnix = 1700000000

	permissionAt := func(toolUseID string, detail string) pkg.EventIngestRecord {
		ts := float64(askUnix)
		return pkg.EventIngestRecord{
			ItemID:    "iid-1",
			SessionID: "sid-1",
			Kind:      "permission",
			TS:        &ts,
			Open:      true,
			Detail:    detail,
			ToolUseID: toolUseID,
			Raw:       []byte(`{}`),
		}
	}

	parked := func(requestID string, toolName string, toolUseID string, offset time.Duration) pkg.WrapperSession {
		return pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   requestID,
			ToolName:    toolName,
			ToolUseID:   toolUseID,
			RequestedAt: time.Unix(askUnix, 0).Add(offset),
		}}
	}

	bind := func(rec pkg.EventIngestRecord, session pkg.WrapperSession) pkg.PushRequest {
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(fakeGateProber{
				state:   pkg.WrapperProbeOK,
				session: &session,
			}),
		)
		Expect(sink.Open(ctx, rec)).To(Succeed())
		Expect(store.requests).To(HaveLen(1))
		return store.requests[0]
	}

	It("binds when the event and the park name the SAME tool call", func() {
		req := bind(
			permissionAt("tu-1", "Bash: ls"),
			parked("req-42", "Bash", "tu-1", time.Second),
		)
		Expect(req.RequestID).To(Equal("req-42"))
	})

	It("leaves the card unbound when the wrapper holds a DIFFERENT tool call", func() {
		req := bind(
			permissionAt("tu-1", "Bash: ls"),
			parked("req-42", "Bash", "tu-2", time.Second),
		)
		Expect(req.RequestID).To(BeEmpty(),
			"a mismatched tool_use_id is a definite mismatch — never bind to the current park")
	})

	It("leaves the card unbound when the park was registered for a LATER gate", func() {
		// The late-consumed-event race: event A is read while gate B is parked.
		// Binding A's card to B is the mis-delivery the creation-time binding
		// exists to prevent.
		req := bind(
			permissionAt("", "Bash: ls"),
			parked("req-42", "Bash", "", 2*time.Minute),
		)
		Expect(req.RequestID).To(BeEmpty())
	})

	It("leaves the card unbound when the park predates the ask", func() {
		req := bind(
			permissionAt("", "Bash: ls"),
			parked("req-42", "Bash", "", -2*time.Minute),
		)
		Expect(req.RequestID).To(BeEmpty())
	})

	It("leaves the card unbound when the park is about another tool", func() {
		req := bind(
			permissionAt("", "Bash: ls"),
			parked("req-42", "Read", "", time.Second),
		)
		Expect(req.RequestID).To(BeEmpty())
	})

	It("binds on the ask-time window when the line carries no tool_use_id", func() {
		req := bind(
			permissionAt("", "Bash: ls"),
			parked("req-42", "Bash", "", time.Second),
		)
		Expect(req.RequestID).To(Equal("req-42"),
			"a hook that does not forward tool_use_id must still bind its own ask")
	})

	It("leaves the card unbound when the event carries no ask time", func() {
		rec := permissionAt("tu-1", "Bash: ls")
		rec.TS = nil
		req := bind(rec, parked("req-42", "Bash", "tu-1", time.Second))
		Expect(req.RequestID).To(BeEmpty())
	})

	It("carries the harness tool_use_id as the question id at creation", func() {
		req := bind(
			permissionAt("tu-1", "Bash: ls"),
			parked("req-42", "Bash", "tu-1", time.Second),
		)
		Expect(req.QuestionID).To(Equal("tu-1"),
			"the card must carry the record's question.id from creation, not learn it at answer time")
	})

	It("carries the question id from a hook line alone, with no wrapper park", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		rec := permissionAt("tu-1", "Bash: ls")
		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(store.requests[0].QuestionID).To(Equal("tu-1"),
			"the hook line's own tool_use_id is the same value the record derives its id from")
	})

	It("carries the question id on a choice card", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		rec := record("question", "which one?", `{}`)
		rec.ToolUseID = "tu-ask"
		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(store.requests[0].QuestionID).To(Equal("tu-ask"),
			"an AskUserQuestion card's question id is its own tool call, not a permission gate")
	})

	It("fills the question id from the park when the hook line carried none", func() {
		// ⚠️ The hook line must carry NO id for this to test anything: with an id
		// on both sides the two values are equal by the guard, so an assertion on
		// the result could not tell the park's value from the hook line's.
		req := bind(
			permissionAt("", "Bash: ls"),
			parked("req-42", "Bash", "tu-park", time.Second),
		)
		Expect(req.QuestionID).To(Equal("tu-park"),
			"the park's tool_use_id is the value the record's question.id derives from")
	})

	It("re-probes a fresh permission ask whose park registers after the first probe", func() {
		// ⚠️ The registration race: the harness emits the PermissionRequest hook
		// event before the child calls the wrapper's permission tool, so the
		// ingest can probe while the wrapper still holds the PREVIOUS park (or no
		// question yet). The card's question id is stamped only at creation, so a
		// miss here leaves it empty for the card's whole life.
		now := time.Now()
		ts := float64(now.Unix())
		rec := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "permission",
			TS: &ts, Open: true, Detail: "Bash: ls", Raw: []byte(`{}`),
		}
		previous := &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-old",
			ToolName:    "Bash",
			ToolUseID:   "tu-old",
			RequestedAt: now.Add(-5 * time.Minute),
			Input:       json.RawMessage(`{"command":"ls"}`),
		}}
		current := &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-new",
			ToolName:    "Bash",
			ToolUseID:   "tu-new",
			RequestedAt: now.Add(200 * time.Millisecond),
			Input:       json.RawMessage(`{"command":"ls"}`),
		}}
		prober := &scriptedGateProber{sessions: []*pkg.WrapperSession{previous, current}}
		sink := pkg.NewStoreEventSink(store, nil, pkg.WithEventIngestGateProber(prober))

		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(prober.calls).To(BeNumerically(">=", 2),
			"the bind must re-probe instead of creating an unbound card on the first miss")
		Expect(store.requests[0].RequestID).To(Equal("req-new"))
		Expect(store.requests[0].QuestionID).To(Equal("tu-new"),
			"the card carries the park's tool_use_id from creation even when the park registered after the first probe")
	})

	It("re-probes when the wrapper holds no question yet", func() {
		now := time.Now()
		ts := float64(now.Unix())
		rec := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "permission",
			TS: &ts, Open: true, Detail: "Bash: ls", Raw: []byte(`{}`),
		}
		empty := &pkg.WrapperSession{}
		current := &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-new",
			ToolName:    "Bash",
			ToolUseID:   "tu-new",
			RequestedAt: now.Add(100 * time.Millisecond),
			Input:       json.RawMessage(`{"command":"ls"}`),
		}}
		prober := &scriptedGateProber{sessions: []*pkg.WrapperSession{empty, current}}
		sink := pkg.NewStoreEventSink(store, nil, pkg.WithEventIngestGateProber(prober))

		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(prober.calls).To(BeNumerically(">=", 2))
		Expect(store.requests[0].QuestionID).To(Equal("tu-new"))
	})

	It("does not re-probe a park miss on an ask older than the retry window", func() {
		// A late event belongs to a park that is already gone; the bind must probe
		// once and return instead of holding the ingest loop for the retry window.
		prober := &scriptedGateProber{sessions: []*pkg.WrapperSession{
			{Question: &pkg.WrapperQuestion{
				RequestID: "req-old", ToolName: "Bash", ToolUseID: "tu-old",
				RequestedAt: time.Unix(askUnix, 0).Add(-5 * time.Minute),
			}},
			{Question: &pkg.WrapperQuestion{
				RequestID: "req-new", ToolName: "Bash", ToolUseID: "tu-new",
				RequestedAt: time.Unix(askUnix, 0).Add(time.Second),
			}},
		}}
		sink := pkg.NewStoreEventSink(store, nil, pkg.WithEventIngestGateProber(prober))

		Expect(sink.Open(ctx, permissionAt("", "Bash: ls"))).To(Succeed())

		Expect(
			prober.calls,
		).To(Equal(1), "an ask older than the retry window has no park to wait for")
		Expect(store.requests[0].QuestionID).To(BeEmpty())
	})

	It("re-probes a permission ask ingested seconds after it was asked", func() {
		// ⚠️ The ingest tick can consume a permission event 2–3 s after the ask
		// (measured 2026-12-21: every headless permission card with an empty
		// `question_id` was created 2.1–3.2 s after its ask), and the wrapper's
		// park can trail the ask by up to gateAskLag. With the probe deadline as
		// the age bound the retry had already expired when such an event arrived.
		now := time.Now()
		ts := float64(now.Add(-10 * time.Second).Unix())
		rec := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "permission",
			TS: &ts, Open: true, Detail: "Bash: ls", Raw: []byte(`{}`),
		}
		previous := &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-old",
			ToolName:    "Bash",
			ToolUseID:   "tu-old",
			RequestedAt: now.Add(-5 * time.Minute),
			Input:       json.RawMessage(`{"command":"ls"}`),
		}}
		current := &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-new",
			ToolName:    "Bash",
			ToolUseID:   "tu-new",
			RequestedAt: time.Unix(int64(ts), 0).Add(8 * time.Second),
			Input:       json.RawMessage(`{"command":"ls"}`),
		}}
		prober := &scriptedGateProber{sessions: []*pkg.WrapperSession{previous, current}}
		sink := pkg.NewStoreEventSink(store, nil, pkg.WithEventIngestGateProber(prober))

		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(prober.calls).To(BeNumerically(">=", 2),
			"an event consumed seconds after the ask must still re-probe: the park trails the ask by up to gateAskLag")
		Expect(store.requests[0].RequestID).To(Equal("req-new"))
		Expect(store.requests[0].QuestionID).To(Equal("tu-new"))
	})

	It("synthesises a closer's question id from the open line's ts", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		rec := record("question", "👤 You: pick — 1. go · 2. stop", `{}`)
		rec.Event = "Stop"
		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(store.requests[0].QuestionID).To(Equal("sid-1:closer:1700000000.000000"),
			"a closer's id is <session_id>:closer:<turn-key>, the same value the session record carries")
	})

	It("leaves the question id empty for a closer record with no ts", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		rec := record("question", "👤 You: pick — 1. go · 2. stop", `{}`)
		rec.Event = "Stop"
		rec.TS = nil
		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(store.requests[0].QuestionID).To(BeEmpty(),
			"without a ts there is no turn key to synthesise the closer id from")
	})

	tabRecord := func(question *pkg.SessionRecordQuestion, closed *pkg.SessionRecordClosed) pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID:   "sid-1",
			SessionType: pkg.TabSessionRecordSessionType,
			Question:    question,
			Closed:      closed,
		}
	}
	openedAt := func(offset time.Duration) *libtime.DateTime {
		at := libtime.DateTime(time.Unix(askUnix, 0).Add(offset))
		return &at
	}
	recordSink := func(rec pkg.SessionRecord) pkg.EventIngestSink {
		recordStore := &mocks.SessionRecordStore{}
		recordStore.GetReturns(rec, true, nil)
		return pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionRecordReader(recordStore),
		)
	}

	It("stamps a tab permission card's question id from the record's open question", func() {
		sink := recordSink(tabRecord(
			&pkg.SessionRecordQuestion{
				ID:       "iid-1",
				Kind:     "permission",
				OpenedAt: openedAt(0),
			},
			nil,
		))

		Expect(sink.Open(ctx, record("permission", "Bash: ls", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(Equal("iid-1"),
			"a tab session has no wrapper park to probe; the session record carries its question id — the open line's own item id, which is this event's ItemID")
	})

	It("stamps a tab choice card's question id from the record's open question", func() {
		sink := recordSink(tabRecord(
			&pkg.SessionRecordQuestion{
				ID:       "iid-1",
				Kind:     "question",
				OpenedAt: openedAt(0),
			},
			nil,
		))

		Expect(sink.Open(ctx, record("question", "which one?", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(Equal("iid-1"))
	})

	It("does not lend a later question's id to an earlier tab card", func() {
		sink := recordSink(tabRecord(
			&pkg.SessionRecordQuestion{
				ID:       "rec-q-later",
				Kind:     "question",
				OpenedAt: openedAt(3 * time.Second),
			},
			nil,
		))

		Expect(sink.Open(ctx, record("question", "which one?", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(BeEmpty(),
			"the record moved on to a later question opened 3 s after the ask; its id is not this card's")
	})

	It("does not lend an earlier question's id to a later tab card", func() {
		sink := recordSink(tabRecord(
			&pkg.SessionRecordQuestion{
				ID:       "rec-q-earlier",
				Kind:     "permission",
				OpenedAt: openedAt(-time.Second),
			},
			nil,
		))

		Expect(sink.Open(ctx, record("permission", "Bash: ls", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(BeEmpty(),
			"a lagging record that still shows the previous question lends nothing")
	})

	It("stamps a tab card from the record's closed question when it is this event's item", func() {
		sink := recordSink(
			tabRecord(nil, &pkg.SessionRecordClosed{QuestionID: "iid-1", By: "pane"}),
		)

		Expect(sink.Open(ctx, record("permission", "Bash: ls", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(Equal("iid-1"))
	})

	It("does not lend a stale closed question id to a later tab card", func() {
		sink := recordSink(
			tabRecord(nil, &pkg.SessionRecordClosed{QuestionID: "rec-q-stale", By: "pane"}),
		)

		Expect(sink.Open(ctx, record("permission", "Bash: ls", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(BeEmpty(),
			"the record's closed question is an earlier question, not this event's item")
	})

	It("stamps the closed question when the record carries a kind none question", func() {
		sink := recordSink(tabRecord(
			&pkg.SessionRecordQuestion{Kind: pkg.NoSessionRecordQuestionKind},
			&pkg.SessionRecordClosed{QuestionID: "iid-1", By: "pane"},
		))

		Expect(sink.Open(ctx, record("permission", "Bash: ls", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(Equal("iid-1"),
			"a question object with kind none is not an open question; the closed question still stamps")
	})

	It("leaves the question id empty when the record lookup fails", func() {
		recordStore := &mocks.SessionRecordStore{}
		recordStore.GetReturns(pkg.SessionRecord{}, false, fmt.Errorf("record store down"))
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionRecordReader(recordStore),
		)

		Expect(sink.Open(ctx, record("permission", "Bash: ls", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(BeEmpty(),
			"a failed lookup must not fail the ingest and must not guess an id")
	})

	It("leaves the question id empty when the session has no record", func() {
		recordStore := &mocks.SessionRecordStore{}
		recordStore.GetReturns(pkg.SessionRecord{}, false, nil)
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionRecordReader(recordStore),
		)

		Expect(sink.Open(ctx, record("permission", "Bash: ls", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(BeEmpty(),
			"no record means no id to stamp; the card stays open with an empty question_id")
	})

	It("does not use the record fallback for a headless session", func() {
		rec := tabRecord(
			&pkg.SessionRecordQuestion{
				ID:       "iid-1",
				Kind:     "permission",
				OpenedAt: openedAt(0),
			},
			nil,
		)
		rec.SessionType = pkg.HeadlessSessionRecordSessionType
		sink := recordSink(rec)

		Expect(sink.Open(ctx, record("permission", "Bash: ls", `{}`))).To(Succeed())

		Expect(store.requests[0].QuestionID).To(BeEmpty(),
			"a headless card binds through the wrapper park; a stale record must not lend an id")
	})

	It("re-reads the tab record when it has not yet named the event's item", func() {
		// ⚠️ The tab record is written by its own writer on a 500 ms poll, so at
		// card creation it can still show the PREVIOUS question (measured
		// 2026-12-21: tab AskUserQuestion cards created 0.13–1.2 s after the hook
		// event while the record lagged — 6 of the 15 mismatches in the 24 h
		// reading). The bind must re-read instead of leaving the card unbound.
		now := time.Now()
		ts := float64(now.Unix())
		rec := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question",
			TS: &ts, Open: true, Detail: "which one?", Raw: []byte(`{}`),
		}
		laggingAt := libtime.DateTime(now.Add(-time.Second))
		caughtUpAt := libtime.DateTime(now)
		lagging := tabRecord(
			&pkg.SessionRecordQuestion{ID: "rec-q-earlier", Kind: "question", OpenedAt: &laggingAt},
			nil,
		)
		caughtUp := tabRecord(
			&pkg.SessionRecordQuestion{ID: "iid-1", Kind: "question", OpenedAt: &caughtUpAt},
			nil,
		)
		recordStore := &scriptedSessionRecordStore{
			records: []pkg.SessionRecord{lagging, caughtUp},
			founds:  []bool{true, true},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionRecordReader(recordStore),
		)

		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(recordStore.calls).To(BeNumerically(">=", 2),
			"the bind must re-read a lagging tab record instead of leaving the card unbound")
		Expect(store.requests[0].QuestionID).To(Equal("iid-1"))
	})

	It("does not re-read a tab record that already names a later question", func() {
		now := time.Now()
		ts := float64(now.Unix())
		rec := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question",
			TS: &ts, Open: true, Detail: "which one?", Raw: []byte(`{}`),
		}
		laterAt := libtime.DateTime(now.Add(3 * time.Second))
		later := tabRecord(
			&pkg.SessionRecordQuestion{ID: "rec-q-later", Kind: "question", OpenedAt: &laterAt},
			nil,
		)
		recordStore := &scriptedSessionRecordStore{
			records: []pkg.SessionRecord{later},
			founds:  []bool{true},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionRecordReader(recordStore),
		)

		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(recordStore.calls).To(Equal(1),
			"a record already showing a later question is not lag; waiting cannot make it name this item")
		Expect(store.requests[0].QuestionID).To(BeEmpty())
	})

	It("re-reads when the record's question opened earlier in the ask's own second", func() {
		// ⚠️ The ask timestamp is float seconds; truncating it to a whole second
		// made a question opened earlier in the same second read as "after the
		// ask" and stopped the retry before the lag cleared.
		now := time.Now()
		ask := now.Add(-200 * time.Millisecond)
		ts := float64(ask.UnixNano()) / float64(time.Second)
		rec := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question",
			TS: &ts, Open: true, Detail: "which one?", Raw: []byte(`{}`),
		}
		earlierAt := libtime.DateTime(ask.Add(-100 * time.Millisecond))
		caughtUpAt := libtime.DateTime(now)
		lagging := tabRecord(
			&pkg.SessionRecordQuestion{ID: "rec-q-earlier", Kind: "question", OpenedAt: &earlierAt},
			nil,
		)
		caughtUp := tabRecord(
			&pkg.SessionRecordQuestion{ID: "iid-1", Kind: "question", OpenedAt: &caughtUpAt},
			nil,
		)
		recordStore := &scriptedSessionRecordStore{
			records: []pkg.SessionRecord{lagging, caughtUp},
			founds:  []bool{true, true},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionRecordReader(recordStore),
		)

		Expect(sink.Open(ctx, rec)).To(Succeed())

		Expect(recordStore.calls).To(BeNumerically(">=", 2),
			"a question opened earlier in the ask's own second is lag, not a later question")
		Expect(store.requests[0].QuestionID).To(Equal("iid-1"))
	})

	It("stamps the wrapper's own statement of the session mode", func() {
		session := parked("req-42", "Bash", "", time.Second)
		session.Mode = "headless"
		req := bind(permissionAt("", "Bash: ls"), session)
		Expect(req.WorkerMode).To(Equal(pkg.HeadlessWorkerMode),
			"the mode is a declaration, not a guess from the pane")
	})

	It(
		"leaves the mode undeclared when the wrapper reports a value the store does not know",
		func() {
			session := parked("req-42", "Bash", "", time.Second)
			session.Mode = "something-new"
			req := bind(permissionAt("", "Bash: ls"), session)
			Expect(req.WorkerMode).To(BeEmpty())
		},
	)

	It("maps a question record to the message mechanism", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record("question", "which one?", `{}`))).To(Succeed())

		Expect(store.requests[0].InterruptClass).To(Equal(pkg.InterruptClass("pick")))
		Expect(store.requests[0].AnswerMechanism).To(Equal(pkg.AnswerMechanism("message")))
	})

	It("uses the injected producer-kind resolver for a closer question", func() {
		resolve := func(_ context.Context, _ string) pkg.ProducerKind {
			return pkg.ManagerProducerKind
		}
		sink := pkg.NewStoreEventSink(store, resolve)

		Expect(sink.Open(ctx, record("question", "which one?", `{}`))).To(Succeed())

		Expect(store.requests[0].ProducerKind).To(Equal(pkg.ManagerProducerKind))
	})

	It("keeps a permission record at session kind whatever the resolver says", func() {
		// ⚠️ Permission gates are tiered by the permission-tier classifier, and
		// relabelling a manager's gate `manager` would surface it in the board's
		// manager-only default view — a class this change does not own.
		resolve := func(_ context.Context, _ string) pkg.ProducerKind {
			return pkg.ManagerProducerKind
		}
		sink := pkg.NewStoreEventSink(store, resolve)

		Expect(sink.Open(ctx, record("permission", "d", `{}`))).To(Succeed())

		Expect(store.requests[0].ProducerKind).To(Equal(pkg.SessionProducerKind))
	})

	It("truncates an oversized payload", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record("permission", strings.Repeat("x", 2500), `{}`))).To(Succeed())

		Expect([]rune(string(store.requests[0].Payload))).To(HaveLen(2000))
	})

	It("forwards the hook's context and options verbatim", func() {
		raw := `{"context":"allow editing the repo","options":[{"label":"Allow","value":"allow"}]}`
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record("permission", "d", raw))).To(Succeed())

		Expect(store.requests[0].Context).To(Equal(pkg.ItemContext("allow editing the repo")))
		Expect(store.requests[0].Options).To(HaveLen(1))
		Expect(store.requests[0].Options[0].Label).To(Equal("Allow"))
	})

	It("forwards the hook's tool name so the menu arm can require proof of a menu", func() {
		// ⚠️ Without this the store cannot tell a single-question AskUserQuestion
		// (a menu to type into) from a `Stop` closer that carries options for
		// rendering only, and the menu arm fails every closer after 15 cycles.
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record(
			"question",
			"which one?",
			`{"tool_name":"AskUserQuestion","options":[{"label":"A"}]}`,
		))).To(Succeed())

		Expect(store.requests[0].AskTool).To(Equal("AskUserQuestion"))
	})

	It("leaves the tool name empty when the record carries none", func() {
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record("question", "👤 You: pick — 1. X · 2. Y", `{}`))).To(Succeed())

		Expect(store.requests[0].AskTool).To(BeEmpty())
	})

	It("closes the open item whose dedup key matches", func() {
		store.board = pkg.Items{
			{ItemID: "store-9", DedupKey: pkg.DedupKey("iid-1")},
		}
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Close(ctx, record("permission", "d", `{}`))).To(Succeed())

		Expect(store.closed).To(Equal([]pkg.ItemID{"store-9"}))
	})

	// ⚠️ A held card — open with answered_at set — whose gate CLEARS is a
	// question that ended with an answer still undelivered: the hold has no
	// menu left to type into, so the close event retires it as undelivered with
	// the answer preserved (measured 2026-12-16 on item 7fb12c2e…), not skipped.
	It("closes a held card as undelivered when its gate clears", func() {
		answeredAt := libtime.DateTime(time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC))
		store.board = pkg.Items{
			{
				ItemID:     "store-9",
				DedupKey:   pkg.DedupKey("iid-1"),
				State:      pkg.OpenState,
				AnsweredAt: &answeredAt,
			},
		}
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Close(ctx, record("permission", "d", `{}`))).To(Succeed())

		Expect(store.closed).To(BeEmpty())
		Expect(store.questionEnded).To(Equal([]pkg.ItemID{"store-9"}))
		Expect(store.questionEndedReas).To(Equal([]pkg.CloseReason{pkg.QuestionClosedCloseReason}))
	})

	// ⚠️ A pointer-ready held card belongs to the Stop-hook pointer route: the
	// turn that ended the question is exactly when the hook runs, and the
	// reconciler keeps the card open (heldCardCloseAction) and bounds it with
	// the 2 h pointer fallback. This close path is the second closer and used to
	// close the card on the hook's close record, racing the pointer the hook had
	// already claimed (measured 2026-12-25 on item 0373809b: the hook pointed
	// and claimed at 09:36:26, this close landed 09:36:34 and the session's poll
	// at 09:36:34.87 still read the answer — the card was recorded lost and a
	// false notice raised).
	pointerReadyItem := func() pkg.Item {
		answeredAt := libtime.DateTime(time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC))
		return pkg.Item{
			ItemID:          "store-9",
			DedupKey:        pkg.DedupKey("iid-1"),
			State:           pkg.OpenState,
			AnsweredAt:      &answeredAt,
			AnswerID:        pkg.AnswerID("answer-1"),
			QuestionID:      "sid-1:closer:1700000000.000000",
			AnswerMechanism: pkg.AnswerMechanism("message"),
		}
	}
	closeRec := func() pkg.EventIngestRecord {
		ts := float64(1700000000)
		return pkg.EventIngestRecord{
			ItemID:    "iid-1",
			SessionID: "sid-1",
			Kind:      "question",
			TS:        &ts,
			Detail:    "👤 You: pick — 1. go · 2. stop",
			Raw:       []byte(`{}`),
		}
	}
	sinkWithRecord := func(rec pkg.SessionRecord) pkg.EventIngestSink {
		recordStore := &mocks.SessionRecordStore{}
		recordStore.GetReturns(rec, true, nil)
		return pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionRecordReader(recordStore),
			pkg.WithEventIngestSessionRecordProjector(
				pkg.NewSessionRecordProjector(
					libtime.NewCurrentDateTime(),
					libtime.Duration(60*time.Second),
				),
			),
		)
	}
	liveRecord := func(closed *pkg.SessionRecordClosed) pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID:   "sid-1",
			SessionType: pkg.TabSessionRecordSessionType,
			Closed:      closed,
			ObservedAt:  libtime.DateTime(time.Now()),
		}
	}

	It("keeps a pointer-ready held card open when the turn ended the question", func() {
		store.board = pkg.Items{pointerReadyItem()}
		sink := sinkWithRecord(liveRecord(&pkg.SessionRecordClosed{
			QuestionID: "sid-1:closer:1700000000.000000",
			By:         "replaced",
		}))

		Expect(sink.Close(ctx, closeRec())).To(Succeed())

		Expect(store.questionEnded).To(BeEmpty(),
			"the Stop-hook pointer delivers a held answer whose turn ended the question; closing it here races the hook")
		Expect(store.closed).To(BeEmpty())
	})

	It("leaves a moved-on pointer-ready card to the reconciler", func() {
		store.board = pkg.Items{pointerReadyItem()}
		sink := sinkWithRecord(liveRecord(&pkg.SessionRecordClosed{
			QuestionID: "sid-1:closer:1700000000.000000",
			By:         "moved-on",
		}))

		Expect(sink.Close(ctx, closeRec())).To(Succeed())

		Expect(store.questionEnded).To(BeEmpty(),
			"the reconciler closes a moved-on pointer-ready card with the moved_on reason; a question_closed close here would drop the reason")
	})

	It("keeps a held card open while a live answer claim exists", func() {
		item := pointerReadyItem()
		item.WorkerMode = pkg.HeadlessWorkerMode // not pointer-ready: the claim alone keeps it open
		store.board = pkg.Items{item}
		store.claim = &pkg.AnswerClaim{
			ItemID:         item.ItemID,
			AnswerID:       item.AnswerID,
			SessionID:      "sid-1",
			ClaimToken:     "claim-token",
			LeaseExpiresAt: libtime.DateTime(time.Now().Add(time.Minute)),
		}
		sink := sinkWithRecord(liveRecord(nil))

		Expect(sink.Close(ctx, closeRec())).To(Succeed())

		Expect(store.questionEnded).To(BeEmpty(),
			"the hook claims before it points; the session may be polling the answer right now")
	})

	It("closes a held card whose answer claim lease expired", func() {
		item := pointerReadyItem()
		item.WorkerMode = pkg.HeadlessWorkerMode
		store.board = pkg.Items{item}
		store.claim = &pkg.AnswerClaim{
			ItemID:         item.ItemID,
			AnswerID:       item.AnswerID,
			SessionID:      "sid-1",
			ClaimToken:     "claim-token",
			LeaseExpiresAt: libtime.DateTime(time.Now().Add(-time.Minute)),
		}
		sink := sinkWithRecord(liveRecord(nil))

		Expect(sink.Close(ctx, closeRec())).To(Succeed())

		Expect(store.questionEnded).To(Equal([]pkg.ItemID{"store-9"}))
	})

	It("still closes a pointer-ready held card when the session record is not live", func() {
		store.board = pkg.Items{pointerReadyItem()}
		rec := liveRecord(nil)
		rec.ObservedAt = libtime.DateTime(time.Now().Add(-time.Hour))
		sink := sinkWithRecord(rec)

		Expect(sink.Close(ctx, closeRec())).To(Succeed())

		Expect(store.questionEnded).To(Equal([]pkg.ItemID{"store-9"}),
			"without a live record the pointer hook cannot point, so the close applies as before")
	})

	It("still closes a held card that is not pointer-ready", func() {
		item := pointerReadyItem()
		item.AnswerID = ""
		store.board = pkg.Items{item}
		sink := sinkWithRecord(liveRecord(&pkg.SessionRecordClosed{
			QuestionID: item.QuestionID,
			By:         "replaced",
		}))

		Expect(sink.Close(ctx, closeRec())).To(Succeed())

		Expect(store.questionEnded).To(Equal([]pkg.ItemID{"store-9"}))
	})

	It("is a no-op when no open item matches", func() {
		store.board = pkg.Items{
			{ItemID: "store-9", DedupKey: pkg.DedupKey("other")},
		}
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Close(ctx, record("permission", "d", `{}`))).To(Succeed())

		Expect(store.closed).To(BeEmpty())
	})

	It("returns the push error so the ingest can retry", func() {
		store.pushErr = fmt.Errorf("store down")
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, record("permission", "d", `{}`))).NotTo(Succeed())
	})
})

var _ = Describe("StoreEventSink pane-less question suppression", func() {
	var ctx context.Context
	var store *recordingIngestStore
	var ledger *mocks.SessionLedgerStore
	var stateDir string

	question := func(sessionID string) pkg.EventIngestRecord {
		ts := float64(1700000000)
		return pkg.EventIngestRecord{
			ItemID:    "iid-1",
			SessionID: sessionID,
			Kind:      "question",
			TS:        &ts,
			Open:      true,
			Detail:    "pick — 1. Postgres · 2. SQLite",
			Raw:       []byte(`{}`),
		}
	}

	readLines := func(path string) []map[string]any {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		lines := []map[string]any{}
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			var value map[string]any
			Expect(json.Unmarshal([]byte(line), &value)).To(Succeed())
			lines = append(lines, value)
		}
		return lines
	}

	BeforeEach(func() {
		ctx = context.Background()
		store = &recordingIngestStore{}
		ledger = &mocks.SessionLedgerStore{}
		stateDir = GinkgoT().TempDir()
	})

	It("does not publish a question card for a producer with no pane", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		sink := pkg.NewStoreEventSink(
			store, nil, pkg.WithEventIngestSessionLedger(ledger, stateDir),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(BeEmpty())
		lines := readLines(filepath.Join(stateDir, "suppressed.jsonl"))
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]["session_id"]).To(Equal("sid-1"))
		Expect(lines[0]["closer"]).To(Equal("pick — 1. Postgres · 2. SQLite"))
		Expect(lines[0]["reason"]).To(Equal("producer has no pane"))
	})

	It(
		"publishes a wrapper-held pane-less question card as a permission card bound to its park",
		func() {
			ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
			park := &pkg.WrapperSession{
				Question: &pkg.WrapperQuestion{
					RequestID: "req-q",
					Kind:      "question",
					ToolName:  "AskUserQuestion",
					Input: json.RawMessage(
						`{"questions":[{"question":"pick — 1. Postgres · 2. SQLite"}]}`,
					),
					RequestedAt: time.Unix(1700000000, 0),
				},
			}
			sink := pkg.NewStoreEventSink(
				store,
				nil,
				pkg.WithEventIngestSessionLedger(ledger, stateDir),
				pkg.WithEventIngestGateProber(
					fakeGateProber{state: pkg.WrapperProbeOK, session: park},
				),
			)

			Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

			Expect(store.requests).To(HaveLen(1))
			request := store.requests[0]
			Expect(request.AnswerMechanism).To(Equal(pkg.PermissionAnswerMechanism))
			Expect(request.RequestID).To(Equal("req-q"))
			Expect(request.AskTool).To(Equal(pkg.AskUserQuestionTool),
				"the question card must always name the tool the routing and delivery arms key on")
			Expect(request.Payload).To(Equal(pkg.Payload(
				"AskUserQuestion: pick — 1. Postgres · 2. SQLite")),
				"the payload carries the AskUserQuestion tool prefix so the permission-tier "+
					"classifier reads manager tier instead of refusing the answer as operator tier")
			Expect(request.Options).To(BeEmpty(),
				"a permission item cannot carry options — the store refuses the whole card")
			Expect(request.Questions).To(BeEmpty())
			Expect(filepath.Join(stateDir, "suppressed.jsonl")).NotTo(BeAnExistingFile())
		},
	)

	It("binds a multi-question park to the newline-joined detail the Go writer produces", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-multi",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(`{"questions":[` +
					`{"question":"pick — 1. Postgres · 2. SQLite","header":"DB"},` +
					`{"question":"second question?","header":"Other"}]}`),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail: "pick — 1. Postgres · 2. SQLite\nsecond question?",
			Raw:    []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-multi"))
	})

	It("binds a multi-question park to the first-question detail the Python hook writes", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-multi-first",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(`{"questions":[` +
					`{"question":"pick — 1. Postgres · 2. SQLite","header":"DB"},` +
					`{"question":"second question?","header":"Other"}]}`),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-multi-first"))
	})

	It("binds a question scrubbed by the assignment form", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-assign",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(
					`{"questions":[{"question":"Run export TOKEN=abc for the test?"}]}`,
				),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail: "Run export TOKEN=<redacted> for the test?",
			Raw:    []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-assign"))
	})

	It("binds a multi-question park mirrored in both input and top-level questions", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		prompts := []pkg.WrapperQuestionPrompt{
			{Question: "pick — 1. Postgres · 2. SQLite"},
			{Question: "second question?"},
		}
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-mirrored",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(`{"questions":[` +
					`{"question":"pick — 1. Postgres · 2. SQLite","header":"DB"},` +
					`{"question":"second question?","header":"Other"}]}`),
				Questions:   prompts,
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail: "pick — 1. Postgres · 2. SQLite\nsecond question?",
			Raw:    []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-mirrored"))
	})

	It("suppresses a pane-less question record whose tool-use-id differs from the park", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-tu",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				ToolUseID: "tu-park",
				Input: json.RawMessage(
					`{"questions":[{"question":"pick — 1. Postgres · 2. SQLite"}]}`,
				),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail:    "pick — 1. Postgres · 2. SQLite",
			ToolUseID: "tu-record",
			Raw:       []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(BeEmpty())
	})

	It("suppresses a pane-less question record whose ask time is outside the park window", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-late",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(
					`{"questions":[{"question":"pick — 1. Postgres · 2. SQLite"}]}`,
				),
				RequestedAt: time.Unix(1700000000+120, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(BeEmpty())
	})

	It("suppresses a pane-less question record with no timestamp", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-nots",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(
					`{"questions":[{"question":"pick — 1. Postgres · 2. SQLite"}]}`,
				),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", Open: true,
			Detail: "pick — 1. Postgres · 2. SQLite",
			Raw:    []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(BeEmpty())
	})

	It("suppresses a pane-less question park carrying no question text and no tool-use-id", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID:   "req-empty-text",
				Kind:        "question",
				ToolName:    "AskUserQuestion",
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(BeEmpty())
	})

	It("binds a text-less question park when the tool-use-id proves identity", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID:   "req-tu-match",
				Kind:        "question",
				ToolName:    "AskUserQuestion",
				ToolUseID:   "tu-1",
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail:    "pick — 1. Postgres · 2. SQLite",
			ToolUseID: "tu-1",
			Raw:       []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-tu-match"))
	})

	It("suppresses a pane-less question record that does not match the held park", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-other",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(
					`{"questions":[{"question":"Which approach: A or B?"}]}`,
				),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail: "Something else entirely",
			Raw:    []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(BeEmpty(),
			"a record that does not match the held park must be suppressed, not published unbound")
		Expect(readLines(filepath.Join(stateDir, "suppressed.jsonl"))).To(HaveLen(1))
	})

	It("binds a question whose detail was cut at the 4000-rune limit", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		longQuestion := strings.Repeat("x", 4005)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-long",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(
					`{"questions":[{"question":"` + longQuestion + `"}]}`,
				),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail: longQuestion[:4000],
			Raw:    []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-long"))
	})

	It("binds an exactly-4000-rune question", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		exactQuestion := strings.Repeat("y", 4000)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-exact",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(
					`{"questions":[{"question":"` + exactQuestion + `"}]}`,
				),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail: exactQuestion,
			Raw:    []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-exact"))
	})

	It("binds a question park with no kind that names AskUserQuestion and colon text", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-colon",
				ToolName:  "AskUserQuestion",
				Input: json.RawMessage(
					`{"questions":[{"question":"Which approach: A or B?"}]}`,
				),
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)
		ts := float64(1700000000)
		record := pkg.EventIngestRecord{
			ItemID: "iid-1", SessionID: "sid-1", Kind: "question", TS: &ts, Open: true,
			Detail: "Which approach: A or B?",
			Raw:    []byte(`{}`),
		}

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-colon"))
	})

	It("binds a question park whose questions are only on the top-level array", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		park := &pkg.WrapperSession{
			Question: &pkg.WrapperQuestion{
				RequestID: "req-top",
				Kind:      "question",
				ToolName:  "AskUserQuestion",
				Questions: []pkg.WrapperQuestionPrompt{
					{Question: "pick — 1. Postgres · 2. SQLite"},
				},
				RequestedAt: time.Unix(1700000000, 0),
			},
		}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeOK, session: park}),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-top"))
	})

	It("still suppresses a pane-less question card the wrapper does not hold", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeNone}),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(BeEmpty())
		Expect(readLines(filepath.Join(stateDir, "suppressed.jsonl"))).To(HaveLen(1))
	})

	It("still suppresses a pane-less question card when the wrapper probe is unreachable", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestSessionLedger(ledger, stateDir),
			pkg.WithEventIngestGateProber(fakeGateProber{state: pkg.WrapperProbeUnreachable}),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(BeEmpty())
		Expect(readLines(filepath.Join(stateDir, "suppressed.jsonl"))).To(HaveLen(1))
	})

	It("publishes the question card when the producer has a pane", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: "42"}, true, nil)
		sink := pkg.NewStoreEventSink(
			store, nil, pkg.WithEventIngestSessionLedger(ledger, stateDir),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].InterruptClass).To(Equal(pkg.InterruptClass("pick")))
		Expect(filepath.Join(stateDir, "suppressed.jsonl")).NotTo(BeAnExistingFile())
	})

	It("publishes the question card when the session has no ledger row", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{}, false, nil)
		sink := pkg.NewStoreEventSink(
			store, nil, pkg.WithEventIngestSessionLedger(ledger, stateDir),
		)

		Expect(sink.Open(ctx, question("sid-1"))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
	})

	It("publishes a permission card for a pane-less producer", func() {
		ledger.GetReturns(pkg.SessionLedgerEntry{SessionID: "sid-1", PaneID: ""}, true, nil)
		sink := pkg.NewStoreEventSink(
			store, nil, pkg.WithEventIngestSessionLedger(ledger, stateDir),
		)
		ts := float64(1700000000)
		permission := pkg.EventIngestRecord{
			ItemID: "iid-2", SessionID: "sid-1", Kind: "permission",
			TS: &ts, Open: true, Detail: "Bash: ls", Raw: []byte(`{}`),
		}

		Expect(sink.Open(ctx, permission)).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
	})
})

// The specs below run the PRODUCTION wiring: a real Bolt-backed store, a real
// session ledger, and the same factory `main.go` calls. They exist because a
// manager's closer card was stored as `producer_kind: session` and routed to a
// manager tier (measured 2026-12-03 on 9c0a85b7… and feec4f2e…), so a resolver
// the test injects could pass while production stays nil.
var _ = Describe("manager producer kind through the production ingest wiring", func() {
	var (
		ctx      context.Context
		db       libkv.DB
		ledger   pkg.SessionLedgerStore
		records  pkg.SessionRecordStore
		store    pkg.AttentionStore
		sink     pkg.EventIngestSink
		stateDir string
	)

	spawnedAt := mustParseDateTime("2026-12-01T10:00:00Z")
	endedAt := mustParseDateTime("2026-12-03T18:00:00Z")

	// The ledger validates SessionID as a UUID, so the specs use real ones and
	// name them. prefixWorker shares goalManager's first segment on purpose: the
	// resolver must decide on the whole id, never a prefix.
	const (
		goalManager   = "abcdef01-1111-4111-8111-111111111111"
		topicManager  = "abcdef02-2222-4222-8222-222222222222"
		fleetManager  = "abcdef03-3333-4333-8333-333333333333"
		worker        = "abcdef04-4444-4444-8444-444444444444"
		prefixWorker  = "abcdef01-9999-4999-8999-999999999999"
		endedManager  = "abcdef05-5555-4555-8555-555555555555"
		missingRowSID = "abcdef06-6666-4666-8666-666666666666"
		// plainFleetManager is a Fleet Manager started in a plain tab: it has NO
		// ledger row and is known only through the registry.
		plainFleetManager = "abcdef07-7777-4777-8777-777777777777"
		// secondManager is a different manager whose work sits on the SAME goal as
		// the worker: it must still route to the operator, never to the goal.
		secondManager = "abcdef08-8888-4888-8888-888888888888"
		// recordManagerNoRow has record role manager and NO ledger row.
		recordManagerNoRow = "abcdef09-9999-4999-8999-999999999999"
		// recordWorker is a worker whose ledger row reads manager; the record's
		// worker role must win.
		recordWorker = "abcdef10-0000-4000-8000-000000000010"
		// rolelessFleet is a plain-tab Fleet Manager whose record carries no role;
		// the registry fallback must still file it as a manager.
		rolelessFleet = "abcdef11-1111-4111-8111-111111111111"
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		stateDir = GinkgoT().TempDir()

		ledger = pkg.NewSessionLedgerStore(db)
		// A pane id is set on every row: a `question` from a pane-less session is
		// suppressed by the ingest sink, so without one these specs would assert
		// nothing.
		for _, row := range []pkg.SessionLedgerEntry{
			{
				SessionID: goalManager, Role: "manager", PaneID: "601",
				Location: pkg.LocalSessionHeartbeatLocation, SpawnedAt: spawnedAt,
			},
			{
				SessionID: topicManager, Role: "manager", PaneID: "602",
				Location: pkg.LocalSessionHeartbeatLocation, SpawnedAt: spawnedAt,
			},
			{
				SessionID: fleetManager, Role: "manager", PaneID: "603",
				Location: pkg.LocalSessionHeartbeatLocation, SpawnedAt: spawnedAt,
			},
			{
				SessionID: worker, Role: "agent", PaneID: "604",
				SpawnerSessionID: goalManager,
				Location:         pkg.LocalSessionHeartbeatLocation, SpawnedAt: spawnedAt,
			},
			{
				SessionID: prefixWorker, Role: "agent", PaneID: "605",
				SpawnerSessionID: goalManager,
				Location:         pkg.LocalSessionHeartbeatLocation, SpawnedAt: spawnedAt,
			},
			{
				SessionID: endedManager, Role: "manager", PaneID: "606",
				Location: pkg.LocalSessionHeartbeatLocation, SpawnedAt: spawnedAt,
				EndedAt: &endedAt,
			},
			{
				SessionID: secondManager, Role: "manager", PaneID: "607",
				Location: pkg.LocalSessionHeartbeatLocation, SpawnedAt: spawnedAt,
			},
			{
				SessionID: recordWorker, Role: "manager", PaneID: "608",
				Location: pkg.LocalSessionHeartbeatLocation, SpawnedAt: spawnedAt,
			},
		} {
			Expect(ledger.Post(ctx, row)).To(Succeed())
		}

		recordStore := pkg.NewSessionRecordStore(
			GinkgoT().TempDir(),
			libtime.NewCurrentDateTime(),
			libtime.Duration(24*time.Hour),
			pkg.NewAttentionChangeNotifier(),
		)
		for _, record := range []pkg.SessionRecord{
			{SessionID: goalManager, Role: pkg.ManagerSessionRecordRole, Owner: "goal:Some Goal"},
			{SessionID: topicManager, Role: pkg.ManagerSessionRecordRole, Owner: "topic:Some Topic"},
			{SessionID: fleetManager, Role: pkg.ManagerSessionRecordRole, Owner: "fleet"},
			{SessionID: worker, Role: pkg.WorkerSessionRecordRole, Owner: "goal:Some Goal"},
			{SessionID: prefixWorker, Role: pkg.WorkerSessionRecordRole, Owner: "goal:Some Goal"},
			{SessionID: endedManager, Role: pkg.ManagerSessionRecordRole, Owner: "goal:Some Goal"},
			{SessionID: secondManager, Role: pkg.ManagerSessionRecordRole, Owner: "goal:Some Goal"},
			{SessionID: recordManagerNoRow, Role: pkg.ManagerSessionRecordRole, Owner: "goal:Some Goal"},
			{SessionID: recordWorker, Role: pkg.WorkerSessionRecordRole, Owner: "goal:Some Goal"},
			{SessionID: rolelessFleet, Owner: "fleet"},
		} {
			_, writeErr := recordStore.WriteObserved(ctx, record)
			Expect(writeErr).To(BeNil())
		}
		records = recordStore

		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(pkg.NewOwnerTier(ledger, &stubGoalScope{
				subjects: map[string]stubSubject{
					worker:        {goal: "Some Goal", ok: true},
					prefixWorker:  {goal: "Some Goal", ok: true},
					secondManager: {goal: "Some Goal", ok: true},
				},
			}, records)),
		)
		sink = factory.CreateEventIngestSink(store, ledger, stateDir, &stubFleetRegistry{
			registrations: []pkg.FleetManagerRegistration{
				{SessionID: plainFleetManager},
				{SessionID: rolelessFleet},
			},
		}, records)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// closer is the shape a closer line reaches the sink as: a `question` whose
	// raw payload carries the choices. ⚠️ The options are load-bearing — the
	// store downgrades a `pick` with nothing to pick to `ack`, which would route
	// it by ownership and make these specs assert nothing about the producer
	// kind.
	closer := func(sessionID, itemID, detail string) pkg.EventIngestRecord {
		ts := float64(1700000000)
		return pkg.EventIngestRecord{
			ItemID: itemID, SessionID: sessionID, Kind: "question",
			TS: &ts, Open: true, Detail: detail,
			Raw: []byte(`{"options":[` +
				`{"label":"Approve","description":"approve it"},` +
				`{"label":"Leave it","description":"leave it queued"}]}`),
		}
	}

	stored := func(dedup string) pkg.Item {
		items, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		for _, item := range items {
			if item.DedupKey.String() == dedup {
				return item
			}
		}
		Fail("no stored item with dedup key " + dedup)
		return pkg.Item{}
	}

	It("files each manager tier's closer pick as the operator's from creation", func() {
		for i, sessionID := range []string{goalManager, topicManager, fleetManager} {
			dedup := fmt.Sprintf("manager-pick-%d", i)
			Expect(sink.Open(ctx, closer(sessionID, dedup, "Approve the follow-up task?"))).
				To(Succeed())

			item := stored(dedup)
			Expect(item.ProducerKind).To(Equal(pkg.ManagerProducerKind), "producer %s", sessionID)
			Expect(item.Target).To(Equal(pkg.OperatorTarget), "producer %s", sessionID)
			Expect(item.EscalateAt).To(BeNil(), "producer %s", sessionID)
		}
	})

	It("keeps a worker's closer on its goal (the manager-first control)", func() {
		Expect(sink.Open(ctx, closer(worker, "worker-pick", "Which task should I pick up?"))).
			To(Succeed())

		item := stored("worker-pick")
		Expect(item.ProducerKind).To(Equal(pkg.SessionProducerKind))
		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(item.EscalateAt).NotTo(BeNil())
	})

	It("covers approve and you-run closers from a manager", func() {
		for _, c := range []struct{ dedup, detail string }{
			{"manager-approve", "approve: `make apply` — deploy the branch?"},
			{"manager-yourun", "you run: `git push` — push the branch"},
		} {
			Expect(sink.Open(ctx, closer(goalManager, c.dedup, c.detail))).To(Succeed())

			item := stored(c.dedup)
			Expect(item.InterruptClass).To(Equal(pkg.PickInterruptClass), c.dedup)
			Expect(item.ProducerKind).To(Equal(pkg.ManagerProducerKind), c.dedup)
			Expect(item.Target).To(Equal(pkg.OperatorTarget), c.dedup)
		}
	})

	It("decides on the exact session id, not a goal or a shared prefix", func() {
		Expect(
			sink.Open(ctx, closer(prefixWorker, "prefix-worker", "Which task should I pick up?")),
		).
			To(Succeed())

		item := stored("prefix-worker")
		Expect(item.ProducerKind).To(Equal(pkg.SessionProducerKind))
		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
	})

	It(
		"keeps a session with no record at session kind and reads a manager from its record",
		func() {
			Expect(
				sink.Open(
					ctx,
					closer(missingRowSID, "missing-row", "Which task should I pick up?"),
				),
			).
				To(Succeed())
			Expect(stored("missing-row").ProducerKind).To(Equal(pkg.SessionProducerKind))

			Expect(
				sink.Open(ctx, closer(endedManager, "stale-row", "Approve the follow-up task?")),
			).
				To(Succeed())
			Expect(stored("stale-row").ProducerKind).To(Equal(pkg.ManagerProducerKind))
		},
	)

	It("reads a closer's producer kind from the record over the ledger", func() {
		// Manager case: record role manager, no ledger row -> manager.
		Expect(
			sink.Open(
				ctx,
				closer(recordManagerNoRow, "record-manager", "Approve the follow-up task?"),
			),
		).To(Succeed())
		Expect(stored("record-manager").ProducerKind).To(Equal(pkg.ManagerProducerKind))

		// Control: record role worker, ledger row manager -> session (worker kind).
		Expect(
			sink.Open(ctx, closer(recordWorker, "record-worker", "Which task should I pick up?")),
		).To(Succeed())
		Expect(stored("record-worker").ProducerKind).To(Equal(pkg.SessionProducerKind))
	})

	It("falls back to the Fleet Manager registry when the record carries no role", func() {
		Expect(
			sink.Open(ctx, closer(rolelessFleet, "fleet-roleless", "Approve the follow-up task?")),
		).To(Succeed())
		Expect(stored("fleet-roleless").ProducerKind).To(Equal(pkg.ManagerProducerKind))
	})

	It("files a plain-tab Fleet Manager with no ledger row as a manager", func() {
		Expect(
			sink.Open(ctx, closer(plainFleetManager, "fleet-plain", "Approve the follow-up task?")),
		).
			To(Succeed())

		item := stored("fleet-plain")
		Expect(item.ProducerKind).To(Equal(pkg.ManagerProducerKind))
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.EscalateAt).To(BeNil())
	})

	It("routes a different manager on the same goal to the operator, not the goal", func() {
		Expect(
			sink.Open(ctx, closer(secondManager, "second-manager", "Approve the follow-up task?")),
		).
			To(Succeed())

		item := stored("second-manager")
		Expect(item.ProducerKind).To(Equal(pkg.ManagerProducerKind))
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
	})

	It("keeps a manager's permission gate at session kind (out of scope)", func() {
		// A live ask: the sink binds a permission card's `expires_at` to its park
		// deadline (ask time + HeadlessPark), so a fixed 2023 `ts` would expire the
		// card before this read and the kind assertion would never run.
		ts := float64(time.Now().Unix())
		permission := pkg.EventIngestRecord{
			ItemID: "manager-permission", SessionID: goalManager, Kind: "permission",
			TS: &ts, Open: true, Detail: "Bash: ls",
		}
		Expect(sink.Open(ctx, permission)).To(Succeed())

		Expect(stored("manager-permission").ProducerKind).To(Equal(pkg.SessionProducerKind))
	})

	It("does not let a re-push demote a manager's card", func() {
		Expect(
			sink.Open(ctx, closer(goalManager, "manager-repush", "Approve the follow-up task?")),
		).
			To(Succeed())
		// A later declaration of the same item carries session kind — a replay, or
		// a ledger read that failed. The stored kind and target must both survive.
		_, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(goalManager),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + goalManager),
			DedupKey:        pkg.DedupKey("manager-repush"),
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "Approve the follow-up task?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "Approve"}, {Label: "Leave it"}},
		})
		Expect(err).To(BeNil())

		item := stored("manager-repush")
		Expect(item.ProducerKind).To(Equal(pkg.ManagerProducerKind))
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
	})
})
