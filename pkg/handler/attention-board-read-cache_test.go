// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

// subjectLookup answers every subject page with one configurable verdict.
type subjectLookup struct {
	exists bool
}

func (s *subjectLookup) PageExists(_ context.Context, _ string, _ string) (bool, error) {
	return s.exists, nil
}

var _ = Describe("the board read row cache", func() {
	var (
		store      *mocks.AttentionStore
		provenance *mocks.ProvenanceResolver
		lookup     *subjectLookup
		vaultDir   string
	)

	parse := func(s string) libtime.DateTime {
		t, err := time.Parse(time.RFC3339, s)
		Expect(err).NotTo(HaveOccurred())
		return libtime.DateTime(t)
	}

	// card carries a subject so the resolved subject page is part of the row's
	// input and a changed lookup answer has to rebuild the row.
	card := func(itemID pkg.ItemID, subject string) pkg.Item {
		return pkg.Item{
			ItemID:          itemID,
			ProducerID:      pkg.ProducerID("producer-a"),
			ProducerKind:    pkg.SessionProducerKind,
			Payload:         pkg.Payload("Which surface? " + string(itemID)),
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			CreatedAt:       parse("2026-11-11T10:00:01Z"),
			Subject: &pkg.Subject{
				Kind:  pkg.SubjectTask,
				Vault: "Personal",
				Name:  subject,
			},
		}
	}

	// newHandler builds one board read handler. Each call gets a fresh cache; a
	// second handler over the same inputs is the uncached build the cached
	// response bytes are compared against.
	newHandler := func() http.Handler {
		return handler.NewAttentionBoardReadHandler(
			store,
			nil,
			provenance,
			false,
			vaultDir,
			handler.WithSubjectPageLookup(lookup),
		)
	}

	// serve reads the board once and returns the raw response bytes.
	serve := func(httpHandler http.Handler) []byte {
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention/board", nil)
		resp := httptest.NewRecorder()
		httpHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())
		return resp.Body.Bytes()
	}

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.PendingDeliveriesForReturns(map[pkg.ItemID]*pkg.PendingDelivery{}, nil)
		provenance = &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		lookup = &subjectLookup{exists: true}
		vaultDir = filepath.Join(GinkgoT().TempDir(), "Personal")
	})

	It("serves the same bytes on an unchanged second read as an uncached build", func() {
		store.ReadBoardReturns(pkg.Items{
			card("card-a", "Task A"),
			card("card-b", "Task B"),
		}, nil)
		httpHandler := newHandler()

		firstBytes := serve(httpHandler)
		secondBytes := serve(httpHandler)
		Expect(secondBytes).To(Equal(firstBytes))
		Expect(secondBytes).To(Equal(serve(newHandler())))
	})

	It("serves the changed item's row with the same bytes as an uncached build", func() {
		first := card("card-a", "Task A")
		second := card("card-b", "Task B")
		store.ReadBoardReturns(pkg.Items{first, second}, nil)
		httpHandler := newHandler()
		firstBytes := serve(httpHandler)

		changed := second
		changed.Payload = pkg.Payload("Which surface? changed")
		store.ReadBoardReturns(pkg.Items{first, changed}, nil)

		bytes := serve(httpHandler)
		Expect(bytes).To(Equal(serve(newHandler())))
		Expect(bytes).NotTo(Equal(firstBytes))
	})

	It("serves an answered card's row with the same bytes as an uncached build", func() {
		first := card("card-a", "Task A")
		second := card("card-b", "Task B")
		store.ReadBoardReturns(pkg.Items{first, second}, nil)
		httpHandler := newHandler()
		firstBytes := serve(httpHandler)

		answeredAt := parse("2026-11-11T10:05:00Z")
		answered := second
		answered.State = pkg.AnsweredState
		answered.AnsweredAt = &answeredAt
		answered.AnsweredBy = "attention-board"
		store.ReadBoardReturns(pkg.Items{first, answered}, nil)

		bytes := serve(httpHandler)
		Expect(bytes).To(Equal(serve(newHandler())))
		Expect(bytes).NotTo(Equal(firstBytes))
	})

	It("serves the row whose provenance changed with the same bytes as an uncached build", func() {
		first := card("card-a", "Task A")
		second := card("card-b", "Task B")
		store.ReadBoardReturns(pkg.Items{first, second}, nil)
		provenance.ResolveReturns(pkg.Provenances{
			first.ItemID:  {Pane: "42", PaneRecorded: true, Routable: true},
			second.ItemID: {Pane: "7", PaneRecorded: true, Routable: true},
		})
		httpHandler := newHandler()
		firstBytes := serve(httpHandler)

		// The session moved to another pane: the resolver's answer changes while
		// the stored item stays the same.
		provenance.ResolveReturns(pkg.Provenances{
			first.ItemID:  {Pane: "42", PaneRecorded: true, Routable: true},
			second.ItemID: {Pane: "8", PaneRecorded: true, Routable: true},
		})

		bytes := serve(httpHandler)
		Expect(bytes).To(Equal(serve(newHandler())))
		Expect(bytes).NotTo(Equal(firstBytes))
	})

	It("serves a row whose subject page appeared with the same bytes as an uncached build", func() {
		lookup.exists = false
		store.ReadBoardReturns(pkg.Items{card("card-a", "Task A")}, nil)
		httpHandler := newHandler()
		firstBytes := serve(httpHandler)

		lookup.exists = true

		bytes := serve(httpHandler)
		Expect(bytes).To(Equal(serve(newHandler())))
		Expect(bytes).NotTo(Equal(firstBytes))
	})
})
