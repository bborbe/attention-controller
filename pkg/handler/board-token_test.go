// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The token is the only proof the answer route accepts for an operator arm, so
// the page must carry it. A silent failure here — page loads, sends no header —
// would leave every board answer unverified with nothing pointing at the cause,
// which is why the injection is asserted directly rather than through the page.
var _ = Describe("Board token", func() {
	It("mints a 256-bit hex token", func() {
		token, err := MintBoardToken()
		Expect(err).To(BeNil())
		Expect(token).To(HaveLen(64))
	})

	It("mints a different token each call", func() {
		first, err := MintBoardToken()
		Expect(err).To(BeNil())
		second, err := MintBoardToken()
		Expect(err).To(BeNil())
		Expect(first).NotTo(Equal(second))
	})

	It("injects the meta tag the page's JavaScript reads", func() {
		document := "<html><head><title>board</title></head><body></body></html>"
		got := injectBoardToken(document, "abc123")
		Expect(got).To(ContainSubstring(`<meta name="board-token" content="abc123">`))
	})

	It("injects nothing when no token is configured", func() {
		document := "<html><head></head></html>"
		Expect(injectBoardToken(document, "")).To(Equal(document))
	})
})
