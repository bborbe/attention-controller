// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Two open cards of DIFFERENT risk classes and one answered. The count is 2, so a
// count that took the dimmed row too (3) fails; the open cards differ in risk
// class, so a predicate hardcoded to one class scores 1; both carry a risk-*
// class, so a predicate still matching the old bare `class="item"` literal
// scores 0.
const boardHTML = `<ul class="items">` +
	`<li class="item risk-decision" data-item-id="aa">open</li>` +
	`<li class="item risk-routine" data-item-id="bb">open</li>` +
	`<li class="item risk-risk dimmed" data-item-id="cc">answered</li>` +
	`</ul>`

// A row-shaped decoy: the board's own script constructs row markup, so a count
// over the raw text is inflated. The script and style bodies carry BOTH shapes —
// the measured attribute read and a row-shaped string — so the strip is what
// keeps the count at 1 rather than 3.
const rowDecoy = `<li class="item risk-risk" data-item-id="zz">`

var scriptedHTML = `<ul class="items">` +
	`<li class="item risk-decision" data-item-id="aa">open</li>` +
	`<li class="item risk-routine dimmed" data-item-id="bb">answered</li>` +
	`</ul>` +
	`<style>/* ` + rowDecoy + ` */</style>` +
	`<script>` +
	`var i = row.getAttribute('data-item-id');` +
	`document.querySelectorAll('li.item').forEach(function (r) {` +
	`var j = r.getAttribute('data-item-id');` +
	`});` +
	`var tpl = '` + rowDecoy + `';` +
	`</script>`

// stubFetcher returns the given page or error, ignoring its arguments.
func stubFetcher(page string, err error) fetcher {
	return func(_ context.Context, _ string, _ time.Duration) (string, error) {
		return page, err
	}
}

var _ = Describe("countOpenCards", func() {
	It("counts open cards and not dimmed ones", func() {
		Expect(countOpenCards(boardHTML)).To(Equal(2))
	})

	It("counts across risk classes", func() {
		for _, risk := range []string{"risk-decision", "risk-risk", "risk-routine"} {
			html := `<li class="item ` + risk + `" data-item-id="x">open</li>`
			Expect(countOpenCards(html)).To(Equal(1), risk)
		}
	})

	It("ignores the string inside script and style", func() {
		Expect(strings.Count(scriptedHTML, "data-item-id")).To(Equal(6))
		Expect(countOpenCards(scriptedHTML)).To(Equal(1))
	})

	It("counts a row without a class as open (fail-safe direction)", func() {
		Expect(countOpenCards(`<li data-item-id="x">open</li>`)).To(Equal(1))
	})

	It("counts an all-answered board as zero", func() {
		Expect(countOpenCards(`<li class="item risk-risk dimmed" data-item-id="bb">answered</li>`)).
			To(Equal(0))
	})

	It("counts an empty board as zero", func() {
		Expect(countOpenCards(`<ul class="items"></ul>`)).To(Equal(0))
	})
})

var _ = Describe("run", func() {
	var stdout, stderr *bytes.Buffer

	BeforeEach(func() {
		stdout = &bytes.Buffer{}
		stderr = &bytes.Buffer{}
	})

	It("prints the count and the URL on success", func() {
		rc := run(context.Background(), stubFetcher(boardHTML, nil), "http://board.test",
			5*time.Second, false, stdout, stderr)
		Expect(rc).To(Equal(exitOK))
		// `Board page: … undimmed cards`, never `Board: … open`.
		Expect(stdout.String()).To(Equal("Board page: 2 undimmed cards — http://board.test\n"))
	})

	It("carries the same count in --json", func() {
		rc := run(context.Background(), stubFetcher(boardHTML, nil), "http://board.test",
			5*time.Second, true, stdout, stderr)
		Expect(rc).To(Equal(exitOK))
		Expect(stdout.String()).To(ContainSubstring(`"open": 2`))
		Expect(stdout.String()).To(ContainSubstring(`"url": "http://board.test"`))
		Expect(stdout.String()).To(ContainSubstring(`"available": true`))
	})

	It("takes the same branch for every unreachable mode", func() {
		fetch := stubFetcher("", errors.New("Connection refused"))
		rc := run(
			context.Background(),
			fetch,
			"http://board.test",
			5*time.Second,
			false,
			stdout,
			stderr,
		)
		Expect(rc).To(Equal(exitUnavailable))
		// The line is the contract; the reason is diagnostics and must not reach stdout.
		Expect(stdout.String()).To(Equal("board unavailable\n"))
		Expect(stderr.String()).NotTo(BeEmpty())
		Expect(stderr.String()).To(ContainSubstring("Connection refused"))
	})
})

var _ = Describe("fetchBoard", func() {
	It("reads the page on 200", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(boardHTML))
		}))
		defer srv.Close()
		page, err := fetchBoard(context.Background(), srv.URL, 5*time.Second)
		Expect(err).To(BeNil())
		Expect(page).To(Equal(boardHTML))
	})

	It("returns an error on non-200", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		_, err := fetchBoard(context.Background(), srv.URL, 5*time.Second)
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("HTTP 500"))
	})
})
