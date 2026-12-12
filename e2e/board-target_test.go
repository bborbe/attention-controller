// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build e2e

package e2e

import (
	"encoding/json"
	"io"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// boardItems reads GET /api/1.0/attention/board — the exact request the React
// page issues on load, and the only source of the rows it renders.
//
// ⚠️ It is read here rather than through the browser on purpose. The board's
// population is decided server-side (row C: only operator-targeted items), so a
// case that only looked at the rendered page could not say WHICH half failed —
// the read or the render. This asserts the read.
func boardItems() []pkg.BoardItem {
	resp, err := http.Get(baseURL + "api/1.0/attention/board")
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	content, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "board read: %s", string(content))
	var items []pkg.BoardItem
	Expect(json.Unmarshal(content, &items)).To(Succeed(), "board read: %s", string(content))
	return items
}

func boardCarries(itemID string) bool {
	for _, entry := range boardItems() {
		if string(entry.ItemID) == itemID {
			return true
		}
	}
	return false
}

// pushUntargeted pushes the same card the fixture pusher does, WITHOUT
// operator_only, so the store routes it through the ownership chain.
func pushUntargeted(payload, dedupKey string) string {
	decoded := post("api/1.0/attention", pkg.PushRequest{
		ProducerID:      pkg.ProducerID(e2eProducerID),
		ProducerKind:    pkg.SessionProducerKind,
		LivenessRef:     pkg.LivenessRef("session:" + e2eSessionID),
		DedupKey:        pkg.DedupKey(dedupKey),
		InterruptClass:  pkg.InterruptClass("pick"),
		Payload:         pkg.Payload(payload),
		AnswerMechanism: pkg.MessageAnswerMechanism,
	})
	id, ok := decoded["item_id"].(string)
	Expect(ok && id != "").To(BeTrue(), "push returned no item_id: %v", decoded)
	return id
}

// The regression guard for the defect that left `make e2e` red everywhere.
//
// ⚠️ The negative control is the point, not a courtesy. The suite broke because
// its fixtures pushed cards that resolved through ownership to `fleet` — the
// tier that owns unowned work — and the operator board renders only
// operator-targeted items. The row was stored, `GET /api/1.0/attention/<id>`
// answered 200, and the page rendered nothing, so every case that pushed a card
// and waited for it timed out. Asserting only the positive half would pass on a
// board that renders everything, which is not the behaviour we want either.
var _ = Describe("the operator board's target filter", func() {
	It("drops a fixture card that declares no target and renders the same card once it declares operator_only", func() {
		unflagged := pushUntargeted("e2e: no operator_only", "e2e-target-unflagged")
		Expect(boardCarries(unflagged)).To(BeFalse(),
			"a session card with no goal subject resolves to the fleet tier and must not reach the operator board")

		// The fixture's own pusher — the one every other case drives.
		targeted := push("e2e: operator_only", "e2e-target-operator")
		Expect(boardCarries(targeted)).To(BeTrue(),
			"the fixture pusher must declare operator_only, or the board read is empty and every row case times out")
	})
})
