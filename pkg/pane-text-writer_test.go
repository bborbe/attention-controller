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

var _ = Describe("WrapperPaneTextWriter", func() {
	It("reads pane text through the wrapper route", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				Expect(req.Method).To(Equal(http.MethodGet))
				Expect(req.URL.Path).To(Equal("/api/1.0/panes/1/text"))
				_, _ = fmt.Fprint(resp, `{"text":"❯ \n"}`)
			}),
		)
		defer server.Close()

		writer := pkg.NewWrapperPaneTextWriter(pkg.NewPaneClient(server.URL))
		text, ok := writer.Text(context.Background(), 1)
		Expect(ok).To(BeTrue())
		Expect(text).To(ContainSubstring("❯"))
	})

	It("reports an unreadable pane as not read", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, _ *http.Request) {
				resp.WriteHeader(http.StatusInternalServerError)
			}),
		)
		defer server.Close()

		writer := pkg.NewWrapperPaneTextWriter(pkg.NewPaneClient(server.URL))
		_, ok := writer.Text(context.Background(), 1)
		Expect(ok).To(BeFalse())
	})

	It("sends text without submitting it", func() {
		var body string
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				Expect(req.Method).To(Equal(http.MethodPost))
				Expect(req.URL.Path).To(Equal("/api/1.0/panes/3/text"))
				buf := make([]byte, req.ContentLength)
				_, _ = req.Body.Read(buf)
				body = string(buf)
				resp.WriteHeader(http.StatusOK)
			}),
		)
		defer server.Close()

		writer := pkg.NewWrapperPaneTextWriter(pkg.NewPaneClient(server.URL))
		Expect(writer.SendText(context.Background(), 3, "answer")).To(Succeed())
		Expect(body).To(ContainSubstring(`"text":"answer"`))
	})
})
