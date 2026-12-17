// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// recordingGateTracker captures the input each manager's Observe received, so a
// spec can assert which answered view that manager was handed.
type recordingGateTracker struct {
	inputs map[string]pkg.ManagerGateObserveInput
}

func (t *recordingGateTracker) Observe(
	_ context.Context,
	in pkg.ManagerGateObserveInput,
) (pkg.ManagerGateOutcome, error) {
	if t.inputs == nil {
		t.inputs = make(map[string]pkg.ManagerGateObserveInput)
	}
	t.inputs[in.Manager] = in
	return pkg.ManagerGateOutcome{}, nil
}

// parkedSessionSource returns the listed sessions parked on the operator
// (idle+closer) and every other tracked session cleared.
type parkedSessionSource struct {
	parked map[string]struct{}
}

func (s *parkedSessionSource) GateStates(
	_ context.Context,
	sessionIDs []string,
	_ map[string]struct{},
	_ map[string]struct{},
) (pkg.ManagerGateStates, error) {
	states := make(pkg.ManagerGateStates, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		state := pkg.ManagerGateState{
			SessionID: id,
			Label:     id,
			Decision:  pkg.ManagerGateCleared,
		}
		if _, parked := s.parked[id]; parked {
			state.Decision = pkg.ManagerGateGated
			state.Reason = "idle+closer"
		}
		states = append(states, state)
	}
	return states, nil
}

// newAnsweredUnionJob builds a wake job whose ledger carries two managers, each
// owning one worker session, wired to the given transcript source and tracker.
func newAnsweredUnionJob(
	store *mocks.AttentionStore,
	source pkg.ManagerTranscriptSource,
	tracker pkg.ManagerGateTracker,
) pkg.ManagerWakeJob {
	ledger := &mocks.SessionLedgerStore{}
	provenance := &mocks.ProvenanceResolver{}
	provenance.ResolveReturns(pkg.Provenances{})
	notifier := &mocks.AttentionChangeNotifier{}
	notifier.SubscribeReturns(make(chan struct{}), func() {})
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(stdtime.Date(2026, 12, 16, 12, 0, 0, 0, stdtime.UTC))
	})
	store.IsSessionLiveReturns(true)
	ledger.ListReturns(pkg.SessionLedgerEntries{
		ledgerRow("mgr-1", "manager", ""),
		ledgerRow("worker-1-aaaa", "agent", "mgr-1"),
		ledgerRow("mgr-2", "manager", ""),
		ledgerRow("worker-2-bbbb", "agent", "mgr-2"),
	}, nil)
	return pkg.NewManagerWakeJob(
		store, ledger, provenance, newWakeRecordingCarrier(), notifier, clock,
		&recordingEmissionSink{},
		pkg.WithManagerWakeTranscriptSource(source, tracker),
	)
}

