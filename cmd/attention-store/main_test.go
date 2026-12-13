// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attention-store", func() {
	// serveStore points the client at a stub returning body+status, restoring any
	// prior ATTENTION_STORE_URL afterwards.
	serveStore := func(status int, body string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		DeferCleanup(srv.Close)
		prior, had := os.LookupEnv("ATTENTION_STORE_URL")
		Expect(os.Setenv("ATTENTION_STORE_URL", srv.URL)).To(Succeed())
		DeferCleanup(func() {
			if had {
				_ = os.Setenv("ATTENTION_STORE_URL", prior)
			} else {
				_ = os.Unsetenv("ATTENTION_STORE_URL")
			}
		})
		return srv
	}

	It("renders the count, per-producer split and cron share", func() {
		serveStore(http.StatusOK, `[
			{"producer_id":"p1","producer_kind":"cron"},
			{"producer_id":"p1","producer_kind":"cron"},
			{"producer_id":"p2","producer_kind":"session"}
		]`)
		var out, errOut bytes.Buffer
		Expect(run([]string{"--limit", "500"}, &out, &errOut)).To(Equal(0))
		Expect(out.String()).To(Equal("Store: 3 open — p1 2, p2 1 · cron 2/3 (67%)\n"))
	})

	It("renders an empty store with an n/a share", func() {
		serveStore(http.StatusOK, `[]`)
		var out, errOut bytes.Buffer
		Expect(run(nil, &out, &errOut)).To(Equal(0))
		Expect(out.String()).To(Equal("Store: 0 open · cron 0/0 (n/a)\n"))
	})

	It("accepts the {items:[...]} envelope", func() {
		serveStore(http.StatusOK, `{"items":[{"producer_id":"a","producer_kind":"cron"}]}`)
		var out, errOut bytes.Buffer
		Expect(run(nil, &out, &errOut)).To(Equal(0))
		Expect(out.String()).To(Equal("Store: 1 open — a 1 · cron 1/1 (100%)\n"))
	})

	It("marks a full page as truncated", func() {
		serveStore(
			http.StatusOK,
			`[{"producer_id":"a","producer_kind":"cron"},{"producer_id":"b","producer_kind":"cron"}]`,
		)
		var out, errOut bytes.Buffer
		Expect(run([]string{"--limit", "2"}, &out, &errOut)).To(Equal(0))
		Expect(
			out.String(),
		).To(Equal("Store: 2 open — a 1, b 1 · cron 2/2 (100%) (truncated at 2)\n"))
	})

	It("emits JSON when asked", func() {
		serveStore(http.StatusOK, `[{"producer_id":"a","producer_kind":"cron"}]`)
		var out, errOut bytes.Buffer
		Expect(run([]string{"--json"}, &out, &errOut)).To(Equal(0))
		var parsed map[string]interface{}
		Expect(json.Unmarshal(out.Bytes(), &parsed)).To(Succeed())
		Expect(parsed["open"]).To(BeNumerically("==", 1))
		Expect(parsed["cron"]).To(BeNumerically("==", 1))
		Expect(parsed["available"]).To(BeTrue())
	})

	It("reports an unreachable store as store unavailable with exit 3", func() {
		srv := serveStore(http.StatusOK, `[]`)
		srv.Close()
		var out, errOut bytes.Buffer
		Expect(run(nil, &out, &errOut)).To(Equal(3))
		Expect(out.String()).To(Equal("store unavailable\n"))
	})

	It("reports a non-200 as store unavailable", func() {
		serveStore(http.StatusInternalServerError, "boom")
		var out, errOut bytes.Buffer
		Expect(run(nil, &out, &errOut)).To(Equal(3))
		Expect(out.String()).To(Equal("store unavailable\n"))
	})
})
