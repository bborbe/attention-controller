// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"fmt"
	"time"
	"unsafe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("transcriptChannelAbortsMaxEntries", func() {
	// The per-pass working set measured on the operator's Mac, 2026-12-09: a steady
	// wake pass touched 317–334 distinct paths over 50 consecutive passes against a
	// deduped session population of 4,956.
	const observedMaxTouchedPerPass = 334

	It("exceeds the observed per-pass working set with headroom", func() {
		// The cap must sit ABOVE the working set, never under it — 256 sat ~25 % under
		// and evicted what every pass had just written.
		Expect(transcriptChannelAbortsMaxEntries).To(
			BeNumerically(">=", 2*observedMaxTouchedPerPass),
		)
	})

	It("bounds worst-case memory well under the footprint bar", func() {
		worstCase := int(unsafe.Sizeof(transcriptChannelAborts{})) *
			transcriptChannelAbortsMaxEntries
		// ~256 B/entry including the key header, path bytes and carry; even the bare
		// struct at 136 B × cap must stay far below the 150 MB bar.
		Expect(worstCase).To(BeNumerically("<", 1<<20))
	})

	It("stays at the cap and evicts the oldest entry when overfilled", func() {
		reader, ok := NewTranscriptReader("").(*transcriptReader)
		Expect(ok).To(BeTrue())
		base := time.Unix(1_000_000, 0)
		total := transcriptChannelAbortsMaxEntries + 50
		for i := 0; i < total; i++ {
			reader.storeChannelAborts(
				fmt.Sprintf("path-%05d", i),
				transcriptChannelAborts{mtime: base.Add(time.Duration(i) * time.Second)},
			)
		}
		Expect(reader.channelAborts).To(HaveLen(transcriptChannelAbortsMaxEntries))
		// The newest entries are retained; the oldest (smallest mtime) are evicted.
		Expect(reader.channelAborts).To(HaveKey(fmt.Sprintf("path-%05d", total-1)))
		Expect(reader.channelAborts).To(HaveKey("path-00050"))
		Expect(reader.channelAborts).NotTo(HaveKey("path-00000"))
	})
})