var _ = Describe("manager wake answered-history union read", func() {
	It("ReadsHistoryOnceForTwoDistinctParkedProducerSets", func() {
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		store.AnsweredByProducersJSONReturns([]byte(`[
			{"dedup_key":"park:worker-1","producer_id":"worker-1-aaaa","item_id":"item-1","created_at":"2026-12-16T10:00:00Z","answered_at":"2026-12-16T10:05:00Z","answer":{"kind":"option","value":"yes"}},
			{"dedup_key":"park:worker-2","producer_id":"worker-2-bbbb","item_id":"item-2","created_at":"2026-12-16T10:00:00Z","answered_at":"2026-12-16T10:06:00Z","answer":{"kind":"option","value":"no"}}
		]`), nil)
		tracker := &recordingGateTracker{}
		source := &parkedSessionSource{parked: map[string]struct{}{
			"worker-1-aaaa": {},
			"worker-2-bbbb": {},
		}}
		job := newAnsweredUnionJob(store, source, tracker)

		Expect(job.WakeOnce(context.Background())).To(Succeed())

		By("walking the producer-keyed answered index exactly once for the pass")
		Expect(store.AnsweredByProducersJSONCallCount()).To(Equal(1))
		_, producers := store.AnsweredByProducersJSONArgsForCall(0)
		Expect(producers).To(ConsistOf(
			pkg.ProducerID("worker-1-aaaa"),
			pkg.ProducerID("worker-2-bbbb"),
		))

		By("handing each manager only its own producer set's answers")
		Expect(tracker.inputs).To(HaveKey("mgr-1"))
		Expect(tracker.inputs).To(HaveKey("mgr-2"))
		Expect(tracker.inputs["mgr-1"].Answered).NotTo(BeNil())
		Expect(tracker.inputs["mgr-1"].Answered.ByProducer).To(HaveKey("worker-1-aaaa"))
		Expect(tracker.inputs["mgr-1"].Answered.ByProducer).To(HaveKey("worker-1"))
		Expect(tracker.inputs["mgr-1"].Answered.ByProducer).NotTo(HaveKey("worker-2-bbbb"))
		Expect(tracker.inputs["mgr-1"].Answered.ByProducer).NotTo(HaveKey("worker-2"))
		Expect(tracker.inputs["mgr-2"].Answered).NotTo(BeNil())
		Expect(tracker.inputs["mgr-2"].Answered.ByProducer).To(HaveKey("worker-2-bbbb"))
		Expect(tracker.inputs["mgr-2"].Answered.ByProducer).To(HaveKey("worker-2"))
		Expect(tracker.inputs["mgr-2"].Answered.ByProducer).NotTo(HaveKey("worker-1-aaaa"))
		Expect(tracker.inputs["mgr-2"].Answered.ByProducer).NotTo(HaveKey("worker-1"))
	})

	It("DoesNotAdmitAnotherManagersAliasWhenProducerIdsShareAPrefix", func() {
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		store.AnsweredByProducersJSONReturns([]byte(`[
			{"dedup_key":"park:worker-1","producer_id":"worker-1-bbbb","item_id":"item-b","created_at":"2026-12-16T10:00:00Z","answered_at":"2026-12-16T10:06:00Z","answer":{"kind":"option","value":"no"}},
			{"dedup_key":"hash-aaa","producer_id":"worker-1-aaaa","item_id":"item-a","created_at":"2026-12-16T10:00:00Z","answered_at":"2026-12-16T10:05:00Z","answer":{"kind":"option","value":"yes"}}
		]`), nil)
		ledger := &mocks.SessionLedgerStore{}
		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		notifier := &mocks.AttentionChangeNotifier{}
		notifier.SubscribeReturns(make(chan struct{}), func() {})
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(stdtime.Date(2026, 12, 16, 12, 0, 0, 0, stdtime.UTC))
		})
		store.IsSessionLiveReturns(true)
		ledger.ListReturns(pkg.SessionLedgerEntries{
			ledgerRow("mgr-1", "manager", ""),
			ledgerRow("worker-1-aaaa", "agent", "mgr-1"),
			ledgerRow("mgr-2", "manager", ""),
			ledgerRow("worker-1-bbbb", "agent", "mgr-2"),
		}, nil)
		tracker := &recordingGateTracker{}
		source := &parkedSessionSource{parked: map[string]struct{}{
			"worker-1-aaaa": {},
			"worker-1-bbbb": {},
		}}
		job := pkg.NewManagerWakeJob(
			store, ledger, provenance, newWakeRecordingCarrier(), notifier, clock,
			&recordingEmissionSink{},
			pkg.WithManagerWakeTranscriptSource(source, tracker),
		)

		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(store.AnsweredByProducersJSONCallCount()).To(Equal(1))

		By("keeping the shared-prefix alias out of the other manager's view")
		Expect(tracker.inputs["mgr-1"].Answered).NotTo(BeNil())
		Expect(tracker.inputs["mgr-1"].Answered.ByProducer).To(HaveKey("worker-1-aaaa"))
		Expect(tracker.inputs["mgr-1"].Answered.ByProducer).NotTo(HaveKey("worker-1"))
		Expect(tracker.inputs["mgr-1"].Answered.ByProducer).NotTo(HaveKey("worker-1-bbbb"))
		Expect(tracker.inputs["mgr-2"].Answered).NotTo(BeNil())
		Expect(tracker.inputs["mgr-2"].Answered.ByProducer).To(HaveKey("worker-1-bbbb"))
		Expect(tracker.inputs["mgr-2"].Answered.ByProducer).To(HaveKey("worker-1"))
		Expect(tracker.inputs["mgr-2"].Answered.ByProducer).NotTo(HaveKey("worker-1-aaaa"))
	})

	It("ReadsNoHistoryWhenNoManagerHasAParkedSession", func() {
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		store.AnsweredByProducersJSONReturns([]byte(`[]`), nil)
		tracker := &recordingGateTracker{}
		source := &parkedSessionSource{parked: map[string]struct{}{}}
		job := newAnsweredUnionJob(store, source, tracker)

		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(store.AnsweredByProducersJSONCallCount()).To(Equal(0))
	})

	It("FailsOpenWithNilAnsweredViewsWhenAnsweredReadErrors", func() {
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		store.AnsweredByProducersJSONReturns(nil, errors.New("store down"))
		tracker := &recordingGateTracker{}
		source := &parkedSessionSource{parked: map[string]struct{}{
			"worker-1-aaaa": {},
		}}
		job := newAnsweredUnionJob(store, source, tracker)

		Expect(job.WakeOnce(context.Background())).To(Succeed())
		Expect(tracker.inputs).To(HaveKey("mgr-1"))
		Expect(tracker.inputs["mgr-1"].Answered).To(BeNil())
	})
})
