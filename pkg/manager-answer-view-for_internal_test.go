// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("managerAnswerViewFor", func() {
	answerAt := libtime.DateTime(stdtime.Date(2026, 12, 16, 10, 5, 0, 0, stdtime.UTC))
	parkSince := libtime.DateTime(stdtime.Date(2026, 12, 16, 10, 0, 0, 0, stdtime.UTC))

	It("ReturnsNilForANilView", func() {
		var view *ManagerAnswerView
		Expect(view.managerAnswerViewFor([]ProducerID{"worker-1-aaaa"})).To(BeNil())
	})

	It("KeepsOnlyTheManagersOwnProducersAndTheirSessionAliases", func() {
		view := &ManagerAnswerView{ByProducer: map[string]ManagerParkAnswer{
			"worker-1-aaaa": {ItemID: "item-1", AnsweredAt: answerAt, Answer: "yes"},
			"worker-1":      {ItemID: "item-1", AnsweredAt: answerAt, Answer: "yes"},
			"worker-2-bbbb": {ItemID: "item-2", AnsweredAt: answerAt, Answer: "no"},
			"worker-2":      {ItemID: "item-2", AnsweredAt: answerAt, Answer: "no"},
		}}

		filtered := view.managerAnswerViewFor([]ProducerID{"worker-1-aaaa"})

		Expect(filtered).NotTo(BeNil())
		Expect(filtered.ByProducer).To(HaveLen(2))
		Expect(filtered.ByProducer).To(HaveKey("worker-1-aaaa"))
		Expect(filtered.ByProducer).To(HaveKey("worker-1"))
		Expect(filtered.ByProducer).NotTo(HaveKey("worker-2-bbbb"))
		Expect(filtered.ByProducer).NotTo(HaveKey("worker-2"))

		By("suppressing the manager's re-post through its own alias key")
		Expect(managerAnswerSuppresses(
			filtered,
			"worker-1",
			"worker-1-aaaa",
			map[string]libtime.DateTime{"worker-1": parkSince},
		)).To(BeTrue())
	})

	It("KeepsAnAliasOnlyEntryForItsOwningProducer", func() {
		view := &ManagerAnswerView{ByProducer: map[string]ManagerParkAnswer{
			"worker-1": {ItemID: "item-1", AnsweredAt: answerAt, Answer: "yes"},
		}}

		filtered := view.managerAnswerViewFor([]ProducerID{"worker-1-aaaa"})

		Expect(filtered).NotTo(BeNil())
		Expect(filtered.ByProducer).To(HaveKey("worker-1"))
	})

	It("DoesNotAdmitAnotherManagersAliasWhenProducerIdsShareAPrefix", func() {
		// Two producer ids share the 8-char prefix "worker-1". The alias key
		// "worker-1" belongs to worker-1-bbbb's park row, so worker-1-aaaa's
		// manager must not receive it.
		view := &ManagerAnswerView{
			ByProducer: map[string]ManagerParkAnswer{
				"worker-1-aaaa": {ItemID: "item-a", AnsweredAt: answerAt, Answer: "yes"},
				"worker-1-bbbb": {ItemID: "item-b", AnsweredAt: answerAt, Answer: "no"},
				"worker-1":      {ItemID: "item-b", AnsweredAt: answerAt, Answer: "no"},
			},
			AliasProducer: map[string]string{"worker-1": "worker-1-bbbb"},
		}

		mgrA := view.managerAnswerViewFor([]ProducerID{"worker-1-aaaa"})
		Expect(mgrA).NotTo(BeNil())
		Expect(mgrA.ByProducer).To(HaveKey("worker-1-aaaa"))
		Expect(mgrA.ByProducer).NotTo(HaveKey("worker-1"))
		Expect(mgrA.ByProducer).NotTo(HaveKey("worker-1-bbbb"))

		mgrB := view.managerAnswerViewFor([]ProducerID{"worker-1-bbbb"})
		Expect(mgrB).NotTo(BeNil())
		Expect(mgrB.ByProducer).To(HaveKey("worker-1-bbbb"))
		Expect(mgrB.ByProducer).To(HaveKey("worker-1"))
		Expect(mgrB.ByProducer).NotTo(HaveKey("worker-1-aaaa"))
	})
})
