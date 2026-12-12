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

var _ = Describe("PaneClient", func() {
	It("lists panes from the wrapper route", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				Expect(req.Method).To(Equal(http.MethodGet))
				Expect(req.URL.Path).To(Equal("/api/1.0/panes"))
				_, _ = fmt.Fprint(
					resp,
					`{"panes":[{"pane_id":11,"title":"t","tty_name":"/dev/ttys008"}]}`,
				)
			}),
		)
		defer server.Close()

		panes, err := pkg.NewPaneClient(server.URL).List(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(panes).To(HaveKey(11))
		Expect(panes[11].Title).To(Equal("t"))
		Expect(panes[11].TTYName).To(Equal("/dev/ttys008"))
	})

	It("reports a failed listing as an error, never as an empty fleet", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, _ *http.Request) {
				resp.WriteHeader(http.StatusInternalServerError)
			}),
		)
		defer server.Close()

		_, err := pkg.NewPaneClient(server.URL).List(context.Background())
		Expect(err).To(HaveOccurred())
	})

	It("fails rather than reading an empty fleet when no wrapper is configured", func() {
		_, err := pkg.NewPaneClient("").List(context.Background())
		Expect(err).To(HaveOccurred())
	})

	It("activates a pane through the wrapper route", func() {
		var path string
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				path = req.URL.Path
				resp.WriteHeader(http.StatusOK)
			}),
		)
		defer server.Close()

		Expect(pkg.NewPaneClient(server.URL).Activate(context.Background(), "7")).To(Succeed())
		Expect(path).To(Equal("/api/1.0/panes/7/activate"))
	})

	It("maps a 404 activation to a not-live-pane error", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, _ *http.Request) {
				resp.WriteHeader(http.StatusNotFound)
			}),
		)
		defer server.Close()

		Expect(pkg.NewPaneClient(server.URL).Activate(context.Background(), "7")).
			NotTo(Succeed())
	})
})
