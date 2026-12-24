// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The capability gate the Stop-hook pointer route reads: a held answer carries
// `pointer_ready: true` only when the pointer may deliver it. An old controller
// leaves the field absent, so the hook stays inert until this half is live.
var _ = Describe("PointerReady", func() {
	answeredAt := libtime.NewCurrentDateTime().Now()

	held := func() Item {
		return Item{
			ItemID:     ItemID("abcdef0123456789abcdef0123456789"),
			ProducerID: ProducerID("11111111-2222-3333-4444-555555555555"),
			State:      OpenState,
			AnsweredAt: &answeredAt,
			AnswerID:   AnswerID("answer-1"),
			Answer:     &Answer{Kind: TextAnswerKind, Value: "Option A"},
			WorkerMode: InteractiveWorkerMode,
		}
	}

	It("is true for a held answer of a tab session", func() {
		Expect(PointerReady(held())).To(BeTrue())
	})

	It("is false when the card is not held (closed or unanswered)", func() {
		closed := held()
		closed.State = ClosedState
		Expect(PointerReady(closed)).To(BeFalse())

		unanswered := held()
		unanswered.AnsweredAt = nil
		Expect(PointerReady(unanswered)).To(BeFalse())

		noGeneration := held()
		noGeneration.AnswerID = ""
		Expect(PointerReady(noGeneration)).To(BeFalse())
	})

	It("is false for a permission card", func() {
		card := held()
		card.AnswerMechanism = PermissionAnswerMechanism
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("is false for a command-approval card", func() {
		card := held()
		card.DedupKey = DedupKey(CommandApprovalDedupPrefix + "abc")
		card.InterruptClass = ApproveInterruptClass
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("is false for a headless worker", func() {
		card := held()
		card.WorkerMode = HeadlessWorkerMode
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("is false for a hidden answer", func() {
		card := held()
		card.Answer = &Answer{Kind: HiddenAnswerKind}
		Expect(PointerReady(card)).To(BeFalse())
	})

	It("marks every pointer-ready item of a read response", func() {
		other := held()
		other.ItemID = ItemID("11111111111111111111111111111111")
		other.AnswerMechanism = PermissionAnswerMechanism
		items := MarkPointerReady(Items{held(), other})
		Expect(items[0].PointerReady).To(BeTrue())
		Expect(items[1].PointerReady).To(BeFalse())
	})
})
