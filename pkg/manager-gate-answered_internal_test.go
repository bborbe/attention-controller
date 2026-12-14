// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("manager gate answered cards", func() {
	It("AnsweredUnregisteredClears", func() {
		expectAnsweredUnregisteredClears()
	})

	It("AnsweredUnregisteredClearsAcrossPolls", func() {
		expectAnsweredUnregisteredClearsAcrossPolls()
	})

	It("AnsweredSessionSetIsAllAnswered", func() {
		expectAnsweredSessionSetIsAllAnswered()
	})
})

// managerGateTestItem builds one open item for a session, carrying an answer
// when answered is true.
func managerGateTestItem(session string, answered bool) Item {
	item := Item{
		ItemID:     ItemID("item-" + session),
		ProducerID: ProducerID(sessionProducerPrefix + session),
		State:      OpenState,
	}
	if answered {
		answeredAt := libtime.DateTime(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
		item.AnsweredAt = &answeredAt
	}
	return item
}

// expectAnsweredUnregisteredClears asserts row 1 splits on the card's answer:
// an answered card on a dead session clears, an unanswered one still holds.
func expectAnsweredUnregisteredClears() {
	open := map[string]struct{}{"s1": {}}
	answered := map[string]struct{}{"s1": {}}

	By("clearing an unregistered session whose open card carries an answer")
	decision, reason := managerGateVerdict(managerGateInput{
		CloserKnown:   true,
		CloserBody:    "nothing",
		SessionID:     "s1",
		OpenItems:     open,
		AnsweredItems: answered,
	})
	Expect(decision).To(Equal(ManagerGateCleared))
	Expect(reason).To(Equal("unregistered:answered"))

	By("holding an unregistered session whose open card was never answered")
	decision, reason = managerGateVerdict(managerGateInput{
		CloserKnown: true,
		CloserBody:  "nothing",
		SessionID:   "s1",
		OpenItems:   open,
	})
	Expect(decision).To(Equal(ManagerGateHeld))
	Expect(reason).To(Equal("unregistered"))

	By("holding an unregistered session that holds no open card at all")
	decision, reason = managerGateVerdict(managerGateInput{
		CloserKnown:   true,
		CloserBody:    "nothing",
		SessionID:     "s1",
		AnsweredItems: answered,
	})
	Expect(decision).To(Equal(ManagerGateHeld))
	Expect(reason).To(Equal("unregistered"))

	By("never clearing a registered session on the answer alone")
	decision, reason = managerGateVerdict(managerGateInput{
		Status:        managerGateTestStatus("idle"),
		CloserKnown:   true,
		CloserBody:    "nothing",
		SessionID:     "s1",
		OpenItems:     open,
		AnsweredItems: answered,
	})
	Expect(decision).To(Equal(ManagerGateGated))
	Expect(reason).To(Equal("store:open-item"))
}

// expectAnsweredUnregisteredClearsAcrossPolls drives the whole transition: the
// CLEARED is deferred on the poll the session leaves the gated set, and emitted
// on the next pass, where the departure is two polls old.
func expectAnsweredUnregisteredClearsAcrossPolls() {
	cleared := ManagerGateStates{
		managerGateTestState("s1", "worker", ManagerGateCleared, "unregistered:answered", ""),
	}

	By("deferring the CLEARED on the poll the session leaves the gated set")
	records, next := managerTransitions(
		map[string]string{"s1": "unregistered :: unregistered"},
		cleared,
		managerStableSessions([]string{"s1"}, []string{"s1"}, []string{}),
	)
	Expect(managerGateTestRecordsOfKind(records, ManagerGateRecordCleared)).To(BeEmpty())
	Expect(managerGateTestRecordsOfKind(records, ManagerGateRecordHeld)).To(BeEmpty())
	Expect(next).To(HaveKey("s1"))

	By("emitting the CLEARED once the departure is two polls old")
	records, next = managerTransitions(
		next,
		cleared,
		managerStableSessions([]string{"s1"}, []string{}, []string{}),
	)
	emitted := managerGateTestRecordsOfKind(records, ManagerGateRecordCleared)
	Expect(emitted).To(HaveLen(1))
	Expect(emitted[0].Session).To(Equal("s1"))
	Expect(next).NotTo(HaveKey("s1"))
}

// expectAnsweredSessionSetIsAllAnswered asserts the producer behind the field:
// a session qualifies only when EVERY open item it holds carries an answer.
func expectAnsweredSessionSetIsAllAnswered() {
	By("qualifying a session whose only open card is answered")
	Expect(managerAnsweredSessionSet(Items{
		managerGateTestItem("s1", true),
	})).To(HaveKey("s1"))

	By("not qualifying a session whose open card was never answered")
	Expect(managerAnsweredSessionSet(Items{
		managerGateTestItem("s2", false),
	})).NotTo(HaveKey("s2"))

	By("not qualifying a session holding one answered and one unanswered card")
	Expect(managerAnsweredSessionSet(Items{
		managerGateTestItem("s3", true),
		managerGateTestItem("s3", false),
	})).NotTo(HaveKey("s3"))

	By("ignoring an item that names no session")
	Expect(managerAnsweredSessionSet(Items{
		{ItemID: ItemID("orphan"), State: OpenState},
	})).To(BeEmpty())

	By("returning the empty set for no items")
	Expect(managerAnsweredSessionSet(nil)).To(BeEmpty())
}
