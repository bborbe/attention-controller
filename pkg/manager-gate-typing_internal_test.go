// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// typingTestCarrier records every line the wake pass types into a pane.
type typingTestCarrier struct {
	lines []string
	// verdict, when set, is returned instead of typing the line.
	verdict DeliveryVerdict
	// reason is the reason returned with verdict; empty means "scripted".
	reason string
	// deliveries are the delivery objects handed in, in call order.
	deliveries []*PaneDelivery
}

func (c *typingTestCarrier) TypeIntoPane(
	_ context.Context,
	delivery *PaneDelivery,
	text string,
	_ bool,
) (DeliveryVerdict, string) {
	c.deliveries = append(c.deliveries, delivery)
	if c.verdict != "" {
		if c.reason != "" {
			return c.verdict, c.reason
		}
		return c.verdict, "scripted"
	}
	c.lines = append(c.lines, text)
	return DeliveryOK, ""
}

// typingTestSink records every emission the wake pass appends.
type typingTestSink struct {
	emissions []ManagerWakeEmission
}

func (s *typingTestSink) Append(_ context.Context, emission ManagerWakeEmission) error {
	s.emissions = append(s.emissions, emission)
	return nil
}

var _ = Describe("typeGateRecords", func() {
	It("TestItemlessGateNeverTyped — a gate with no open item is never announced", func() {
		// The guard this pins: `managerGateRecordLine` drops any non-CLEARED record
		// whose session holds no open store item. Deleting that guard types a second
		// `attention gate:` line for B, naming a session id that can only 404 on the
		// manager's follow-up poll — which is exactly the defect this change fixes.
		const itemID = ItemID("0123456789abcdef0123456789abcdef")

		states := ManagerGateStates{
			{
				SessionID: "A",
				Label:     "A",
				Decision:  ManagerGateGated,
				Reason:    "store:open-item",
				Detail:    "5 minutes",
			},
			{
				SessionID: "B",
				Label:     "B",
				Decision:  ManagerGateGated,
				Reason:    "registry:waiting",
				Detail:    "5 minutes",
			},
		}
		// Both sessions must be stable, or managerTransitions emits no record at all.
		records, _ := managerTransitions(
			map[string]string{},
			states,
			map[string]struct{}{"A": {}, "B": {}},
		)
		Expect(records).To(HaveLen(2))

		carrier := &typingTestCarrier{}
		sink := &typingTestSink{}
		pass := &wakePass{
			ctx: context.Background(),
			job: &managerWakeJob{
				carrier: carrier,
				sink:    sink,
				parks:   map[string]string{},
			},
			items: Items{{
				ItemID:      itemID,
				ProducerID:  "A",
				LivenessRef: "session:A",
			}},
			now: libtime.NewCurrentDateTime().Now(),
		}

		pass.typeGateRecords("mgr", states, records)

		Expect(carrier.lines).To(HaveLen(1))
		Expect(carrier.lines[0]).To(Equal(
			"attention gate: 0123456789abcdef0123456789abcdef (A): 5 minutes",
		))
		Expect(sink.emissions).To(HaveLen(1))
		Expect(sink.emissions[0].ItemID).To(Equal(itemID))
		Expect(sink.emissions[0].ManagerSession).To(Equal("A"))
	})

	Describe("a manager session another delivery is typing into", func() {
		const itemID = ItemID("0123456789abcdef0123456789abcdef")
		var (
			carrier *typingTestCarrier
			sink    *typingTestSink
			pass    *wakePass
			states  ManagerGateStates
			record  ManagerGateRecord
		)

		BeforeEach(func() {
			carrier = &typingTestCarrier{verdict: DeliveryBusy}
			sink = &typingTestSink{}
			states = ManagerGateStates{{
				SessionID: "A", Label: "A", Decision: ManagerGateGated,
				Reason: "store:open-item", Detail: "5 minutes",
			}}
			record = ManagerGateRecord{
				Kind: ManagerGateRecordNewGate, Session: "A", Label: "A", Detail: "5 minutes",
			}
			pass = &wakePass{
				ctx: context.Background(),
				job: &managerWakeJob{carrier: carrier, sink: sink, parks: map[string]string{}},
				items: Items{{
					ItemID: itemID, ProducerID: "A", LivenessRef: "session:A",
				}},
				now: libtime.NewCurrentDateTime().Now(),
			}
		})

		// later10m moves the pass past every pause between two tries.
		later10m := func() {
			pass.now = libtime.DateTime(pass.now.Time().Add(10 * time.Minute))
		}

		It("waits longer between two tries of a line that is not typed", func() {
			carrier.verdict = DeliveryRetry
			for i := 0; i < 60; i++ {
				pass.typeGateRecords("mgr", states, nil)
				if i == 0 {
					pass.typeGateRecords("mgr", states, []ManagerGateRecord{record})
				}
				pass.now = libtime.DateTime(pass.now.Time().Add(time.Second))
			}
			Expect(len(carrier.deliveries)).To(BeNumerically("<=", 6), "tries in one minute")
			Expect(pass.job.deferredGates["mgr"]).To(HaveLen(1))
		})

		It("drops a line after a fixed number of tries when the store never records it", func() {
			carrier.verdict = DeliveryRetry
			carrier.reason = "pane 7 submit intent could not be recorded — no keystroke sent"
			pass.typeGateRecords("mgr", states, []ManagerGateRecord{record})
			for i := 0; i < 2*maxUnrecordedGateTries; i++ {
				later10m()
				pass.typeGateRecords("mgr", states, nil)
			}
			Expect(carrier.deliveries).To(HaveLen(maxUnrecordedGateTries))
			Expect(pass.job.deferredGates["mgr"]).To(BeEmpty())
		})

		It("never drops a line that only waits for the composer", func() {
			carrier.verdict = DeliveryRetry
			pass.typeGateRecords("mgr", states, []ManagerGateRecord{record})
			for i := 0; i < 5*maxUnrecordedGateTries; i++ {
				later10m()
				pass.typeGateRecords("mgr", states, nil)
			}
			carrier.verdict = ""
			later10m()
			pass.typeGateRecords("mgr", states, nil)
			Expect(carrier.lines).To(HaveLen(1))
		})

		It("types the transition once on a later pass that reports none", func() {
			pass.typeGateRecords("mgr", states, []ManagerGateRecord{record})
			pass.typeGateRecords("mgr", states, nil)
			Expect(carrier.lines).To(BeEmpty())
			Expect(sink.emissions).To(BeEmpty())

			carrier.verdict = ""
			pass.typeGateRecords("mgr", states, nil)
			pass.typeGateRecords("mgr", states, nil)
			Expect(carrier.lines).To(HaveLen(1))
			Expect(sink.emissions).To(HaveLen(1))
		})

		It("drops the deferred transition when the session reports a newer one", func() {
			pass.typeGateRecords("mgr", states, []ManagerGateRecord{record})
			carrier.verdict = ""
			newer := record
			newer.Detail = "9 minutes"
			pass.typeGateRecords("mgr", states, []ManagerGateRecord{newer})
			Expect(carrier.lines).To(HaveLen(1))
			Expect(carrier.lines[0]).To(HaveSuffix("9 minutes"))
		})

		DescribeTable("keeps a deferred transition through a later pass that types nothing",
			func(later DeliveryVerdict) {
				pass.typeGateRecords("mgr", states, []ManagerGateRecord{record})
				carrier.verdict = later
				pass.typeGateRecords("mgr", states, nil)
				// A manager that is not live has its park cleared.
				pass.clearParksNotLive()
				Expect(carrier.lines).To(BeEmpty())

				carrier.verdict = ""
				later10m()
				pass.typeGateRecords("mgr", states, nil)
				pass.typeGateRecords("mgr", states, nil)
				Expect(carrier.lines).To(HaveLen(1))
				Expect(sink.emissions).To(HaveLen(1))
			},
			Entry("retry", DeliveryRetry),
			Entry("no pane, which parks the manager", DeliveryNoPane),
			Entry("refuse, which parks the manager", DeliveryRefuse),
		)

		It("keeps the transitions behind the one that parked the manager", func() {
			second := record
			second.Kind, second.Session, second.Label = ManagerGateRecordCleared, "B", "B"
			carrier.verdict = DeliveryRefuse
			pass.typeGateRecords("mgr", states, []ManagerGateRecord{record, second})
			Expect(carrier.deliveries).To(HaveLen(1))

			carrier.verdict = ""
			pass.typeGateRecords("mgr", states, nil)
			Expect(carrier.lines).To(HaveLen(2))
			Expect(sink.emissions).To(HaveLen(2))
			Expect(sink.emissions[1].ManagerSession).To(Equal("B"))
		})

		It("hands the carrier the same delivery again, so it knows what it typed", func() {
			carrier.verdict = DeliveryRetry
			pass.typeGateRecords("mgr", states, []ManagerGateRecord{record})
			carrier.deliveries[0].PendingLine = "typed before"
			later10m()
			pass.typeGateRecords("mgr", states, nil)
			Expect(carrier.deliveries).To(HaveLen(2))
			Expect(carrier.deliveries[1]).To(BeIdenticalTo(carrier.deliveries[0]))
		})

		It("drops a deferred gate whose card was closed meanwhile", func() {
			pass.typeGateRecords("mgr", states, []ManagerGateRecord{record})
			carrier.verdict = ""
			pass.items = nil
			pass.typeGateRecords("mgr", states, nil)
			Expect(carrier.lines).To(BeEmpty())
			Expect(pass.job.deferredGates).To(BeEmpty())
		})
	})
})

var _ = Describe("managerOpenItemBySession", func() {
	DescribeTable("maps a session to one open item",
		func(items Items, expected map[string]ItemID) {
			got := managerOpenItemBySession(items)
			Expect(got).To(HaveLen(len(expected)))
			for session, id := range expected {
				Expect(got[session].ID).To(Equal(id))
			}
		},
		Entry("the lowest id wins for a session holding two items",
			Items{
				{ItemID: "bbbb", ProducerID: "A", LivenessRef: "session:A"},
				{ItemID: "aaaa", ProducerID: "A", LivenessRef: "session:A"},
			},
			map[string]ItemID{"A": "aaaa"},
		),
		Entry("an item naming no session is skipped",
			Items{{ItemID: "aaaa"}},
			map[string]ItemID{},
		),
		Entry("an item with an empty id is skipped",
			Items{{ItemID: "", ProducerID: "A", LivenessRef: "session:A"}},
			map[string]ItemID{},
		),
		Entry("an owner ref resolves to the owner, not the worker",
			Items{{ItemID: "aaaa", ProducerID: "session:worker", LivenessRef: "owner:mgr"}},
			map[string]ItemID{"mgr": "aaaa"},
		),
	)
})
