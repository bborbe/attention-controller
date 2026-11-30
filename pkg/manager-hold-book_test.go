// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("ManagerHoldBook", func() {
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

	BeforeEach(func() {
		book = pkg.NewManagerHoldBook()
		now = stdtime.Now()
	})

	It("holds and reports one gate", func() {
		book.Hold("a", hold("a", now))

		Expect(book.Len()).To(Equal(1))
	})

	It("keeps the first hold's clock on a repeat", func() {
		book.Hold("a", hold("a", now.Add(-10*stdtime.Minute)))
		book.Hold("a", hold("a", now))

		claimed, ok := book.Claim(now, 5*stdtime.Minute)
		Expect(ok).To(BeTrue())
		Expect(claimed.HeldAt).To(BeTemporally("==", now.Add(-10*stdtime.Minute)))
	})

	It("takes a hold out of the book", func() {
		book.Hold("a", hold("a", now))

		taken, ok := book.Take("a")
		Expect(ok).To(BeTrue())
		Expect(taken.Record.ItemID).To(Equal("a"))
		Expect(book.Len()).To(Equal(0))

		_, ok = book.Take("a")
		Expect(ok).To(BeFalse())
	})

	It("claims only expired holds, oldest first", func() {
		book.Hold("old", hold("old", now.Add(-10*stdtime.Minute)))
		book.Hold("older", hold("older", now.Add(-20*stdtime.Minute)))
		book.Hold("fresh", hold("fresh", now))

		first, ok := book.Claim(now, 5*stdtime.Minute)
		Expect(ok).To(BeTrue())
		Expect(first.Record.ItemID).To(Equal("older"))

		second, ok := book.Claim(now, 5*stdtime.Minute)
		Expect(ok).To(BeTrue())
		Expect(second.Record.ItemID).To(Equal("old"))

		_, ok = book.Claim(now, 5*stdtime.Minute)
		Expect(ok).To(BeFalse(), "the fresh hold is not expired")
		Expect(book.Len()).To(Equal(1))
	})

	It("marks a claimed gate in flight and records a close during the post", func() {
		book.Hold("a", hold("a", now.Add(-10*stdtime.Minute)))
		_, ok := book.Claim(now, 5*stdtime.Minute)
		Expect(ok).To(BeTrue())

		Expect(book.MarkClosed("a")).To(BeTrue(), "the gate was in flight")
		Expect(book.WasClosed("a")).To(BeTrue())
		Expect(book.FinishClaim("a")).To(BeTrue(), "the poster must retire what it posted")
		Expect(book.WasClosed("a")).To(BeFalse(), "FinishClaim clears the mark")
	})

	It("does not record a close of a gate that was never in flight", func() {
		book.Hold("a", hold("a", now))

		Expect(book.MarkClosed("a")).To(BeFalse())
		Expect(book.WasClosed("a")).To(BeFalse())
	})

	It("restores a claimed gate after a failed post", func() {
		book.Hold("a", hold("a", now.Add(-10*stdtime.Minute)))
		claimed, ok := book.Claim(now, 5*stdtime.Minute)
		Expect(ok).To(BeTrue())
		Expect(book.Len()).To(Equal(0))

		book.Restore(claimed)
		Expect(book.Len()).To(Equal(1), "a failed post must not lose the gate")

		again, ok := book.Claim(now, 5*stdtime.Minute)
		Expect(ok).To(BeTrue())
		Expect(again.Record.ItemID).To(Equal("a"))
	})

	It("drops a claimed gate that closed during a failed post", func() {
		book.Hold("a", hold("a", now.Add(-10*stdtime.Minute)))
		claimed, ok := book.Claim(now, 5*stdtime.Minute)
		Expect(ok).To(BeTrue())
		Expect(book.MarkClosed("a")).To(BeTrue())

		book.Restore(claimed)
		Expect(book.Len()).To(Equal(0), "an answered gate is neither re-held nor posted")
		Expect(book.WasClosed("a")).To(BeFalse())
	})
})
