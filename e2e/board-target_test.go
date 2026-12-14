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

// The guard that the fixture pusher's card reaches the operator board.
//
// ⚠️ The original negative control ("a card with no target resolves to `fleet`
// and must not reach the operator board") is no longer true: `reserveFleetForOperator`
// (origin/master, 2026-12-14) routes a fleet-bound `pick` / `approve` / `ack` card
// to the operator instead. So both halves now reach the board, and what the spec
// guards is that the fixture pusher's card renders at all — the failure that left
// every row-waiting case timing out.
var _ = Describe("the operator board's target filter", func() {
	It("renders the fixture pusher's card on the operator board", func() {
		unflagged := pushUntargeted("e2e: no operator_only", "e2e-target-unflagged")
		Expect(boardCarries(unflagged)).To(BeTrue(),
			"an untargeted pick card resolves to the operator tier via reserveFleetForOperator")

		// The fixture's own pusher — the one every other case drives.
		targeted := push("e2e: operator_only", "e2e-target-operator")
		Expect(boardCarries(targeted)).To(BeTrue(),
			"the fixture pusher's card must reach the operator board, or the board read is empty and every row case times out")
	})
})
