// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package attnlogpanes

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Attnlogpanes Suite")
}

var _ = Describe("lister", func() {
	It("parses a pane listing from the wrapper route", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				Expect(req.URL.Path).To(Equal("/api/1.0/panes"))
				_, _ = fmt.Fprint(resp, `{"panes":[{"pane_id":1,"title":"one"},`+
					`{"pane_id":2,"title":"two"}]}`)
			}),
		)
		defer server.Close()

		titles, err := New(server.URL).ListPanes()
		Expect(err).To(BeNil())
		Expect(titles).To(Equal(map[int]string{1: "one", 2: "two"}))
	})

	It("fails on a malformed listing", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(resp, `not json`)
			}),
		)
		defer server.Close()

		_, err := New(server.URL).ListPanes()
		Expect(err).NotTo(BeNil())
	})

	It("fails on a non-200 listing", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, _ *http.Request) {
				resp.WriteHeader(http.StatusInternalServerError)
			}),
		)
		defer server.Close()

		_, err := New(server.URL).ListPanes()
		Expect(err).NotTo(BeNil())
	})

	It("fails rather than reading an empty fleet with no wrapper configured", func() {
		_, err := New("").ListPanes()
		Expect(err).NotTo(BeNil())
	})
})
