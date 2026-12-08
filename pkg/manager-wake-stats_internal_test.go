// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The pass counters are the reading SC3b depends on: a card reaches the store,
// a pass sees it within one tick, and it is still typed ~46 s later. Without a
// per-pass tally of kept / enqueued / flushed, the only way to attribute that
// gap was to infer it from log timestamps — which produced two withdrawn
// readings in one evening. These specs pin the counters themselves so the
// instrument cannot silently stop counting.
var _ = Describe("wakePass stats", func() {
	var pass *wakePass

	BeforeEach(func() {
		pass = &wakePass{
			job: &managerWakeJob{
				pending: map[string]map[string]*managerWakeBatch{},
			},
			now: libtime.NewDateTime(2026, stdtime.December, 8, 12, 0, 0, 0, stdtime.UTC),
		}
	})

	It("counts each entry it buffers", func() {
		pass.enqueue("mgr-1", Item{ItemID: "item-1"})
		pass.enqueue("mgr-1", Item{ItemID: "item-2"})
		Expect(pass.stats.enqueued).To(Equal(2))
	})

	It("does not count the same entry twice in one batch", func() {
		pass.enqueue("mgr-1", Item{ItemID: "item-1"})
		pass.enqueue("mgr-1", Item{ItemID: "item-1"})
		Expect(pass.stats.enqueued).To(Equal(1))
		Expect(pass.job.pending["mgr-1"]).To(HaveLen(1))
	})

	It("counts one buffer per producer session, not one per item", func() {
		pass.enqueue("mgr-1", Item{ItemID: "item-1", ProducerID: "prod-a"})
		pass.enqueue("mgr-1", Item{ItemID: "item-2", ProducerID: "prod-b"})
		Expect(pass.job.pending["mgr-1"]).To(HaveLen(2))
		Expect(pass.stats.enqueued).To(Equal(2))
	})

	It("counts a parked manager and skips both timed arms", func() {
		pass.job.parks = map[string]string{"mgr-1": "no-pane"}
		pass.wake("mgr-1")
		Expect(pass.stats.parked).To(Equal(1))
		// A parked manager must not reach the store or transcript arms, so no
		// time accrues — this is the "stuck, not slow" case the pending/parked
		// counters exist to separate from a genuinely slow pass.
		Expect(pass.stats.storeS).To(Equal(0.0))
		Expect(pass.stats.transcriptS).To(Equal(0.0))
		Expect(pass.stats.enqueued).To(Equal(0))
	})

	It("starts every pass at zero", func() {
		Expect(pass.stats.kept).To(Equal(0))
		Expect(pass.stats.enqueued).To(Equal(0))
		Expect(pass.stats.flushed).To(Equal(0))
	})
})
