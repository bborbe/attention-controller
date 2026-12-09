// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// metricValue reads a gathered metric's value, whichever type it is.
func metricValue(metric *dto.Metric) float64 {
	if counter := metric.GetCounter(); counter != nil {
		return counter.GetValue()
	}
	return metric.GetGauge().GetValue()
}

var _ = Describe("channel-abort cache metrics", func() {
	Describe("RegisterChannelAbortCacheMetrics", func() {
		It("exports the three counters and the touched gauge on the given registry", func() {
			DeferCleanup(func() {
				channelAbortCacheHits.Store(0)
				channelAbortCacheDeltas.Store(0)
				channelAbortCacheFulls.Store(0)
				channelAbortTouchedPerPass.Store(0)
			})
			channelAbortCacheHits.Store(7)
			channelAbortCacheDeltas.Store(3)
			channelAbortCacheFulls.Store(2)
			channelAbortTouchedPerPass.Store(11)

			registry := prometheus.NewRegistry()
			RegisterChannelAbortCacheMetrics(registry)

			families, err := registry.Gather()
			Expect(err).To(BeNil())

			// client_golang may strip the `_total` suffix from a counter family on
			// gather, so normalise both forms before comparing.
			got := map[string]float64{}
			for _, family := range families {
				name := strings.TrimSuffix(family.GetName(), "_total")
				for _, metric := range family.GetMetric() {
					got[name] = metricValue(metric)
				}
			}

			Expect(got).To(HaveKeyWithValue("attention_channel_abort_cache_hits", 7.0))
			Expect(got).To(HaveKeyWithValue("attention_channel_abort_cache_deltas", 3.0))
			Expect(got).To(HaveKeyWithValue("attention_channel_abort_cache_fulls", 2.0))
			Expect(got).To(HaveKeyWithValue("attention_channel_abort_cache_touched_per_pass", 11.0))
		})
	})

	Describe("the per-pass touched counter", func() {
		It("increments once per channel read", func() {
			root := GinkgoT().TempDir()
			reader := NewTranscriptReader(root)
			path := writeTranscript(
				root,
				"11111111-2222-3333-4444-555555555555",
				"{\"type\":\"user\"}\n",
			)

			before := channelAbortTouched.Load()
			reader.GateEvidence(path)
			Expect(channelAbortTouched.Load()).To(Equal(before + 1))
		})
	})
})
