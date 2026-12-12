// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The answered read must be filtered by PRODUCER, not by the `park:` dedup
// prefix. Measured 2026-12-12: a `park:` filter answers only rows the re-post
// itself wrote, so the operator's answer to the session's QUESTION card (a
// hashed dedup key) never reaches the answered view, and the suppression built
// on it is a no-op — five of six park cards were re-posted AFTER their question
// had been answered.
var _ = Describe("managerParkedProducers", func() {
	It("maps every parked prefix onto its full producer id", func() {
		states := ManagerGateStates{
			managerGateTestState(
				"aaaaaaaa-1111-4000-8000-000000000001",
				"a-mgr",
				ManagerGateGated,
				"registry:waiting",
				"",
			),
			managerGateTestState(
				"bbbbbbbb-2222-4000-8000-000000000002",
				"b-mgr",
				ManagerGateGated,
				"registry:waiting",
				"",
			),
		}

		ids := managerParkedProducers(states, []string{"aaaaaaaa", "bbbbbbbb"})

		Expect(ids).To(ConsistOf(
			ProducerID("aaaaaaaa-1111-4000-8000-000000000001"),
			ProducerID("bbbbbbbb-2222-4000-8000-000000000002"),
		))
	})

	It("drops a prefix with no tracked state, never carrying an empty id", func() {
		// An empty ProducerID would match every item that declared none, which is
		// the opposite of a narrow read.
		states := ManagerGateStates{
			managerGateTestState(
				"aaaaaaaa-1111-4000-8000-000000000001",
				"a-mgr",
				ManagerGateGated,
				"registry:waiting",
				"",
			),
		}

		ids := managerParkedProducers(states, []string{"aaaaaaaa", "deadbeef"})

		Expect(ids).To(Equal([]ProducerID{"aaaaaaaa-1111-4000-8000-000000000001"}))
	})

	It("returns nothing when nothing parked", func() {
		Expect(managerParkedProducers(ManagerGateStates{}, nil)).To(BeEmpty())
	})
})
