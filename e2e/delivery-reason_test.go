// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build e2e

package e2e

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The undeliverable marker carries the arm's own reason, inside the card's row.
//
// The card is answered and then an attempt is recorded as `failed` with a
// reason — the shape a real delivery arm produces when it cannot reach the
// session. The board derives `undeliverable` from exactly that state, so the case
// fails if the reason never reaches the row. That is the point of it: the marker
// alone tells the operator their answer was lost, and only the reason tells them
// why.
//
// ⚠️ The reason is asserted as a substring of the row's OWN marker subtree, never
// as a page-level text match. A page-level match would pass on a reason rendered
// anywhere — an info panel, a toast, a log line echoed into the DOM — and the
// criterion is that the operator sees it beside the card whose answer failed.
var _ = Describe("the undeliverable card's failure reason", func() {
	It("renders the delivery arm's own reason inside the card's row", func() {
		const reason = "wrapper holds no question (gate already resolved)"
		itemID := push(
			"e2e: a card whose answer never reached its session",
			"e2e-delivery-reason",
		)
		answer(itemID)
		post("api/1.0/attention/"+itemID+"/attempt", map[string]any{
			"carrier": "watcher:attention-watcher",
			"outcome": "failed",
			"reason":  reason,
		})

		// hide=none: the card is answered, so the default view would not render it
		// and the case would pass on an absent row rather than a correct one.
		page := newPage("/?hide=none")
		defer func() { _ = page.Close() }()

		Expect(noteCount(page, itemID, ".delivery-undeliverable")).To(Equal(1),
			"an answered card whose delivery failed must render the undeliverable marker")

		text, err := page.Locator(
			rowSelector(itemID) + " .delivery-undeliverable",
		).TextContent()
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(ContainSubstring("undeliverable"))
		Expect(text).To(ContainSubstring(reason),
			"the marker must carry the arm's own reason, not a generic label")
	})
})
