// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("manager gate answered cards from the store", func() {
	It("AnsweredCardFromStoreClears", func() {
		expectAnsweredCardFromStoreClears()
	})
})

// expectAnsweredCardFromStoreClears proves the answered set is produced by the
// real store read rather than by a hand-built fixture: a permission card
// answered on the store is HELD OPEN (State still OpenState, AnsweredAt set),
// reaches store.Read exactly as the wake pass reads it, and turns row 1 into a
// CLEARED for the session that no longer exists.
func expectAnsweredCardFromStoreClears() {
	ctx := context.Background()
	db, err := libboltkv.OpenTemp(ctx)
	Expect(err).To(BeNil())
	defer func() { Expect(db.Close()).To(BeNil()) }()

	store := NewAttentionStore(
		db,
		NewItemIDGenerator(),
		NewAlwaysLiveSessionLivenessChecker(),
		libtime.NewCurrentDateTime(),
		libtime.Duration(15*60*1e9),
	)

	item, err := store.Push(ctx, PushRequest{
		ProducerID:      "session-s1",
		ProducerKind:    SessionProducerKind,
		LivenessRef:     LivenessRef("session:s1"),
		DedupKey:        "answered-gate",
		InterruptClass:  "approve",
		Payload:         "deploy prod?",
		AnswerMechanism: PermissionAnswerMechanism,
	})
	Expect(err).To(BeNil())

	By("answering the card, which a permission card holds open")
	_, err = store.Answer(
		ctx, item.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
	)
	Expect(err).To(BeNil())

	By("reading the open set the way the wake pass reads it")
	items, err := store.Read(ctx)
	Expect(err).To(BeNil())

	By("producing both sets from that one read")
	open := managerOpenSessionSet(items)
	answered := managerAnsweredSessionSet(items)
	Expect(open).To(HaveKey("s1"))
	Expect(answered).To(HaveKey("s1"))

	By("clearing row 1 for the dead session that holds the answered card")
	decision, reason := managerGateVerdict(managerGateInput{
		CloserKnown:   true,
		CloserBody:    "nothing",
		SessionID:     "s1",
		OpenItems:     open,
		AnsweredItems: answered,
	})
	Expect(decision).To(Equal(ManagerGateCleared))
	Expect(reason).To(Equal("unregistered:answered"))

	By("still holding the same card when the store read reports it unanswered")
	unanswered := managerAnsweredSessionSet(Items{
		managerGateTestItem("s1", false),
	})
	decision, reason = managerGateVerdict(managerGateInput{
		CloserKnown:   true,
		CloserBody:    "nothing",
		SessionID:     "s1",
		OpenItems:     open,
		AnsweredItems: unanswered,
	})
	Expect(decision).To(Equal(ManagerGateHeld))
	Expect(reason).To(Equal("unregistered"))
}
