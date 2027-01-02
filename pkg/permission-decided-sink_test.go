// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/attnlog"
)

// permissionDecisionRowFixture is one permissions.jsonl row the specs append.
type permissionDecisionRowFixture struct {
	at        time.Time
	sessionID string
	tool      string
	key       string
	decision  string
}

// writePermissionDecisionRow appends one row to a temporary permissions log.
func writePermissionDecisionRow(path string, fixture permissionDecisionRowFixture) {
	row := map[string]any{
		"ts":         fixture.at.Format("2006-01-02T15:04:05.000Z07:00"),
		"agent":      fixture.sessionID,
		"request_id": "req-1",
		"tool":       fixture.tool,
		"key":        fixture.key,
		"decision":   fixture.decision,
		"decided_by": "policy",
		"via":        "wrapper",
	}
	encoded, err := json.Marshal(row)
	Expect(err).NotTo(HaveOccurred())
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = file.Close() }()
	_, err = file.Write(append(encoded, '\n'))
	Expect(err).NotTo(HaveOccurred())
}

// fakePermissionDecider is a scripted permissions-log reader.
type fakePermissionDecider struct {
	decided   bool
	calls     int
	records   []pkg.EventIngestRecord
	notBefore []time.Time
	rowTS     time.Time
}

func (d *fakePermissionDecider) Decided(
	_ context.Context,
	record pkg.EventIngestRecord,
	notBefore time.Time,
) bool {
	d.calls++
	d.records = append(d.records, record)
	d.notBefore = append(d.notBefore, notBefore)
	if !d.decided {
		return false
	}
	// Mirror the real filter: a row older than notBefore belongs to an earlier ask.
	if !notBefore.IsZero() && !d.rowTS.IsZero() && d.rowTS.Before(notBefore) {
		return false
	}
	return true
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
		ts := float64(time.Now().Add(-60 * time.Second).Unix())
		record := pkg.EventIngestRecord{
			ItemID: "iid-unreadable", SessionID: "sid-1", Kind: "permission",
			TS: &ts, Open: true, Detail: "Bash: ls", Raw: []byte(`{}`),
		}
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-1": {Mode: "headless", QuestionUnreadable: true},
		}}
		decider := &fakePermissionDecider{decided: true}
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)

		Expect(sink.Open(ctx, record)).To(Succeed())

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

	// Real permission-log cases: the join is the exact event item id plus the
	// ask-time window, so a stale row from an earlier identical ask must never
	// suppress a live prompt.
	It("does not suppress a repeat identical ask from the earlier prompt's decision row", func() {
		now := time.Now()
		path := filepath.Join(GinkgoT().TempDir(), "permissions.jsonl")
		detail := attnlog.ScrubDetail("Bash: ls")
		itemID := attnlog.EventItemID("sid-1", "permission", detail)
		writePermissionDecisionRow(path, permissionDecisionRowFixture{
			at: now.Add(-3 * time.Second), sessionID: "sid-1", tool: "Bash",
			key: "ls", decision: "allow",
		})
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-1": {Mode: "headless"},
		}}
		decider := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)
		// Earlier identical prompt: its open, then its close.
		oldTS := float64(now.Add(-10*time.Second).UnixNano()) / float64(time.Second)
		Expect(sink.Open(ctx, pkg.EventIngestRecord{
			ItemID: itemID, SessionID: "sid-1", Kind: "permission", TS: &oldTS,
			Open: true, Detail: detail, Raw: []byte(`{}`),
		})).To(Succeed())
		closeTS := float64(now.Add(-2*time.Second).UnixNano()) / float64(time.Second)
		Expect(sink.Close(ctx, pkg.EventIngestRecord{
			ItemID: itemID, SessionID: "sid-1", Kind: "permission", TS: &closeTS,
			Open: false, Detail: detail, Raw: []byte(`{}`),
		})).To(Succeed())
		store.requests = nil
		// New identical ask: the row predates the previous close, so it is stale.
		// An old ask keeps the bind retry loop out of the spec.
		ts := float64(now.Add(-60*time.Second).UnixNano()) / float64(time.Second)
		Expect(sink.Open(ctx, pkg.EventIngestRecord{
			ItemID: itemID, SessionID: "sid-1", Kind: "permission", TS: &ts,
			Open: true, Detail: detail, Raw: []byte(`{}`),
		})).To(Succeed())

		Expect(store.requests).To(HaveLen(1),
			"a decision row older than the previous identical prompt's close is stale")
		Expect(store.requests[0].GateHeld).To(BeTrue())
	})

	It(
		"suppresses a repeat identical ask when the decision row is newer than the previous close",
		func() {
			now := time.Now()
			path := filepath.Join(GinkgoT().TempDir(), "permissions.jsonl")
			detail := attnlog.ScrubDetail("Bash: ls")
			itemID := attnlog.EventItemID("sid-1", "permission", detail)
			writePermissionDecisionRow(path, permissionDecisionRowFixture{
				at: now.Add(-1 * time.Second), sessionID: "sid-1", tool: "Bash",
				key: "ls", decision: "allow",
			})
			prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
				"sid-1": {Mode: "headless"},
			}}
			decider := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())
			sink := pkg.NewStoreEventSink(
				store, nil,
				pkg.WithEventIngestGateProber(prober),
				pkg.WithEventIngestPermissionDecider(decider),
			)
			oldTS := float64(now.Add(-10*time.Second).UnixNano()) / float64(time.Second)
			Expect(sink.Open(ctx, pkg.EventIngestRecord{
				ItemID: itemID, SessionID: "sid-1", Kind: "permission", TS: &oldTS,
				Open: true, Detail: detail, Raw: []byte(`{}`),
			})).To(Succeed())
			closeTS := float64(now.Add(-2*time.Second).UnixNano()) / float64(time.Second)
			Expect(sink.Close(ctx, pkg.EventIngestRecord{
				ItemID: itemID, SessionID: "sid-1", Kind: "permission", TS: &closeTS,
				Open: false, Detail: detail, Raw: []byte(`{}`),
			})).To(Succeed())
			store.requests = nil
			ts := float64(now.Add(-60*time.Second).UnixNano()) / float64(time.Second)
			Expect(sink.Open(ctx, pkg.EventIngestRecord{
				ItemID: itemID, SessionID: "sid-1", Kind: "permission", TS: &ts,
				Open: true, Detail: detail, Raw: []byte(`{}`),
			})).To(Succeed())

			Expect(store.requests).To(BeEmpty(),
				"a decision row newer than the previous close belongs to this ask")
		},
	)

	It(
		"does not suppress a first ask whose only decision row is older than the hook-write lag",
		func() {
			now := time.Now()
			path := filepath.Join(GinkgoT().TempDir(), "permissions.jsonl")
			detail := attnlog.ScrubDetail("Bash: ls")
			itemID := attnlog.EventItemID("sid-1", "permission", detail)
			writePermissionDecisionRow(path, permissionDecisionRowFixture{
				at: now.Add(-63 * time.Second), sessionID: "sid-1", tool: "Bash",
				key: "ls", decision: "allow",
			})
			prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
				"sid-1": {Mode: "headless"},
			}}
			decider := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())
			sink := pkg.NewStoreEventSink(
				store, nil,
				pkg.WithEventIngestGateProber(prober),
				pkg.WithEventIngestPermissionDecider(decider),
			)
			ts := float64(now.Add(-60*time.Second).UnixNano()) / float64(time.Second)
			Expect(sink.Open(ctx, pkg.EventIngestRecord{
				ItemID: itemID, SessionID: "sid-1", Kind: "permission", TS: &ts,
				Open: true, Detail: detail, Raw: []byte(`{}`),
			})).To(Succeed())

			Expect(store.requests).To(HaveLen(1),
				"a row older than the measured hook-write lag cannot be this ask's decision")
		},
	)

	It("suppresses a first ask whose decision row sits within the hook-write lag", func() {
		now := time.Now()
		path := filepath.Join(GinkgoT().TempDir(), "permissions.jsonl")
		detail := attnlog.ScrubDetail("Bash: ls")
		itemID := attnlog.EventItemID("sid-1", "permission", detail)
		writePermissionDecisionRow(path, permissionDecisionRowFixture{
			at: now.Add(-61 * time.Second), sessionID: "sid-1", tool: "Bash",
			key: "ls", decision: "allow",
		})
		prober := &sessionGateProber{sessions: map[string]*pkg.WrapperSession{
			"sid-1": {Mode: "headless"},
		}}
		decider := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())
		sink := pkg.NewStoreEventSink(
			store, nil,
			pkg.WithEventIngestGateProber(prober),
			pkg.WithEventIngestPermissionDecider(decider),
		)
		ts := float64(now.Add(-60*time.Second).UnixNano()) / float64(time.Second)
		Expect(sink.Open(ctx, pkg.EventIngestRecord{
			ItemID: itemID, SessionID: "sid-1", Kind: "permission", TS: &ts,
			Open: true, Detail: detail, Raw: []byte(`{}`),
		})).To(Succeed())

		Expect(store.requests).To(BeEmpty(),
			"the wrapper's decision precedes the hook event line by up to the hook-write lag")
	})
})
