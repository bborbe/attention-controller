// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// approveCommandIsOperatorOnly reads the fenced COMMAND and never the card's
// prose. The operator words themselves live in operator-tier.go and are pinned
// by the doc table there; these specs pin only the approve-card edges: the fence
// is required, matching is case-insensitive, and a reason above the fence cannot
// decide the tier.
var _ = Describe("approveCommandIsOperatorOnly", func() {
	It("matches an operator word in the fenced command", func() {
		Expect(approveCommandIsOperatorOnly(
			Payload("```\n/opt/scripts/publish.sh prod agent\n```\n\ncwd: `/tmp`"),
		)).To(BeTrue())
	})

	It("matches case-insensitively", func() {
		Expect(approveCommandIsOperatorOnly(
			Payload("```\nBRANCH=PROD make apply\n```"),
		)).To(BeTrue())
	})

	It("matches the `approve:` word the probe bounds on the left only", func() {
		Expect(approveCommandIsOperatorOnly(
			Payload("```\necho approve: repair\n```"),
		)).To(BeTrue())
	})

	It("reports false for a routine command", func() {
		Expect(approveCommandIsOperatorOnly(
			Payload("```\ngit commit -am \"fix: x\"\n```\n\ncwd: `/tmp`"),
		)).To(BeFalse())
	})

	It("ignores an operator word in the reason above the fence", func() {
		// The reason is producer-authored prose. Reading it would let an alarming
		// reason steal the tier from a routine command.
		Expect(approveCommandIsOperatorOnly(
			Payload("prod deploy of the agent component\n\n```\ngit commit -am \"fix: x\"\n```"),
		)).To(BeFalse())
	})

	It("reports false for a payload carrying no fenced command", func() {
		Expect(approveCommandIsOperatorOnly(Payload("deploy prod?"))).To(BeFalse())
	})
})
