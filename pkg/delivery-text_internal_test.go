// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// deliveryText is the watcher's answer-carrying text. answerText reads Decision
// and Answer only; a question-bearing item carries its content in Answers, so
// without the fallback deliverable() never selects it and deliver() returns
// before the carrier runs — the card stays held open forever.
var _ = Describe("deliveryText", func() {
	It("renders question-bearing answers that answerText does not read", func() {
		item := Item{
			Answers: Answers{
				{Question: "Alpha", Answer: Answer{Kind: TextAnswerKind, Value: "a1"}},
				{Question: "Beta", Answer: Answer{Kind: OptionAnswerKind, Value: "b2"}},
			},
		}

		text, ok := deliveryText(item)

		Expect(ok).To(BeTrue())
		Expect(text).To(Equal("Alpha: a1\nBeta: b2"))
	})

	It("keeps the single-answer text unchanged", func() {
		item := Item{Answer: &Answer{Kind: TextAnswerKind, Value: "hello"}}

		text, ok := deliveryText(item)

		Expect(ok).To(BeTrue())
		Expect(text).To(Equal("hello"))
	})

	It("reports nothing to carry when every answer is hidden", func() {
		item := Item{
			Answers: Answers{
				{Question: "Alpha", Answer: Answer{Kind: HiddenAnswerKind}},
			},
		}

		_, ok := deliveryText(item)

		Expect(ok).To(BeFalse())
	})
})
