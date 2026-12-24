// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs pin the line-scoped production-touching marker scan: the marker
// is the operator's authored checkbox line, and a body that only discusses the
// phrase never matches.
var _ = Describe("hasProductionTouchingMarker", func() {
	It("matches the marker on its own line in every checkbox state", func() {
		Expect(hasProductionTouchingMarker(
			[]byte(
				"---\nstatus: in_progress\n---\n\n- [ ] ⚠️ production-touching — `make install`\n",
			),
		)).To(BeTrue())
		Expect(hasProductionTouchingMarker(
			[]byte("- [x] ⚠️ production-touching — `make install`\n"),
		)).To(BeTrue())
		Expect(hasProductionTouchingMarker(
			[]byte("- [/] ⚠️ production-touching — `make install`\n"),
		)).To(BeTrue())
		Expect(hasProductionTouchingMarker(
			[]byte("- [ ] production-touching — `make install`\n"),
		)).To(BeTrue())
		Expect(hasProductionTouchingMarker(
			[]byte("  - [ ] ⚠️ production-touching — `make install`\n"),
		)).To(BeTrue())
	})

	It("does not match the phrase in prose or on a non-checkbox bullet", func() {
		Expect(hasProductionTouchingMarker(
			[]byte("- [ ] SC2: a production-touching park renders the Allow / Deny pair\n"),
		)).To(BeFalse())
		Expect(hasProductionTouchingMarker(
			[]byte("The production-touching marker is authored by the operator.\n"),
		)).To(BeFalse())
		Expect(hasProductionTouchingMarker(
			[]byte("- production-touching — `make install`\n"),
		)).To(BeFalse())
		Expect(hasProductionTouchingMarker(
			[]byte("- [ ] quote \"production-touching —\" inside prose\n"),
		)).To(BeFalse())
	})

	It("matches when the marker is on a later line than prose discussing the phrase", func() {
		body := "- [ ] SC1: the production-touching marker is respected\n" +
			"The production-touching marker is authored by the operator\n" +
			"- [ ] ⚠️ production-touching — `make install`\n"
		Expect(hasProductionTouchingMarker([]byte(body))).To(BeTrue())
	})

	It("requires the checkbox and the phrase on one line", func() {
		// The marker is a subtask line; a checkbox ending its line and the phrase
		// opening the next is not the operator's marker form.
		Expect(hasProductionTouchingMarker(
			[]byte("- [ ]\nproduction-touching — `make install`\n"),
		)).To(BeFalse())
	})

	It("returns false for an empty body", func() {
		Expect(hasProductionTouchingMarker(nil)).To(BeFalse())
		Expect(hasProductionTouchingMarker([]byte(""))).To(BeFalse())
	})
})
