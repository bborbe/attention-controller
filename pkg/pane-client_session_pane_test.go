// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("PaneClient session pane", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	It("returns the pane id the wrapper resolved for the session", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				Expect(req.Method).To(Equal(http.MethodGet))
				Expect(req.URL.Path).To(Equal("/api/1.0/sessions/" + sessionID + "/pane"))
				_, _ = fmt.Fprint(
					resp,
					`{"session_id":"`+sessionID+`","pane_id":"361","window_id":null,"tab_name":"t"}`,
				)
			}),
		)
		defer server.Close()

		res, err := pkg.NewPaneClient(server.URL).SessionPane(context.Background(), sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Found).To(BeTrue())
		Expect(res.PaneID).To(Equal(361))
	})

	It("reports a 404 as not found carrying the wrapper's reason", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, _ *http.Request) {
				resp.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(
					resp,
					`{"error":{"code":"Not Found","message":"no-pane: session \"`+sessionID+`\" has no pane"}}`,
				)
			}),
		)
		defer server.Close()

		res, err := pkg.NewPaneClient(server.URL).SessionPane(context.Background(), sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Found).To(BeFalse())
		Expect(res.Reason).To(ContainSubstring("has no pane"))
	})

	It("returns an error when the wrapper answers 500", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, _ *http.Request) {
				resp.WriteHeader(http.StatusInternalServerError)
			}),
		)
		defer server.Close()

		_, err := pkg.NewPaneClient(server.URL).SessionPane(context.Background(), sessionID)
		Expect(err).To(HaveOccurred())
	})

	It("returns an error when no wrapper is configured", func() {
		_, err := pkg.NewPaneClient("").SessionPane(context.Background(), sessionID)
		Expect(err).To(HaveOccurred())
	})
})
