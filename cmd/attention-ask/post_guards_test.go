// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attention-ask post guards", func() {
	DescribeTable("paneAskRefusal",
		func(payload, context, wantPane string) {
			refusal := paneAskRefusal(payload, context)
			if wantPane == "" {
				Expect(refusal).To(BeEmpty())
				return
			}
			Expect(refusal).To(ContainSubstring("type into pane " + wantPane))
			Expect(refusal).To(ContainSubstring("wezterm cli send-text --pane-id " + wantPane))
		},
		Entry("type anything in pane", "please type anything in pane 229 and press Enter",
			"", "229"),
		Entry("in pane and press enter", "you run: in pane 42 and press enter", "", "42"),
		Entry("type this into pane", "type this into pane 7", "", "7"),
		Entry("type something into pane", "type something into pane 9", "", "9"),
		Entry("carried in context", "question", "type that in pane 12", "12"),
		Entry("benign payload", "please answer yes or no", "", ""),
		Entry("benign context", "question", "context with no pane ask", ""),
	)

	// serveDeclineStore serves the cited card on GET and records the POST body,
	// answering the push with a valid item id.
	serveDeclineStore := func(getStatus int, getBody string) *capturedPost {
		captured := &capturedPost{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.WriteHeader(getStatus)
				_, _ = w.Write([]byte(getBody))
				return
			}
			body, _ := io.ReadAll(r.Body)
			captured.Body = string(body)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"item_id":%q}`, itemID)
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
		return captured
	}

	postArgsFor := func(extra ...string) []string {
		args := make([]string, 0, 7+len(extra))
		args = append(args,
			"post", "--dedup-key", "command-approval:dk1", "--payload", "hello",
			"--producer-id", "sess1",
		)
		return append(args, extra...)
	}

	It("refuses a pane-typing card with exit 2", func() {
		var buf bytes.Buffer
		code := run([]string{
			"post", "--dedup-key", "dk", "--payload",
			"you run: type anything in pane 229 and press Enter", "--producer-id", "s",
		}, &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(ContainSubstring(
			"REFUSED: this card asks the operator to type into pane 229"))
	})

	It("refuses a --manager-declined that is not a store item id", func() {
		var buf bytes.Buffer
		code := run(postArgsFor("--manager-declined", "abc"), &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(Equal(
			"REFUSED: --manager-declined 'abc' is not a store item id\n"))
	})

	It("refuses when the store answers an error for the cited card", func() {
		serveDeclineStore(http.StatusInternalServerError, "boom")
		var buf bytes.Buffer
		code := run(postArgsFor("--manager-declined", itemID), &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(ContainSubstring(
			"REFUSED: --manager-declined " + itemID +
				": the store answered 500; a decline must be verifiable"))
	})

	It("refuses when the cited card reply does not parse", func() {
		serveDeclineStore(http.StatusOK, "not-json")
		var buf bytes.Buffer
		code := run(postArgsFor("--manager-declined", itemID), &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(ContainSubstring("the store's reply did not parse"))
	})

	cardBody := func(fields string) string {
		return fmt.Sprintf(`{"item_id":%q,%s}`, itemID, fields)
	}

	DescribeTable("manager-declined verification refusals",
		func(card string, wantSubstring string) {
			serveDeclineStore(http.StatusOK, card)
			var buf bytes.Buffer
			code := run(postArgsFor("--manager-declined", itemID), &buf)
			Expect(code).To(Equal(2))
			Expect(buf.String()).To(ContainSubstring("REFUSED: "))
			Expect(buf.String()).To(ContainSubstring(wantSubstring))
		},
		Entry("not approve-class",
			cardBody(`"producer_id":"sess1","dedup_key":"other","target":"goal:G",`+
				`"decision":"deny","resolved_by":"mgr1"`),
			"is not approve-class"),
		Entry("operator target",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"operator","decision":"deny","resolved_by":"mgr1"`),
			"is not manager-tier"),
		Entry("another producer",
			cardBody(`"producer_id":"other","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","decision":"deny","resolved_by":"mgr1"`),
			"belongs to another producer"),
		Entry("different dedup key",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:other",`+
				`"target":"goal:G","decision":"deny","resolved_by":"mgr1"`),
			"answers a different question"),
		Entry("decided allow",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","decision":"allow","resolved_by":"mgr1"`),
			"was decided 'allow', not denied"),
		Entry("cleared with no answer",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","state":"closed","resolved_by":"mgr1"`),
			"carries no recorded answer"),
		Entry("released by answer",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","answer":{"kind":"option","value":"run it"},`+
				`"resolved_by":"mgr1"`),
			"was approved, not declined"),
		Entry("operator answer without resolved_by",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","decision":"deny"`),
			"carries no resolved_by"),
		Entry("released via values",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","answer":{"kind":"option","values":["Run It"]},`+
				`"resolved_by":"mgr1"`),
			"was approved, not declined"),
		Entry("released with case and whitespace",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","answer":{"kind":"text","value":"  RUN IT now"},`+
				`"resolved_by":"mgr1"`),
			"was approved, not declined"),
		Entry("hidden answer is not a decline",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","answer":{"kind":"hidden"},"resolved_by":"mgr1"`),
			"not a decline"),
		Entry("arbitrary text is not a decline",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","answer":{"kind":"text","value":"maybe later"},`+
				`"resolved_by":"mgr1"`),
			"not a decline"),
		Entry("resolved_by naming the producer itself",
			cardBody(`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","decision":"deny","resolved_by":"sess1"`),
			"self-declared"),
	)

	It("sets operator_only on a verified manager decline", func() {
		captured := serveDeclineStore(http.StatusOK, cardBody(
			`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","decision":"deny","resolved_by":"mgr1"`))
		var buf bytes.Buffer
		code := run(postArgsFor("--manager-declined", itemID), &buf)
		Expect(code).To(Equal(0))
		Expect(buf.String()).To(Equal(
			"ITEM_ID: " + itemID + "\nPOLL: attention-ask poll " + itemID + "\n"))
		Expect(captured.Body).To(ContainSubstring(`"operator_only":true`))
	})

	It("accepts a skip answer with resolved_by as a manager decline", func() {
		captured := serveDeclineStore(http.StatusOK, cardBody(
			`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"topic:T","answer":{"kind":"skip"},"resolved_by":"mgr1"`))
		var buf bytes.Buffer
		code := run(postArgsFor("--manager-declined", itemID), &buf)
		Expect(code).To(Equal(0))
		Expect(captured.Body).To(ContainSubstring(`"operator_only":true`))
	})

	It("accepts a no label answer with resolved_by as a manager decline", func() {
		captured := serveDeclineStore(http.StatusOK, cardBody(
			`"producer_id":"sess1","dedup_key":"command-approval:dk1",`+
				`"target":"goal:G","answer":{"kind":"option","value":"No"},`+
				`"resolved_by":"mgr1"`))
		var buf bytes.Buffer
		code := run(postArgsFor("--manager-declined", itemID), &buf)
		Expect(code).To(Equal(0))
		Expect(captured.Body).To(ContainSubstring(`"operator_only":true`))
	})

	It("does not send operator_only on an ordinary post", func() {
		captured := serveDeclineStore(http.StatusOK, "{}")
		var buf bytes.Buffer
		code := run([]string{
			"post", "--dedup-key", "dk", "--payload", "hello", "--producer-id", "s",
		}, &buf)
		Expect(code).To(Equal(0))
		Expect(captured.Body).NotTo(ContainSubstring("operator_only"))
	})
})
