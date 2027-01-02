// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// This is an internal test package because boardRowCache and its builtRows
// counter are unexported: the specs assert directly how many rows a read
// rebuilt, which is the observable SC1 names ("a second read with unchanged
// input builds zero rows"). The specs register into the same ginkgo suite
// handler_suite_test.go runs.
package handler

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// cacheSubjectLookup answers every subject page with one configurable verdict.
type cacheSubjectLookup struct {
	exists bool
}

func (l *cacheSubjectLookup) PageExists(_ context.Context, _ string, _ string) (bool, error) {
	return l.exists, nil
}

var _ = Describe("boardRowCache", func() {
	var (
		ctx        context.Context
		store      *mocks.AttentionStore
		provenance *mocks.ProvenanceResolver
		lookup     *cacheSubjectLookup
		cache      *boardRowCache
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

	itemsOf := func(items pkg.Items) []pkg.BoardItem {
		return cache.itemsOf(ctx, store, nil, provenance, items, false, "Personal", lookup, nil)
	}

	BeforeEach(func() {
		ctx = context.Background()
		store = &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.PendingDeliveriesForReturns(map[pkg.ItemID]*pkg.PendingDelivery{}, nil)
		provenance = &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		lookup = &cacheSubjectLookup{exists: true}
		cache = newBoardRowCache()
	})

	It("builds zero rows on a second read of an unchanged board", func() {
		items := pkg.Items{card("card-a", "Task A"), card("card-b", "Task B")}

		first := itemsOf(items)
		Expect(first).To(HaveLen(2))
		Expect(cache.builtRows()).To(Equal(2), "the first read built its rows")

		second := itemsOf(items)
		Expect(second).To(Equal(first))
		Expect(cache.builtRows()).To(Equal(2), "the unchanged read rebuilt rows")
	})

	It("rebuilds only the row of a changed item", func() {
		first := card("card-a", "Task A")
		second := card("card-b", "Task B")
		itemsOf(pkg.Items{first, second})
		Expect(cache.builtRows()).To(Equal(2))

		changed := second
		changed.Payload = pkg.Payload("Which surface? changed")
		itemsOf(pkg.Items{first, changed})
		Expect(cache.builtRows()).To(Equal(3), "only the changed row should rebuild")
	})

	It("rebuilds an answered card's row", func() {
		first := card("card-a", "Task A")
		second := card("card-b", "Task B")
		itemsOf(pkg.Items{first, second})
		Expect(cache.builtRows()).To(Equal(2))

		answeredAt := parse("2026-11-11T10:05:00Z")
		answered := second
		answered.State = pkg.AnsweredState
		answered.AnsweredAt = &answeredAt
		answered.AnsweredBy = "attention-board"
		itemsOf(pkg.Items{first, answered})
		Expect(cache.builtRows()).To(Equal(3), "only the answered card's row should rebuild")
	})

	It("rebuilds the row whose provenance state changed", func() {
		first := card("card-a", "Task A")
		second := card("card-b", "Task B")
		provenance.ResolveReturns(pkg.Provenances{
			first.ItemID:  {Pane: "42", PaneRecorded: true, Routable: true},
			second.ItemID: {Pane: "7", PaneRecorded: true, Routable: true},
		})
		itemsOf(pkg.Items{first, second})
		Expect(cache.builtRows()).To(Equal(2))

		// The session moved to another pane: the resolver's answer changes while
		// the stored item stays the same.
		provenance.ResolveReturns(pkg.Provenances{
			first.ItemID:  {Pane: "42", PaneRecorded: true, Routable: true},
			second.ItemID: {Pane: "8", PaneRecorded: true, Routable: true},
		})
		itemsOf(pkg.Items{first, second})
		Expect(
			cache.builtRows(),
		).To(Equal(3), "only the row whose provenance changed should rebuild")
	})

	It("rebuilds a row when its subject page appears", func() {
		lookup.exists = false
		items := pkg.Items{card("card-a", "Task A")}
		itemsOf(items)
		Expect(cache.builtRows()).To(Equal(1))

		lookup.exists = true
		itemsOf(items)
		Expect(cache.builtRows()).To(Equal(2), "the subject page appearing should rebuild its row")
	})

	It("drops an item that left the board from the cache", func() {
		first := card("card-a", "Task A")
		second := card("card-b", "Task B")
		itemsOf(pkg.Items{first, second})
		Expect(cache.builtRows()).To(Equal(2))

		itemsOf(pkg.Items{first})
		Expect(cache.builtRows()).To(Equal(2), "the remaining row is unchanged")

		itemsOf(pkg.Items{first, second})
		Expect(
			cache.builtRows(),
		).To(Equal(3), "the returning item must rebuild, not reuse a dropped row")
	})
})
