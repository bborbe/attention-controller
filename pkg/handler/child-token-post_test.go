// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/handler"
)

// The registration endpoint IS the trust decision: whoever can bind a token to a
// session can be recorded as that session. These specs pin that it is closed
// unless the spawner proves it may speak for the child.
var _ = Describe("ChildTokenPostHandler", func() {
	const spawnerToken = "spawner-secret"

	post := func(registry *handler.ChildTokenRegistry, presented, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention-child-token",
			strings.NewReader(body),
		)
		req.Header.Set("Content-Type", "application/json")
		if presented != "" {
			req.Header.Set(handler.SpawnerTokenHeader, presented)
		}
		rec := httptest.NewRecorder()
		handler.NewChildTokenPostHandler(registry, spawnerToken).ServeHTTP(rec, req)
		return rec
	}

	It("registers when the spawner token matches", func() {
		registry := handler.NewChildTokenRegistry()
		rec := post(registry, spawnerToken, `{"session_id":"child-1","token":"tok-a"}`)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(registry.Verify("child-1", "tok-a")).To(BeTrue())
	})

	// Without this the whole feature is a forgery primitive: any caller could
	// rebind another child's session and then answer as it.
	It("refuses a caller that does not present the spawner token", func() {
		registry := handler.NewChildTokenRegistry()
		rec := post(registry, "", `{"session_id":"child-1","token":"tok-a"}`)
		Expect(rec.Code).To(Equal(http.StatusUnauthorized))
		Expect(registry.Verify("child-1", "tok-a")).To(BeFalse())
	})

	It("refuses a wrong spawner token", func() {
		registry := handler.NewChildTokenRegistry()
		rec := post(registry, "wrong", `{"session_id":"child-1","token":"tok-a"}`)
		Expect(rec.Code).To(Equal(http.StatusUnauthorized))
		Expect(registry.Verify("child-1", "tok-a")).To(BeFalse())
	})

	It("refuses a body missing either half", func() {
		registry := handler.NewChildTokenRegistry()
		Expect(post(registry, spawnerToken, `{"session_id":"child-1"}`).Code).
			To(Equal(http.StatusBadRequest))
		Expect(post(registry, spawnerToken, `{"token":"tok-a"}`).Code).
			To(Equal(http.StatusBadRequest))
	})

	It("refuses an undecodable body", func() {
		registry := handler.NewChildTokenRegistry()
		Expect(post(registry, spawnerToken, `not json`).Code).To(Equal(http.StatusBadRequest))
	})

	// Fail closed: with no spawner token configured the route must not answer
	// success for a registration that cannot be authorised.
	It("refuses every registration when no spawner token is configured", func() {
		registry := handler.NewChildTokenRegistry()
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/1.0/attention-child-token",
			strings.NewReader(`{"session_id":"child-1","token":"tok-a"}`),
		)
		rec := httptest.NewRecorder()
		handler.NewChildTokenPostHandler(registry, "").ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(registry.Verify("child-1", "tok-a")).To(BeFalse())
	})
})
