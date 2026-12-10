// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func mkItem(producer, itemID, state string) item {
	return item{"producer_id": producer, "item_id": itemID, "state": state}
}

var _ = Describe("normalizeCloser", func() {
	It("strips the 👤 You: prefix", func() {
		Expect(normalizeCloser("👤 You: pick — 1. X")).To(Equal("pick — 1. X"))
	})
	It("strips markdown emphasis and entities", func() {
		Expect(normalizeCloser("**👤 You:** &nbsp;&nbsp;approve: z")).To(Equal("approve: z"))
	})
	It("strips a leading emoji marker", func() {
		Expect(normalizeCloser("⚠️ pick — a")).To(Equal("pick — a"))
	})
})

var _ = Describe("isWaitingAsk", func() {
	It("is true for the four waiting verbs", func() {
		for _, c := range []string{"pick — a", "review: b", "approve: c", "you run: d"} {
			Expect(isWaitingAsk(c)).To(BeTrue(), c)
		}
	})
	It("is false for a status line or a finished session", func() {
		for _, c := range []string{"done — all green", "waiting for CI", "Review complete — nothing needed"} {
			Expect(isWaitingAsk(c)).To(BeFalse(), c)
		}
	})
})

var _ = Describe("verdict", func() {
	open := []item{
		mkItem("sid-1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "open"),
		mkItem("sid-2", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "closed"),
	}
	It("is UNKNOWN with no session id", func() {
		v, _ := verdict("pick — a", "", open)
		Expect(v).To(Equal(unknown))
	})
	It("is NOT-AN-ASK for a non-waiting closer", func() {
		v, _ := verdict("done — all green", "sid-1", open)
		Expect(v).To(Equal(notAnAsk))
	})
	It("is CARD when the named id is open", func() {
		v, d := verdict("review: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sid-x", open)
		Expect(v).To(Equal(card))
		Expect(d).To(ContainSubstring("which is open"))
	})
	It("is NO-CARD when the named id is not held open", func() {
		v, d := verdict("review: cccccccccccccccccccccccccccccccc", "sid-1", open)
		Expect(v).To(Equal(noCard))
		Expect(d).To(ContainSubstring("does not hold open"))
	})
	It("is CARD when the id-less closer's session has an open card", func() {
		v, d := verdict("pick — 1. X · 2. Y", "sid-1", open)
		Expect(v).To(Equal(card))
		Expect(d).To(ContainSubstring("open card aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	})
	It("is NO-CARD when the id-less closer's session has no card", func() {
		v, _ := verdict("pick — 1. X · 2. Y", "sid-none", open)
		Expect(v).To(Equal(noCard))
	})
})

var _ = Describe("openItems", func() {
	It("filters to open items", func() {
		open, err := openItems([]item{
			mkItem("a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "open"),
			mkItem("b", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "closed"),
		})
		Expect(err).To(BeNil())
		Expect(open).To(HaveLen(1))
	})
	It("refuses an open item with no item_id (UNKNOWN, not no-cards)", func() {
		_, err := openItems([]item{{"state": "open"}})
		Expect(err).NotTo(BeNil())
	})
	It("refuses a non-object element", func() {
		_, err := openItems([]item{nil})
		Expect(err).NotTo(BeNil())
	})
})

var _ = Describe("fetchOpen", func() {
	It("returns an error on non-2xx (UNKNOWN, never NO-CARD)", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		_, err := fetchOpen(context.Background(), srv.URL, 2*time.Second)
		Expect(err).NotTo(BeNil())
	})
})
