// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

var _ = Describe("the board's subject link resolved through vault-api", func() {
	// vaultDir points at a directory that does not exist: a build that still
	// stats the vault directory itself would resolve no link in either case.
	var vaultDir string

	BeforeEach(func() {
		vaultDir = filepath.Join(GinkgoT().TempDir(), "does-not-exist", "private-personal")
	})

	read := func(status int) pkg.BoardView {
		_, statErr := os.Stat(vaultDir)
		Expect(statErr).To(HaveOccurred())

		vaultAPIServer := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				if status == http.StatusOK {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"path":"25 Tasks/Demo Task.md","content":"body"}`))
				}
			},
		))
		defer vaultAPIServer.Close()

		store := &mocks.AttentionStore{}
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "subject-item",
			ProducerID:      "producer-a",
			ProducerKind:    pkg.SessionProducerKind,
			Payload:         "Which task?",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Subject: &pkg.Subject{
				Kind:  pkg.SubjectTask,
				Vault: "private-personal",
				Name:  "Demo Task",
			},
		}}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})

		httpHandler := handler.NewAttentionBoardReadHandler(
			store,
			nil,
			provenance,
			false,
			vaultDir,
			handler.WithSubjectPageLookup(vaultapi.NewPageLookup(vaultAPIServer.URL, "")),
		)
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention/board", nil)
		resp := httptest.NewRecorder()
		httpHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())
		var decoded []pkg.BoardItem
		Expect(json.Unmarshal(resp.Body.Bytes(), &decoded)).To(Succeed())
		Expect(decoded).To(HaveLen(1))
		return decoded[0].Board
	}

	It("renders the obsidian link when vault-api reports the page present", func() {
		view := read(http.StatusOK)
		Expect(view.Provenance.SubjectName).To(Equal("Demo Task"))
		Expect(view.Provenance.SubjectHref).To(Equal(
			"obsidian://open?vault=private-personal&file=25%20Tasks%2FDemo%20Task",
		))
	})

	It("renders no link when vault-api reports the page absent", func() {
		view := read(http.StatusNotFound)
		Expect(view.Provenance.SubjectName).To(BeEmpty())
		Expect(view.Provenance.SubjectHref).To(BeEmpty())
	})

	It("renders no link when vault-api fails the lookup", func() {
		view := read(http.StatusInternalServerError)
		Expect(view.Provenance.SubjectName).To(BeEmpty())
		Expect(view.Provenance.SubjectHref).To(BeEmpty())
	})

	It("uses the configured vault name over the directory base name", func() {
		vaultAPIServer := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"path":"25 Tasks/Demo Task.md","content":"body"}`))
			},
		))
		defer vaultAPIServer.Close()

		store := &mocks.AttentionStore{}
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "subject-item",
			ProducerID:      "producer-a",
			ProducerKind:    pkg.SessionProducerKind,
			Payload:         "Which task?",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Subject: &pkg.Subject{
				Kind:  pkg.SubjectTask,
				Vault: "private-personal",
				Name:  "Demo Task",
			},
		}}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})

		dirNamedPersonal := filepath.Join(GinkgoT().TempDir(), "does-not-exist", "Personal")
		httpHandler := handler.NewAttentionBoardReadHandler(
			store,
			nil,
			provenance,
			false,
			dirNamedPersonal,
			handler.WithSubjectPageLookup(vaultapi.NewPageLookup(vaultAPIServer.URL, "")),
			handler.WithVaultName("private-personal"),
		)
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention/board", nil)
		resp := httptest.NewRecorder()
		httpHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())
		var decoded []pkg.BoardItem
		Expect(json.Unmarshal(resp.Body.Bytes(), &decoded)).To(Succeed())
		Expect(decoded).To(HaveLen(1))
		Expect(decoded[0].Board.Provenance.SubjectHref).To(Equal(
			"obsidian://open?vault=private-personal&file=25%20Tasks%2FDemo%20Task",
		))
	})

	It("renders no link when no vault-api lookup is configured", func() {
		store := &mocks.AttentionStore{}
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "subject-item",
			ProducerID:      "producer-a",
			ProducerKind:    pkg.SessionProducerKind,
			Payload:         "Which task?",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Subject: &pkg.Subject{
				Kind:  pkg.SubjectTask,
				Vault: "private-personal",
				Name:  "Demo Task",
			},
		}}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		httpHandler := handler.NewAttentionBoardReadHandler(
			store, nil, provenance, false, vaultDir,
		)
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention/board", nil)
		resp := httptest.NewRecorder()
		httpHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())
		var decoded []pkg.BoardItem
		Expect(json.Unmarshal(resp.Body.Bytes(), &decoded)).To(Succeed())
		Expect(decoded).To(HaveLen(1))
		Expect(decoded[0].Board.Provenance.SubjectName).To(BeEmpty())
		Expect(decoded[0].Board.Provenance.SubjectHref).To(BeEmpty())
	})

})
