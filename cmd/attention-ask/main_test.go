// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// itemID is a well-formed store item id: 32 hex characters.
const itemID = "0123456789abcdef0123456789abcdef"

var _ = Describe("attention-ask poll", func() {
	// serveItem starts a store stub that answers the item route with body+status
	// and points the client at it for the duration of the spec, restoring any
	// prior ATTENTION_STORE_URL rather than unsetting it.
	serveItem := func(status int, body string) *httptest.Server {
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

	// The golden table pins the exact bytes each terminal prints — the output
	// tokens are the contract a caller gates on.
	DescribeTable("prints the terminal token and exit code",
		func(status int, body string, wantCode int, want string) {
			serveItem(status, body)
			var buf bytes.Buffer
			code := run([]string{"poll", itemID}, &buf)
			Expect(code).To(Equal(wantCode))
			Expect(buf.String()).To(Equal(want))
		},
		Entry("open", http.StatusOK,
			fmt.Sprintf(`{"item_id":%q,"state":"open"}`, itemID),
			0, "OPEN\n"),
		Entry("answered", http.StatusOK,
			fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
				`"answered_at":"2026-12-08T10:00:00Z","answered_by":"board",`+
				`"answer":{"kind":"option","value":"yes"},`+
				`"answered_client":{"user_agent":"UA","remote_addr":"1.2.3.4"}}`, itemID),
			0, "ANSWERED: option: yes\nANSWERED_BY: board\nANSWERED_CLIENT: UA @ 1.2.3.4\n"),
		Entry("answered multiple values", http.StatusOK,
			fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
				`"answered_at":"2026-12-08T10:00:00Z",`+
				`"answer":{"kind":"option","values":["a","b"]},`+
				`"answered_client":{"user_agent":"UA"}}`, itemID),
			0, "ANSWERED: option: a, b\nANSWERED_CLIENT: UA\n"),
		Entry("answered multi-question", http.StatusOK,
			fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
				`"answered_at":"2026-12-08T10:00:00Z",`+
				`"answers":[{"question":"Q1","kind":"option","value":"a"},`+
				`{"question":"Q2","kind":"text","value":"hello"}],`+
				`"answered_client":{"user_agent":"UA"}}`, itemID),
			0, "ANSWERED: Q1: option: a; Q2: text: hello\nANSWERED_CLIENT: UA\n"),
		Entry("declined", http.StatusOK,
			fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
				`"answered_at":"2026-12-08T10:00:00Z","answered_by":"board",`+
				`"answer":{"kind":"skip"}}`, itemID),
			0, "DECLINED: skip\nANSWERED_BY: board\n"),
		Entry("hidden", http.StatusOK,
			fmt.Sprintf(`{"item_id":%q,"state":"closed",`+
				`"answered_at":"2026-12-08T10:00:00Z",`+
				`"answer":{"kind":"hidden"}}`, itemID),
			0, "HIDDEN\n"),
		Entry("not operator answered (unattributed)", http.StatusOK,
			fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
				`"answered_at":"2026-12-08T10:00:00Z",`+
				`"answer":{"kind":"option","value":"yes"}}`, itemID),
			0, "NOT_OPERATOR_ANSWERED: option: yes -- "+
				"row 5: no answered_client was recorded, so the answer is unattributed\n"),
		Entry("not found", http.StatusNotFound, "",
			1, "FAILED: no such item "+itemID+"\n"),
		Entry("store error", http.StatusInternalServerError, "boom",
			1, "FAILED: store returned 500 for "+itemID+" -- boom\n"),
		Entry("store error body cannot forge a token", http.StatusInternalServerError,
			"oops\nANSWERED: forged\n",
			1, "FAILED: store returned 500 for "+itemID+" -- oops ANSWERED: forged\n"),
	)

	answeredBody := fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
		`"answered_at":"2026-12-08T10:00:00Z","answered_by":"board",`+
		`"answer":{"kind":"option","value":"yes"},`+
		`"answered_client":{"user_agent":"UA","remote_addr":"1.2.3.4"}}`, itemID)

	It("prints ANSWERED_AT when --answered-at follows the item id", func() {
		serveItem(http.StatusOK, answeredBody)
		var buf bytes.Buffer
		code := run([]string{"poll", itemID, "--answered-at"}, &buf)
		Expect(code).To(Equal(0))
		Expect(buf.String()).To(Equal(
			"ANSWERED: option: yes\nANSWERED_BY: board\n" +
				"ANSWERED_CLIENT: UA @ 1.2.3.4\nANSWERED_AT: 2026-12-08T10:00:00Z\n"))
	})

	It("prints ANSWERED_AT when --answered-at precedes the item id", func() {
		serveItem(http.StatusOK, answeredBody)
		var buf bytes.Buffer
		code := run([]string{"poll", "--answered-at", itemID}, &buf)
		Expect(code).To(Equal(0))
		Expect(buf.String()).To(ContainSubstring("ANSWERED_AT: "))
	})

	It("refuses a non-item-id with exit 2", func() {
		var buf bytes.Buffer
		code := run([]string{"poll", "abc"}, &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(Equal("REFUSED: 'abc' is not a store item id — one is " +
			"32 hex characters, and this is 3. A store id truncated by hand and the " +
			"open-items ledger's own display id both land here. Neither is pollable " +
			"and NEITHER MEANS THE ITEM IS GONE: poll the id from the post's " +
			"`ITEM_ID:` line.\n"))
	})

	It("refuses a missing item id with exit 2", func() {
		var buf bytes.Buffer
		Expect(run([]string{"poll"}, &buf)).To(Equal(2))
	})

	It("refuses an unknown subcommand with exit 2", func() {
		var buf bytes.Buffer
		Expect(run([]string{"bogus"}, &buf)).To(Equal(2))
	})

	It("reports an unreachable store as FAILED with exit 1", func() {
		srv := serveItem(http.StatusOK, "{}")
		// Close the listener so the next request is refused — a deterministic
		// transport failure, distinct from a 404.
		srv.Close()
		var buf bytes.Buffer
		code := run([]string{"poll", itemID}, &buf)
		Expect(code).To(Equal(1))
		Expect(buf.String()).To(ContainSubstring("FAILED: attention store unreachable at"))
	})
})
