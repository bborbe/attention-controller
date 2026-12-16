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
})
