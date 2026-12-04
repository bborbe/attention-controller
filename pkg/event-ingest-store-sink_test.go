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

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// recordingIngestStore is a scripted store that records what the sink asked it
// to do.
type recordingIngestStore struct {
	requests []pkg.PushRequest
	board    pkg.Items
	closed   []pkg.ItemID
	pushErr  error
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

	It("uses the injected producer-kind resolver", func() {
		resolve := func(_ context.Context, _ string) pkg.ProducerKind {
			return pkg.ManagerProducerKind
		}
		sink := pkg.NewStoreEventSink(store, resolve)

		Expect(sink.Open(ctx, record("permission", "d", `{}`))).To(Succeed())

		Expect(store.requests[0].ProducerKind).To(Equal(pkg.ManagerProducerKind))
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

	It("closes the open item whose dedup key matches", func() {
		store.board = pkg.Items{
			{ItemID: "store-9", DedupKey: pkg.DedupKey("iid-1")},
		}
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Close(ctx, record("permission", "d", `{}`))).To(Succeed())

		Expect(store.closed).To(Equal([]pkg.ItemID{"store-9"}))
	})

	// ⚠️ Added 2026-11-22: a held card — open with answered_at set — is an
	// answer the delivery arm has not carried yet, so this no-arm event close
	// must leave it alone. The store refuses the same write; skipping here keeps
	// that refusal out of the job's error log.
	It("skips a held card, which the delivery arm still owns", func() {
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
