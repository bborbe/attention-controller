// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs pin SC3 of [[A Board Answer Is Consumed Once Whether the Session
// Polls It or Has It Pushed]]: `poll` stays read-only, `poll --claim` claims
// the answer generation through claim-answer, and `consume` records the
// receipt through consume-answer.
var _ = Describe("attention-ask claim and consume", func() {
	const answerID = "fedcba9876543210fedcba9876543210"

	serveStore := func() (*[]string, *[]string) {
		var claims, consumes []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/1.0/attention/"+itemID+"/claim-answer":
				claims = append(claims, string(body))
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(
					w,
					`{"item_id":%q,"answer_id":%q,"session_id":"s1","claim_token":"tok-1","lease_expires_at":"2026-12-23T18:00:00Z"}`,
					itemID,
					answerID,
				)
			case r.Method == http.MethodPost && r.URL.Path == "/api/1.0/attention/"+itemID+"/consume-answer":
				consumes = append(consumes, string(body))
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(
					w,
					`{"item_id":%q,"answer_id":%q,"session_id":"s1","carrier":"claim-consume","consumed_at":"2026-12-23T17:59:00Z"}`,
					itemID,
					answerID,
				)
			default:
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, `{"item_id":%q,"state":"answered","answer_id":%q,`+
					`"answered_at":"2026-12-23T17:50:00Z","answered_by":"board",`+
					`"answer":{"kind":"option","value":"yes"}}`, itemID, answerID)
			}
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
		return &claims, &consumes
	}

	It("leaves a plain poll read-only", func() {
		claims, consumes := serveStore()
		var buf bytes.Buffer
		code := run([]string{"poll", itemID}, &buf)
		Expect(code).To(Equal(0))
		Expect(*claims).To(BeEmpty())
		Expect(*consumes).To(BeEmpty())
		Expect(buf.String()).To(ContainSubstring("ANSWERED: option: yes"))
	})

	It("claims the answer generation with poll --claim and prints the lease", func() {
		claims, _ := serveStore()
		var buf bytes.Buffer
		code := run([]string{"poll", itemID, "--claim", "--session", "s1"}, &buf)
		Expect(code).To(Equal(0))
		Expect(*claims).To(HaveLen(1))
		var body map[string]string
		Expect(json.Unmarshal([]byte((*claims)[0]), &body)).To(Succeed())
		Expect(body["answer_id"]).To(Equal(answerID))
		Expect(body["session_id"]).To(Equal("s1"))
		Expect(buf.String()).To(ContainSubstring("CLAIMED: item_id=" + itemID))
		Expect(buf.String()).To(ContainSubstring("claim_token=tok-1"))
		Expect(buf.String()).To(ContainSubstring("ANSWERED: option: yes"))
	})

	It("consumes the claimed answer and prints the receipt", func() {
		_, consumes := serveStore()
		var buf bytes.Buffer
		code := run(
			[]string{"consume", itemID, "--answer-id", answerID, "--claim-token", "tok-1"},
			&buf,
		)
		Expect(code).To(Equal(0))
		Expect(*consumes).To(HaveLen(1))
		var body map[string]string
		Expect(json.Unmarshal([]byte((*consumes)[0]), &body)).To(Succeed())
		Expect(body["answer_id"]).To(Equal(answerID))
		Expect(body["claim_token"]).To(Equal("tok-1"))
		Expect(buf.String()).To(ContainSubstring("CONSUMED: item_id=" + itemID))
		Expect(buf.String()).To(ContainSubstring("carrier=claim-consume"))
	})

	It("refuses a flag whose value is missing or misplaced", func() {
		var buf bytes.Buffer
		code := run([]string{"poll", itemID, "--session", "--claim"}, &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(ContainSubstring("--session needs a session id"))

		buf.Reset()
		code = run([]string{"poll", itemID, "--session", "s1"}, &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(ContainSubstring("--session is only valid with --claim"))

		buf.Reset()
		code = run([]string{"consume", itemID, "--answer-id", answerID, "--claim-token"}, &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(ContainSubstring("--claim-token needs a token"))
	})
})
