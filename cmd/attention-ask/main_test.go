// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// itemID is a well-formed store item id: 32 hex characters.
const itemID = "0123456789abcdef0123456789abcdef"

// serveItem starts a store stub that answers the item route with body+status.
func serveItem(t *testing.T, status int, body string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ATTENTION_STORE_URL", srv.URL)
}

// pollCase is one golden row: a store response and the exact bytes poll prints.
type pollCase struct {
	name     string
	status   int
	body     string
	wantCode int
	want     string
}

// pollGoldenCases pins the exact bytes each poll terminal prints. This is the
// golden test SC1 names: the output tokens are the contract a caller gates on,
// so a drift here is a behaviour change, not a cosmetic one.
var pollGoldenCases = []pollCase{
	{
		name:     "open",
		status:   http.StatusOK,
		body:     fmt.Sprintf(`{"item_id":%q,"state":"open"}`, itemID),
		wantCode: 0,
		want:     "OPEN\n",
	},
	{
		name:   "answered",
		status: http.StatusOK,
		body: fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
			`"answered_at":"2026-12-08T10:00:00Z","answered_by":"board",`+
			`"answer":{"kind":"option","value":"yes"},`+
			`"answered_client":{"user_agent":"UA","remote_addr":"1.2.3.4"}}`, itemID),
		wantCode: 0,
		want:     "ANSWERED: option: yes\nANSWERED_BY: board\nANSWERED_CLIENT: UA @ 1.2.3.4\n",
	},
	{
		name:   "answered multiple values",
		status: http.StatusOK,
		body: fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
			`"answered_at":"2026-12-08T10:00:00Z",`+
			`"answer":{"kind":"option","values":["a","b"]},`+
			`"answered_client":{"user_agent":"UA"}}`, itemID),
		wantCode: 0,
		want:     "ANSWERED: option: a, b\nANSWERED_CLIENT: UA\n",
	},
	{
		name:   "declined",
		status: http.StatusOK,
		body: fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
			`"answered_at":"2026-12-08T10:00:00Z","answered_by":"board",`+
			`"answer":{"kind":"skip"}}`, itemID),
		wantCode: 0,
		want:     "DECLINED: skip\nANSWERED_BY: board\n",
	},
	{
		name:   "hidden",
		status: http.StatusOK,
		body: fmt.Sprintf(`{"item_id":%q,"state":"closed",`+
			`"answered_at":"2026-12-08T10:00:00Z",`+
			`"answer":{"kind":"hidden"}}`, itemID),
		wantCode: 0,
		want:     "HIDDEN\n",
	},
	{
		name:   "not operator answered (unattributed)",
		status: http.StatusOK,
		body: fmt.Sprintf(`{"item_id":%q,"state":"answered",`+
			`"answered_at":"2026-12-08T10:00:00Z",`+
			`"answer":{"kind":"option","value":"yes"}}`, itemID),
		wantCode: 0,
		want: "NOT_OPERATOR_ANSWERED: option: yes -- " +
			"row 5: no answered_client was recorded, so the answer is unattributed\n",
	},
	{
		name:     "not found",
		status:   http.StatusNotFound,
		body:     "",
		wantCode: 1,
		want:     "FAILED: no such item " + itemID + "\n",
	},
	{
		name:     "store error",
		status:   http.StatusInternalServerError,
		body:     "boom",
		wantCode: 1,
		want:     "FAILED: store returned 500 for " + itemID + " -- boom\n",
	},
}

// TestRunPollGolden asserts each golden row's exact output and exit code.
func TestRunPollGolden(t *testing.T) {
	for _, tt := range pollGoldenCases {
		t.Run(tt.name, func(t *testing.T) {
			serveItem(t, tt.status, tt.body)
			var buf bytes.Buffer
			code := run([]string{"poll", itemID}, &buf)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (output %q)", code, tt.wantCode, buf.String())
			}
			if got := buf.String(); got != tt.want {
				t.Fatalf("output = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunPollRefusesBadID pins the REFUSED path: a non-item-id is a bad
// argument (exit 2), distinct from a store absence (exit 1).
func TestRunPollRefusesBadID(t *testing.T) {
	var buf bytes.Buffer
	code := run([]string{"poll", "abc"}, &buf)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	want := "REFUSED: 'abc' is not a store item id — one is 32 hex characters, " +
		"and this is 3. A store id truncated by hand and the open-items ledger's " +
		"own display id both land here. Neither is pollable and NEITHER MEANS THE " +
		"ITEM IS GONE: poll the id from the post's `ITEM_ID:` line.\n"
	if buf.String() != want {
		t.Fatalf("output = %q, want %q", buf.String(), want)
	}
}
