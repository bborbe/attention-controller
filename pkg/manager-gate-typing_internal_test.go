// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// typingTestCarrier records every line the wake pass types into a pane.
type typingTestCarrier struct {
	lines []string
}

func (c *typingTestCarrier) TypeIntoPane(
	_ context.Context,
	_ *PaneDelivery,
	text string,
	_ bool,
) (DeliveryVerdict, string) {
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
