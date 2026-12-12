// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("sweep gate open-gate predicate", func() {
	gate := func(mechanism AnswerMechanism, state State, askTool string) Item {
		return Item{AnswerMechanism: mechanism, State: state, AskTool: askTool}
	}

	It("counts an open permission prompt raised by a tool", func() {
		Expect(sweepGateIsOpenGate(
			gate(PermissionAnswerMechanism, OpenState, "Bash"),
		)).To(BeTrue())
	})

	It("counts an open question raised by a tool", func() {
		Expect(sweepGateIsOpenGate(
			gate(MessageAnswerMechanism, OpenState, "AskUserQuestion"),
		)).To(BeTrue())
	})

	It("does not count a Stop closer, which carries no tool", func() {
		// ⚠️ The load-bearing case: the Stop panel and a real question both arrive as
		// `message`, so only the recorded tool name separates them. Counting it would
		// park every session that merely ended its turn.
		Expect(sweepGateIsOpenGate(
			gate(MessageAnswerMechanism, OpenState, ""),
		)).To(BeFalse())
	})

	It("does not count an ack item", func() {
		Expect(sweepGateIsOpenGate(
			gate(AckAnswerMechanism, OpenState, "Bash"),
		)).To(BeFalse())
	})

	It("does not count an answered item", func() {
		Expect(sweepGateIsOpenGate(
			gate(PermissionAnswerMechanism, AnsweredState, "Bash"),
		)).To(BeFalse())
	})

	It("does not count a closed item", func() {
		Expect(sweepGateIsOpenGate(
			gate(PermissionAnswerMechanism, ClosedState, "Bash"),
		)).To(BeFalse())
	})
})
