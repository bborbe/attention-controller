// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg/handler"
)

var _ = Describe("BoardTokenVerifier", func() {
	// request builds the request the answer route would see. No body is needed:
	// the verifier reads only the header and the resolved_by it is handed.
	request := func(boardToken string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/answer", nil)
		if boardToken != "" {
			req.Header.Set(handler.BoardTokenHeader, boardToken)
		}
		return req
	}

	It("leaves a bare declaration unverified", func() {
		verifier := &handler.BoardTokenVerifier{}
		got := verifier.Verify(request(""), "operator", "")
		Expect(got.Verified).To(BeFalse())
		Expect(got.Arm).To(Equal("operator"))
	})

	It("verifies the operator channel when the board token matches", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		got := verifier.Verify(request("s3cret"), "anything-at-all", "")
		Expect(got.Verified).To(BeTrue())
		// The channel wins over the claim: the controller records what it could
		// prove, not what the body asserted.
		Expect(got.Arm).To(Equal("operator"))
	})

	It("refuses a wrong board token", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		got := verifier.Verify(request("wrong"), "operator", "")
		Expect(got.Verified).To(BeFalse())
	})

	It("verifies a manager answer whose resolved_by is a live session", func() {
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		verifier := &handler.BoardTokenVerifier{Liveness: liveness}
		got := verifier.Verify(request(""), "supervisor", "session-42")
		Expect(got.Verified).To(BeTrue())
		Expect(got.Arm).To(Equal("supervisor"))
	})

	It("leaves a manager answer unverified when resolved_by is not live", func() {
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(false)
		verifier := &handler.BoardTokenVerifier{Liveness: liveness}
		got := verifier.Verify(request(""), "supervisor", "session-42")
		Expect(got.Verified).To(BeFalse())
	})
})
