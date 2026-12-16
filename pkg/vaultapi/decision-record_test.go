// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

var _ = Describe("PageExists", func() {
	var (
		ctx     context.Context
		server  *httptest.Server
		status  int
		lastURL string
		lastSec string
		lastQ   string
	)

	BeforeEach(func() {
		ctx = context.Background()
		status = http.StatusOK
		server = httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				lastURL = r.URL.Path
				lastSec = r.Header.Get("X-Gateway-Secret")
				lastQ = r.URL.Query().Get("vault")
				w.WriteHeader(status)
				if status == http.StatusOK {
					_, _ = w.Write([]byte(`{"path":"25 Tasks/Demo Task.md","content":"body"}`))
				}
			},
		))
	})

	AfterEach(func() {
		server.Close()
	})

	It("answers true for a 200 and sends the escaped path, vault and secret", func() {
		lookup := vaultapi.NewPageLookup(server.URL, "secret")

		exists, err := lookup.PageExists(ctx, "private-personal", "25 Tasks/Demo Task.md")

		Expect(err).To(BeNil())
		Expect(exists).To(BeTrue())
		Expect(lastURL).To(Equal("/api/v1/pages/25 Tasks/Demo Task.md"))
		Expect(lastSec).To(Equal("secret"))
		Expect(lastQ).To(Equal("private-personal"))
	})

	It("answers false for a 404", func() {
		status = http.StatusNotFound
		lookup := vaultapi.NewPageLookup(server.URL, "secret")

		exists, err := lookup.PageExists(ctx, "private-personal", "25 Tasks/Missing.md")

		Expect(err).To(BeNil())
		Expect(exists).To(BeFalse())
	})

	It("returns an error for a 500 so the caller fails closed rather than reading it as absent", func() {
		status = http.StatusInternalServerError
		lookup := vaultapi.NewPageLookup(server.URL, "secret")

		_, err := lookup.PageExists(ctx, "private-personal", "25 Tasks/Demo Task.md")

		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("CreateDecisionRecord", func() {
	var (
		ctx         context.Context
		server      *httptest.Server
		status      int
		response    string
		lastMethod  string
		lastPath    string
		lastSec     string
		lastContent string
		lastBody    vaultapi.DecisionRecordRequest
	)

	BeforeEach(func() {
		ctx = context.Background()
		status = http.StatusCreated
		response = `{"path":"50 Knowledge Base/2026-12-16 - Title.md","created":true}`
		server = httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				lastMethod = r.Method
				lastPath = r.URL.Path
				lastSec = r.Header.Get("X-Gateway-Secret")
				lastContent = r.Header.Get("Content-Type")
				Expect(json.NewDecoder(r.Body).Decode(&lastBody)).To(Succeed())
				w.WriteHeader(status)
				_, _ = w.Write([]byte(response))
			},
		))
	})

	AfterEach(func() {
		server.Close()
	})

	It("posts the request as JSON and decodes the created page", func() {
		creator := vaultapi.NewDecisionRecordCreator(server.URL, "secret")

		result, err := creator.CreateDecisionRecord(ctx, vaultapi.DecisionRecordRequest{
			Title:    "Title",
			DedupKey: "dedup-1",
			Content:  "---\ndedup_key: dedup-1\n---\n\n# Question\n",
		})

		Expect(err).To(BeNil())
		Expect(lastMethod).To(Equal(http.MethodPost))
		Expect(lastPath).To(Equal("/api/v1/decision-records"))
		Expect(lastSec).To(Equal("secret"))
		Expect(lastContent).To(Equal("application/json"))
		Expect(lastBody.Title).To(Equal("Title"))
		Expect(lastBody.DedupKey).To(Equal("dedup-1"))
		Expect(lastBody.Content).To(ContainSubstring("# Question"))
		Expect(result.Path).To(Equal("50 Knowledge Base/2026-12-16 - Title.md"))
		Expect(result.Created).To(BeTrue())
	})

	It("returns an error for a non-2xx answer", func() {
		status = http.StatusBadGateway
		response = `{"error":"git_rest_failed"}`
		creator := vaultapi.NewDecisionRecordCreator(server.URL, "secret")

		_, err := creator.CreateDecisionRecord(ctx, vaultapi.DecisionRecordRequest{
			Title:   "Title",
			Content: "body",
		})

		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("CachedPageLookup", func() {
	It("reuses an answer within the TTL, expires it, and does not cache an error", func() {
		ctx := context.Background()
		clock := libtime.NewCurrentDateTime()
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		clock.SetNow(libtime.DateTime(now))
		calls := 0
		exists := true
		failing := false
		underlying := pageLookupFunc(func(_ context.Context, _, _ string) (bool, error) {
			calls++
			if failing {
				return false, errors.New("boom")
			}
			return exists, nil
		})
		cached := vaultapi.NewCachedPageLookup(underlying, time.Minute, clock)

		first, err := cached.PageExists(ctx, "v", "25 Tasks/A.md")
		Expect(err).To(BeNil())
		Expect(first).To(BeTrue())
		second, err := cached.PageExists(ctx, "v", "25 Tasks/A.md")
		Expect(err).To(BeNil())
		Expect(second).To(BeTrue())
		Expect(calls).To(Equal(1))

		// A different key is a separate cache entry.
		exists = false
		third, err := cached.PageExists(ctx, "v", "25 Tasks/B.md")
		Expect(err).To(BeNil())
		Expect(third).To(BeFalse())
		Expect(calls).To(Equal(2))

		// Past the TTL the entry is re-fetched.
		clock.SetNow(libtime.DateTime(now.Add(2 * time.Minute)))
		exists = true
		fourth, err := cached.PageExists(ctx, "v", "25 Tasks/B.md")
		Expect(err).To(BeNil())
		Expect(fourth).To(BeTrue())
		Expect(calls).To(Equal(3))

		// An error is never cached: the next call retries the lookup.
		failing = true
		_, err = cached.PageExists(ctx, "v", "25 Tasks/C.md")
		Expect(err).To(HaveOccurred())
		failing = false
		exists = false
		fifth, err := cached.PageExists(ctx, "v", "25 Tasks/C.md")
		Expect(err).To(BeNil())
		Expect(fifth).To(BeFalse())
		Expect(calls).To(Equal(5))
	})

	It("coalesces concurrent lookups for one key onto one call", func() {
		ctx := context.Background()
		clock := libtime.NewCurrentDateTime()
		started := make(chan struct{})
		release := make(chan struct{})
		calls := 0
		underlying := pageLookupFunc(func(_ context.Context, _, _ string) (bool, error) {
			calls++
			close(started)
			<-release
			return true, nil
		})
		cached := vaultapi.NewCachedPageLookup(underlying, time.Minute, clock)

		results := make(chan bool, 2)
		go func() {
			exists, err := cached.PageExists(ctx, "v", "25 Tasks/A.md")
			Expect(err).To(BeNil())
			results <- exists
		}()
		<-started
		go func() {
			exists, err := cached.PageExists(ctx, "v", "25 Tasks/A.md")
			Expect(err).To(BeNil())
			results <- exists
		}()
		// Give the second caller time to join the in-flight lookup.
		time.Sleep(20 * time.Millisecond)
		close(release)

		Expect(<-results).To(BeTrue())
		Expect(<-results).To(BeTrue())
		Expect(calls).To(Equal(1))
	})
})

type pageLookupFunc func(ctx context.Context, vault, path string) (bool, error)

func (f pageLookupFunc) PageExists(ctx context.Context, vault, path string) (bool, error) {
	return f(ctx, vault, path)
}
