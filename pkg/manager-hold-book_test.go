// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// mustHoldBook builds an in-memory book (no persisted store) for the specs that
// only exercise the book's behaviour.
func mustHoldBook(ctx context.Context) pkg.ManagerHoldBook {
	b, err := pkg.NewManagerHoldBook(ctx, nil)
	Expect(err).NotTo(HaveOccurred())
	return b
}

// memHoldStore is an in-memory ManagerHoldStore so a spec can simulate a fresh
// process over the same persisted state.
type memHoldStore struct {
	state pkg.ManagerHoldState
}

func (m *memHoldStore) Load(context.Context) (pkg.ManagerHoldState, error) {
	return m.state, nil
}

func (m *memHoldStore) Save(_ context.Context, state pkg.ManagerHoldState) error {
	m.state = state
	return nil
}

var _ = Describe("ManagerHoldBook", func() {
	var ctx context.Context
	var book pkg.ManagerHoldBook
	var now stdtime.Time

	hold := func(id string, heldAt stdtime.Time) pkg.ManagerHold {
		return pkg.ManagerHold{
			Record:  pkg.EventIngestRecord{ItemID: id, SessionID: "sid-1"},
			Manager: "mgr-1",
			Reason:  "goal manager",
			HeldAt:  heldAt,
		}
	}

	newBook := func(store pkg.ManagerHoldStore) pkg.ManagerHoldBook {
		b, err := pkg.NewManagerHoldBook(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		return b
	}

	BeforeEach(func() {
		ctx = context.Background()
		book = newBook(nil)
		now = stdtime.Now()
	})

	It("holds and reports one gate", func() {
		Expect(book.Hold(ctx, "a", hold("a", now))).To(Succeed())

		Expect(book.Len()).To(Equal(1))
	})

	It("keeps the first hold's clock on a repeat", func() {
		Expect(book.Hold(ctx, "a", hold("a", now.Add(-10*stdtime.Minute)))).To(Succeed())
		Expect(book.Hold(ctx, "a", hold("a", now))).To(Succeed())

		claimed, ok, err := book.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(claimed.HeldAt).To(BeTemporally("==", now.Add(-10*stdtime.Minute)))
	})

	It("takes a hold out of the book", func() {
		Expect(book.Hold(ctx, "a", hold("a", now))).To(Succeed())

		taken, ok, err := book.Take(ctx, "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(taken.Record.ItemID).To(Equal("a"))
		Expect(book.Len()).To(Equal(0))

		_, ok, err = book.Take(ctx, "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	It("claims only expired holds, oldest first", func() {
		Expect(book.Hold(ctx, "old", hold("old", now.Add(-10*stdtime.Minute)))).To(Succeed())
		Expect(book.Hold(ctx, "older", hold("older", now.Add(-20*stdtime.Minute)))).To(Succeed())
		Expect(book.Hold(ctx, "fresh", hold("fresh", now))).To(Succeed())

		first, ok, err := book.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(first.Record.ItemID).To(Equal("older"))

		second, ok, err := book.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(second.Record.ItemID).To(Equal("old"))

		_, ok, err = book.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse(), "the fresh hold is not expired")
		Expect(book.Len()).To(Equal(1))
	})

	It("marks a claimed gate in flight and records a close during the post", func() {
		Expect(book.Hold(ctx, "a", hold("a", now.Add(-10*stdtime.Minute)))).To(Succeed())
		_, ok, err := book.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())

		marked, err := book.MarkClosed(ctx, "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(marked).To(BeTrue(), "the gate was in flight")
		Expect(book.WasClosed("a")).To(BeTrue())
		closed, err := book.FinishClaim(ctx, "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(closed).To(BeTrue(), "the poster must retire what it posted")
		Expect(book.WasClosed("a")).To(BeFalse(), "FinishClaim clears the mark")
	})

	It("does not record a close of a gate that was never in flight", func() {
		Expect(book.Hold(ctx, "a", hold("a", now))).To(Succeed())

		marked, err := book.MarkClosed(ctx, "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(marked).To(BeFalse())
		Expect(book.WasClosed("a")).To(BeFalse())
	})

	It("restores a claimed gate after a failed post", func() {
		Expect(book.Hold(ctx, "a", hold("a", now.Add(-10*stdtime.Minute)))).To(Succeed())
		claimed, ok, err := book.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(book.Len()).To(Equal(0))

		Expect(book.Restore(ctx, claimed)).To(Succeed())
		Expect(book.Len()).To(Equal(1), "a failed post must not lose the gate")

		again, ok, err := book.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(again.Record.ItemID).To(Equal("a"))
	})

	It("drops a claimed gate that closed during a failed post", func() {
		Expect(book.Hold(ctx, "a", hold("a", now.Add(-10*stdtime.Minute)))).To(Succeed())
		claimed, ok, err := book.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		marked, err := book.MarkClosed(ctx, "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(marked).To(BeTrue())

		Expect(book.Restore(ctx, claimed)).To(Succeed())
		Expect(book.Len()).To(Equal(0), "an answered gate is neither re-held nor posted")
		Expect(book.WasClosed("a")).To(BeFalse())
	})

	// ⚠️ RESTART 1 — a held gate survives a restart. This is the finding: the
	// hold was in-memory, so a restart between the hold and its window dropped
	// the gate the ingest had already advanced past.
	It("posts a held gate after a restart", func() {
		store := &memHoldStore{}
		first := newBook(store)
		Expect(first.Hold(ctx, "a", hold("a", now.Add(-10*stdtime.Minute)))).To(Succeed())

		restarted := newBook(store) // a fresh process over the same persisted state
		claimed, ok, err := restarted.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue(), "the held gate survives the restart")
		Expect(claimed.Record.ItemID).To(Equal("a"))
	})

	// ⚠️ RESTART 2 — a gate CLAIMED but not yet posted when the process stops is
	// not lost. On reload the in-flight claim is restored to held, so the next
	// pass posts it; the store dedups a re-post, so it is shown exactly once.
	It("does not lose a claimed-but-unposted gate across a restart", func() {
		store := &memHoldStore{}
		first := newBook(store)
		Expect(first.Hold(ctx, "a", hold("a", now.Add(-10*stdtime.Minute)))).To(Succeed())
		_, ok, err := first.Claim(ctx, now, 5*stdtime.Minute) // crash mid-post: never finished
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())

		restarted := newBook(store)
		claimed, ok, err := restarted.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue(), "a claimed-but-unposted gate is not lost")
		Expect(claimed.Record.ItemID).To(Equal("a"))
	})

	// ⚠️ RESTART 3 — a claim that was ANSWERED during its post is not re-posted
	// after a restart (the ghost the close-during-post guard prevents in-process).
	It("drops a claim that was answered during its post, across a restart", func() {
		store := &memHoldStore{}
		first := newBook(store)
		Expect(first.Hold(ctx, "a", hold("a", now.Add(-10*stdtime.Minute)))).To(Succeed())
		_, ok, err := first.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		marked, err := first.MarkClosed(ctx, "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(marked).To(BeTrue())

		restarted := newBook(store)
		_, ok, err = restarted.Claim(ctx, now, 5*stdtime.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse(), "an answered gate is not re-posted after a restart")
	})
})
