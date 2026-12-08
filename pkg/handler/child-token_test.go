// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/handler"
)

// A spawned child is stripped of CLAUDE_CODE_SESSION_ID, so it cannot supply
// resolved_by. The token minted for it at spawn is what proves its own identity
// — and crucially it proves the CHILD's, not the parent's, so the child does not
// collapse into the session that spawned it.
var _ = Describe("ChildTokenRegistry", func() {
	It("verifies a token against the session it was registered for", func() {
		registry := handler.NewChildTokenRegistry()
		registry.Register("child-1", "tok-a")
		Expect(registry.Verify("child-1", "tok-a")).To(BeTrue())
	})

	It("rejects a token presented for a different session", func() {
		registry := handler.NewChildTokenRegistry()
		registry.Register("child-1", "tok-a")
		Expect(registry.Verify("child-2", "tok-a")).To(BeFalse())
	})

	It("rejects an unknown session rather than treating it as a wildcard", func() {
		registry := handler.NewChildTokenRegistry()
		Expect(registry.Verify("nobody", "tok-a")).To(BeFalse())
	})

	It("rejects an empty session or token", func() {
		registry := handler.NewChildTokenRegistry()
		registry.Register("child-1", "tok-a")
		Expect(registry.Verify("", "tok-a")).To(BeFalse())
		Expect(registry.Verify("child-1", "")).To(BeFalse())
	})

	It("stops honouring a token after Forget", func() {
		registry := handler.NewChildTokenRegistry()
		registry.Register("child-1", "tok-a")
		registry.Forget("child-1")
		Expect(registry.Verify("child-1", "tok-a")).To(BeFalse())
	})

	It("replaces the previous token when a session re-registers", func() {
		registry := handler.NewChildTokenRegistry()
		registry.Register("child-1", "tok-a")
		registry.Register("child-1", "tok-b")
		Expect(registry.Verify("child-1", "tok-a")).To(BeFalse())
		Expect(registry.Verify("child-1", "tok-b")).To(BeTrue())
	})
})

var _ = Describe("BoardTokenVerifier child channel", func() {
	It("verifies a child that presents its own registered token", func() {
		registry := handler.NewChildTokenRegistry()
		registry.Register("child-1", "tok-a")
		verifier := &handler.BoardTokenVerifier{ChildTokens: registry}
		got := verifier.VerifyValues(handler.Presented{
			Declared:     "goal manager x",
			ChildSession: "child-1",
			ChildToken:   "tok-a",
		})
		Expect(got.Outcome).To(Equal(handler.AnswererVerified))
		// The child's own session, never the parent's.
		Expect(got.Arm).To(Equal("child-1"))
	})

	It("refuses a child token that does not match the session it names", func() {
		registry := handler.NewChildTokenRegistry()
		registry.Register("child-1", "tok-a")
		verifier := &handler.BoardTokenVerifier{ChildTokens: registry}
		got := verifier.VerifyValues(handler.Presented{
			Declared:     "goal manager x",
			ChildSession: "child-2",
			ChildToken:   "tok-a",
		})
		Expect(got.Outcome).To(Equal(handler.AnswererUnverified))
	})
})
