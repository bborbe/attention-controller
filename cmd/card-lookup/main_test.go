// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func mkItem(id, key, state, answered, created string) item {
	return item{
		ItemID:     id,
		DedupKey:   key,
		State:      state,
		AnsweredAt: answered,
		CreatedAt:  created,
		Answer:     map[string]any{"value": "yes-" + id},
	}
}

func runCmd(items []item, key, cmd string) (int, string) {
	var buf bytes.Buffer
	var code int
	switch cmd {
	case "latest":
		code = cmdLatest(items, key, &buf)
	case "recent":
		code = cmdRecent(items, key, &buf)
	default:
		code = cmdList(items, key, &buf)
	}
	return code, buf.String()
}

var _ = Describe("cardsForKey", func() {
	items := []item{
		mkItem(
			"aaaa1111",
			"goal:shared:alpha",
			"answered",
			"2026-12-01T10:00:00Z",
			"2026-12-01T09:00:00Z",
		),
		mkItem(
			"bbbb2222",
			"goal:shared:beta",
			"answered",
			"2026-12-01T10:00:00Z",
			"2026-12-01T09:00:00Z",
		),
	}
	It("matches an exact key", func() {
		cards, err := cardsForKey(items, "goal:shared:alpha")
		Expect(err).To(BeEmpty())
		Expect(cards).To(HaveLen(1))
	})
	It("refuses a prefix matching more than one distinct key", func() {
		_, err := cardsForKey(items, "goal:shared")
		Expect(err).To(ContainSubstring("distinct dedup keys"))
	})
	It("treats a short prefix as no evidence (exact only)", func() {
		cards, err := cardsForKey(items, "goal:s")
		Expect(err).To(BeEmpty())
		Expect(cards).To(BeEmpty())
	})
})

var _ = Describe("cmdLatest", func() {
	It("picks the max answered_at among ANSWERED cards only", func() {
		items := []item{
			mkItem("old00001", "k", "answered", "2026-12-01T10:00:00Z", "2026-12-01T09:00:00Z"),
			mkItem("new00001", "k", "closed", "2026-12-02T10:00:00Z", "2026-12-02T09:00:00Z"),
			mkItem("open0001", "k", "open", "", "2026-12-03T09:00:00Z"),
		}
		code, out := runCmd(items, "k", "latest")
		Expect(code).To(Equal(exitOK))
		Expect(out).To(ContainSubstring("ITEM_ID: new00001"))
	})
	It("refuses a tie on the maximum answered_at", func() {
		items := []item{
			mkItem("aaaaaaaa", "k", "answered", "2026-12-01T10:00:00Z", ""),
			mkItem("bbbbbbbb", "k", "answered", "2026-12-01T10:00:00Z", ""),
		}
		code, out := runCmd(items, "k", "latest")
		Expect(code).To(Equal(exitRefused))
		Expect(out).To(ContainSubstring("share the maximum answered_at"))
	})
	It("reports NO_ANSWERED when none are answered", func() {
		items := []item{mkItem("open0001", "k", "open", "", "2026-12-03T09:00:00Z")}
		code, out := runCmd(items, "k", "latest")
		Expect(code).To(Equal(exitNoCards))
		Expect(out).To(ContainSubstring("NO_ANSWERED:"))
	})
	It("reports NO_CARDS for an unknown key", func() {
		code, out := runCmd(nil, "k", "latest")
		Expect(code).To(Equal(exitNoCards))
		Expect(out).To(ContainSubstring("NO_CARDS:"))
	})
})

var _ = Describe("cmdRecent", func() {
	It("takes the newest card by created_at whatever its state", func() {
		items := []item{
			mkItem("answered1", "k", "answered", "2026-12-01T10:00:00Z", "2026-12-01T09:00:00Z"),
			mkItem("open0001", "k", "open", "", "2026-12-05T09:00:00Z"),
		}
		code, out := runCmd(items, "k", "recent")
		Expect(code).To(Equal(exitOK))
		Expect(out).To(ContainSubstring("ITEM_ID: open0001"))
		Expect(out).To(ContainSubstring("STATE: open"))
	})
	It("reports NO_CREATED_AT when none carry one", func() {
		items := []item{mkItem("x0000001", "k", "answered", "2026-12-01T10:00:00Z", "")}
		code, out := runCmd(items, "k", "recent")
		Expect(code).To(Equal(exitNoCards))
		Expect(out).To(ContainSubstring("NO_CREATED_AT:"))
	})
})

var _ = Describe("cmdList", func() {
	It("lists every card under the key, oldest answer first", func() {
		items := []item{
			mkItem("second01", "k", "answered", "2026-12-02T10:00:00Z", ""),
			mkItem("first001", "k", "answered", "2026-12-01T10:00:00Z", ""),
		}
		code, out := runCmd(items, "k", "list")
		Expect(code).To(Equal(exitOK))
		first := strings.Index(out, "first001")
		second := strings.Index(out, "second01")
		Expect(first).To(BeNumerically("<", second))
		Expect(out).To(ContainSubstring("CARDS: 2"))
	})
})

var _ = Describe("parseTS", func() {
	It("reads a naive stamp as UTC rather than crashing", func() {
		ts := parseTS("2026-12-01T10:00:00")
		Expect(ts).NotTo(BeNil())
		Expect(ts.Location().String()).To(Equal("UTC"))
	})
	It("returns nil for an unparseable stamp", func() {
		Expect(parseTS("not-a-time")).To(BeNil())
	})
	It("returns nil for empty", func() {
		Expect(parseTS("")).To(BeNil())
	})
})

var _ = Describe("fetchHistory", func() {
	It("reads items on 200", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(
				[]byte(
					`[{"item_id":"a","dedup_key":"k","state":"answered","answered_at":"2026-12-01T10:00:00Z"}]`,
				),
			)
		}))
		defer srv.Close()
		var buf bytes.Buffer
		items, code := fetchHistory(context.Background(), srv.URL, 100, &buf)
		Expect(code).To(Equal(exitOK))
		Expect(items).To(HaveLen(1))
	})
	It("treats a non-2xx as FAILED, never as no-cards", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		var buf bytes.Buffer
		items, code := fetchHistory(context.Background(), srv.URL, 100, &buf)
		Expect(code).To(Equal(exitFailed))
		Expect(items).To(BeNil())
		Expect(buf.String()).To(ContainSubstring("FAILED:"))
	})
})
