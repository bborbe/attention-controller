// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// fakePermissionDecider is a scripted permissions-log reader.
type fakePermissionDecider struct {
	decided bool
	calls   int
	records []pkg.EventIngestRecord
}

func (d *fakePermissionDecider) Decided(
	_ context.Context,
	record pkg.EventIngestRecord,
) bool {
	d.calls++
	d.records = append(d.records, record)
	return d.decided
}

// sessionGateProber answers each probe from the session's own scripted state.
type sessionGateProber struct {
	sessions map[string]*pkg.WrapperSession
	states   map[string]pkg.WrapperProbeState
}

func (p *sessionGateProber) Probe(
	_ context.Context,
	sessionID string,
) (pkg.WrapperProbeState, *pkg.WrapperSession) {
	if state, ok := p.states[sessionID]; ok {
		return state, nil
	}
	return pkg.WrapperProbeOK, p.sessions[sessionID]
}

var _ = Describe("StoreEventSink decided permission prompts", func() {
	var ctx context.Context
	var store *recordingIngestStore

	freshPermissionRecord := func(sessionID string) pkg.EventIngestRecord {
		ts := float64(time.Now().UnixNano()) / float64(time.Second)
		return pkg.EventIngestRecord{
			ItemID:    "iid-" + sessionID,
			SessionID: sessionID,
			Kind:      "permission",
			TS:        &ts,
			Open:      true,
			Detail:    "Bash: ls",
			Raw:       []byte(`{}`),
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		store = &recordingIngestStore{}
	})

	It("creates no card for a policy-decided prompt whose park is already gone", func() {
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-1": {Mode: "headless"},
		}}
		decider := &fakePermissionDecider{decided: true}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)
		start := time.Now()

		Expect(sink.Open(ctx, freshPermissionRecord("sid-1"))).To(Succeed())

		Expect(store.requests).To(BeEmpty(),
			"a prompt the wrapper already decided must not create a card")
		Expect(decider.calls).To(Equal(1))
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second),
			"the decided prompt must not hold the ingest for the 15 s bind wait")
	})

	It("creates no card for a manager-decided prompt whose park is already gone", func() {
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-1": {Mode: "headless"},
		}}
		decider := &fakePermissionDecider{decided: true}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)

		Expect(sink.Open(ctx, freshPermissionRecord("sid-1"))).To(Succeed())

		Expect(store.requests).To(BeEmpty(),
			"a prompt the manager already answered must not create a card")
	})

	It("keeps the card for a prompt whose park registers late", func() {
		now := time.Now()
		prober := &scriptedGateProber{sessions: []*pkg.WrapperSession{
			{Mode: "headless"},
			{Mode: "headless", Question: &pkg.WrapperQuestion{
				RequestID:   "req-late",
				Kind:        "permission",
				ToolName:    "Bash",
				ToolUseID:   "tu-late",
				RequestedAt: now.Add(200 * time.Millisecond),
				Input:       json.RawMessage(`{"command":"ls"}`),
			}},
		}}
		decider := &fakePermissionDecider{decided: false}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)

		Expect(sink.Open(ctx, freshPermissionRecord("sid-1"))).To(Succeed())

		Expect(store.requests).To(HaveLen(1),
			"a prompt whose park registers late must still get its card")
		Expect(store.requests[0].RequestID).To(Equal("req-late"))
		Expect(store.requests[0].GateHeld).To(BeFalse())
	})

	It("keeps the held card for a queued prompt behind another park", func() {
		ts := float64(time.Now().Add(-60 * time.Second).Unix())
		record := pkg.EventIngestRecord{
			ItemID: "iid-queued", SessionID: "sid-1", Kind: "permission",
			TS: &ts, Open: true, Detail: "Bash: ls", Raw: []byte(`{}`),
		}
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-1": {Mode: "headless", Question: &pkg.WrapperQuestion{
				RequestID:   "req-old",
				Kind:        "permission",
				ToolName:    "Bash",
				ToolUseID:   "tu-old",
				RequestedAt: time.Unix(int64(ts), 0).Add(-5 * time.Minute),
				Input:       json.RawMessage(`{"command":"echo old"}`),
			}},
		}}
		decider := &fakePermissionDecider{decided: false}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1),
			"a prompt queued behind another park must still get its card")
		Expect(store.requests[0].GateHeld).To(BeTrue())
	})

	It("keeps the held card for a queued prompt when the log holds a stale decision row", func() {
		ts := float64(time.Now().Add(-60 * time.Second).Unix())
		record := pkg.EventIngestRecord{
			ItemID: "iid-queued-stale", SessionID: "sid-1", Kind: "permission",
			TS: &ts, Open: true, Detail: "Bash: ls", Raw: []byte(`{}`),
		}
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-1": {Mode: "headless", Question: &pkg.WrapperQuestion{
				RequestID:   "req-old",
				Kind:        "permission",
				ToolName:    "Bash",
				ToolUseID:   "tu-old",
				RequestedAt: time.Unix(int64(ts), 0).Add(-5 * time.Minute),
				Input:       json.RawMessage(`{"command":"echo old"}`),
			}},
		}}
		decider := &fakePermissionDecider{decided: true}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)

		Expect(sink.Open(ctx, record)).To(Succeed())

		Expect(store.requests).To(HaveLen(1),
			"a queued prompt is undecided by construction: a matching log row is stale, never proof")
		Expect(store.requests[0].GateHeld).To(BeTrue())
		Expect(decider.calls).To(Equal(0),
			"the decision log is consulted only when the wrapper holds no park at all")
	})

	It("keeps the card when the wrapper's question field is unreadable", func() {
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-1": {Mode: "headless", QuestionUnreadable: true},
		}}
		decider := &fakePermissionDecider{decided: true}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)

		Expect(sink.Open(ctx, freshPermissionRecord("sid-1"))).To(Succeed())

		Expect(store.requests).To(HaveLen(1),
			"an undecodable question field cannot prove the wrapper holds no park, so the card is kept")
		Expect(decider.calls).To(Equal(0))
	})

	It("never drops the card when the wrapper probe is unreachable", func() {
		prober := &sessionGateProber{states: map[string]pkg.WrapperProbeState{
			"sid-1": pkg.WrapperProbeUnreachable,
		}}
		decider := &fakePermissionDecider{decided: true}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)

		Expect(sink.Open(ctx, freshPermissionRecord("sid-1"))).To(Succeed())

		Expect(store.requests).To(HaveLen(1),
			"an unreachable wrapper proves nothing and must never drop a card")
		Expect(decider.calls).To(Equal(0),
			"the decision log is consulted only after a successful probe")
	})

	It("does not delay the next card when a decided prompt precedes it", func() {
		now := time.Now()
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-decided": {Mode: "headless"},
			"sid-live": {Mode: "headless", Question: &pkg.WrapperQuestion{
				RequestID:   "req-live",
				Kind:        "permission",
				ToolName:    "Bash",
				ToolUseID:   "tu-live",
				RequestedAt: now,
				Input:       json.RawMessage(`{"command":"ls"}`),
			}},
		}}
		decider := &fakePermissionDecider{decided: true}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)
		start := time.Now()

		Expect(sink.Open(ctx, freshPermissionRecord("sid-decided"))).To(Succeed())
		Expect(sink.Open(ctx, freshPermissionRecord("sid-live"))).To(Succeed())

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("req-live"))
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second),
			"the next session's card must not wait behind the decided prompt")
	})
})
