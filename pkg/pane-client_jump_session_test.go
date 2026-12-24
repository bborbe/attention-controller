// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("PaneClient JumpSession", func() {
	jump := func(status int) (string, error) {
		var requested string
		server := httptest.NewServer(http.HandlerFunc(
			func(resp http.ResponseWriter, req *http.Request) {
				requested = req.Method + " " + req.URL.Path
				resp.WriteHeader(status)
			},
		))
		defer server.Close()
		err := pkg.NewPaneClient(server.URL).JumpSession(context.Background(), "session-a")
		return requested, err
	}

	It("posts to the wrapper's session jump", func() {
		requested, err := jump(http.StatusOK)
		Expect(err).NotTo(HaveOccurred())
		Expect(requested).To(Equal("POST /api/1.0/sessions/session-a/jump"))
	})

	It("says so when no terminal shows the session", func() {
		_, err := jump(http.StatusNotFound)
		Expect(err).To(MatchError(ContainSubstring("no terminal shows session session-a")))
	})

	It("reports a failed jump", func() {
		_, err := jump(http.StatusBadGateway)
		Expect(err).To(MatchError(ContainSubstring("answered 502")))
	})
})
