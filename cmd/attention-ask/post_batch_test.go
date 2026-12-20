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
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attention-ask post-batch", func() {
	Describe("buildBatchPayload", func() {
		It("numbers every task verbatim under the default lead-in", func() {
			payload, refusal := buildBatchPayload([]string{"Alpha task", "Beta task"}, "", false)
			Expect(refusal).To(BeEmpty())
			Expect(payload).To(Equal(
				"2 task(s) are ready but unapproved — each sits at `phase: todo`, so " +
					"nothing has been opened and no worker is on them. Reply naming the ones to " +
					"approve; each is approved, then verified and planned, before any session opens." +
					"\n\n1. Alpha task\n2. Beta task"))
		})

		It("replaces the lead-in with a given intro", func() {
			payload, refusal := buildBatchPayload([]string{"Alpha"}, "Pick one:", true)
			Expect(refusal).To(BeEmpty())
			Expect(payload).To(Equal("Pick one:\n\n1. Alpha"))
		})

		It("refuses an empty intro", func() {
			_, refusal := buildBatchPayload([]string{"Alpha"}, "  ", true)
			Expect(refusal).To(Equal("--intro must not be empty"))
		})

		It("refuses an empty task entry naming its position", func() {
			_, refusal := buildBatchPayload([]string{"Alpha", "  "}, "", false)
			Expect(refusal).To(Equal("--task must not be empty (entry 2)"))
		})

		It("refuses a batch with no task", func() {
			_, refusal := buildBatchPayload(nil, "", false)
			Expect(refusal).To(Equal("--task must be given at least once"))
		})
	})

	Describe("run post-batch", func() {
		It("posts one numbered-list card with no options", func() {
			var rawBody []byte
			store := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					rawBody, _ = io.ReadAll(r.Body)
					w.WriteHeader(http.StatusCreated)
					_, _ = fmt.Fprintf(w, `{"item_id":%q}`, itemID)
				}),
			)
			DeferCleanup(store.Close)
			Expect(os.Setenv("ATTENTION_STORE_URL", store.URL)).To(Succeed())

			var buf bytes.Buffer
			code := run([]string{
				"post-batch", "--dedup-key", "batch-1", "--producer-id", "sess1",
				"--task", "Alpha task", "--task", "Beta task",
				"--context", "waiting on approval", "--risk", "routine",
			}, &buf)
			Expect(code).To(Equal(0))
			Expect(buf.String()).To(Equal(
				"ITEM_ID: " + itemID + "\nPOLL: attention-ask poll " + itemID + "\n"))
			var got postBody
			Expect(json.Unmarshal(rawBody, &got)).To(Succeed())
			Expect(got.ProducerID).To(Equal("sess1"))
			Expect(got.DedupKey).To(Equal("batch-1"))
			Expect(got.AnswerMechanism).To(Equal("message"))
			Expect(got.InterruptClass).To(Equal("pick"))
			Expect(got.LivenessRef).To(Equal("owner:sess1"))
			Expect(got.Risk).To(Equal("routine"))
			Expect(got.Context).To(Equal("waiting on approval"))
			Expect(got.Options).To(BeEmpty())
			Expect(got.Payload).To(ContainSubstring("\n\n1. Alpha task\n2. Beta task"))
		})

		It("refuses a post with no producer", func() {
			var buf bytes.Buffer
			code := run([]string{"post-batch", "--dedup-key", "batch-1", "--task", "Alpha"}, &buf)
			Expect(code).To(Equal(2))
			Expect(buf.String()).To(ContainSubstring("REFUSED: no --producer-id"))
		})

		It("refuses a batch with no task", func() {
			var buf bytes.Buffer
			code := run(
				[]string{"post-batch", "--dedup-key", "batch-1", "--producer-id", "s1"},
				&buf,
			)
			Expect(code).To(Equal(2))
		})
	})
})

var _ = Describe("attention-ask decline", func() {
	It("writes the answer and decline carriers keyed by dedup key", func() {
		state := GinkgoT().TempDir()
		Expect(os.Setenv("ATTENTION_STATE_DIR", state)).To(Succeed())

		var buf bytes.Buffer
		code := run([]string{
			"decline", "--worker", "worker1", "--dedup-key", "dk1",
			"--declined", "--reason", "not mine",
		}, &buf)
		Expect(code).To(Equal(0))
		Expect(buf.String()).To(Equal("RECORDED: declined for worker1 (dk1)\n"))

		answer := readCarrier("worker1", answerCarrierSuffix)
		Expect(answer).NotTo(BeNil())
		answers, ok := answer["answers"].(map[string]any)
		Expect(ok).To(BeTrue())
		entry, ok := answers["dk1"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(entry["verdict"]).To(Equal("declined"))
		Expect(entry["reason"]).To(Equal("not mine"))
		Expect(entry["answered_at"]).To(BeNumerically(">", 0))

		decline := readCarrier("worker1", declineCarrierSuffix)
		Expect(decline).NotTo(BeNil())
		Expect(decline["dedup_key"]).To(Equal("dk1"))
		Expect(decline["reason"]).To(Equal("not mine"))
		Expect(decline["declined_at"]).To(BeNumerically(">", 0))
	})

	It("records an answer without the decline carrier when --declined is omitted", func() {
		state := GinkgoT().TempDir()
		Expect(os.Setenv("ATTENTION_STATE_DIR", state)).To(Succeed())

		var buf bytes.Buffer
		code := run([]string{"decline", "--worker", "worker1", "--dedup-key", "dk1"}, &buf)
		Expect(code).To(Equal(0))
		Expect(buf.String()).To(Equal("RECORDED: answered for worker1 (dk1)\n"))

		answer := readCarrier("worker1", answerCarrierSuffix)
		Expect(answer).NotTo(BeNil())
		answers, _ := answer["answers"].(map[string]any)
		entry, _ := answers["dk1"].(map[string]any)
		Expect(entry["verdict"]).To(Equal("answered"))

		_, err := os.Stat(filepath.Join(state, "worker1"+declineCarrierSuffix))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("refuses a missing --worker", func() {
		var buf bytes.Buffer
		code := run([]string{"decline", "--dedup-key", "dk1"}, &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(ContainSubstring("REFUSED: --worker is required"))
	})

	It("refuses a path as --worker", func() {
		var buf bytes.Buffer
		code := run([]string{"decline", "--worker", "../evil", "--dedup-key", "dk1"}, &buf)
		Expect(code).To(Equal(2))
		Expect(
			buf.String(),
		).To(ContainSubstring("REFUSED: --worker must be a session id, not a path."))
	})

	It("refuses a missing --dedup-key", func() {
		var buf bytes.Buffer
		code := run([]string{"decline", "--worker", "worker1"}, &buf)
		Expect(code).To(Equal(2))
		Expect(buf.String()).To(ContainSubstring("REFUSED: --dedup-key is required"))
	})
})
