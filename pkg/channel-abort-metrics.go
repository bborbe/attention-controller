// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "github.com/prometheus/client_golang/prometheus"

// RegisterChannelAbortCacheMetrics registers the channel-abort cache's outcome
// counters and its per-pass touched-path gauge on the given registry.
//
// The three counters are CounterFuncs reading the process-wide atomics at scrape
// time, so the increment sites in transcript-reader.go stay untouched — this is
// the read side only. The gauge is a GaugeFunc reading the last wake pass's
// touched count, which WakeOnce stores.
//
// ⚠️ Registered on prometheus.DefaultRegisterer in main — the registry
// promhttp.Handler serves at /metrics AND the one the push job forwards — so a
// live scrape shows them. A spec constructs the same funcs on a private registry
// and reads zero, because a spec never exercises the channel-abort path.
//
// The touched gauge is the reading the cap hypothesis needs and that
// len(r.channelAborts) cannot give: the map is capped at 256 and evicts before
// every insert, so its length reads 256 regardless of what a pass touched.
func RegisterChannelAbortCacheMetrics(registry prometheus.Registerer) {
	registry.MustRegister(
		prometheus.NewCounterFunc(
			prometheus.CounterOpts{
				Name: "attention_channel_abort_cache_hits_total",
				Help: "Total channel-abort cache hits: a transcript unchanged since its last read.",
			},
			func() float64 { return float64(channelAbortCacheHits.Load()) },
		),
		prometheus.NewCounterFunc(
			prometheus.CounterOpts{
				Name: "attention_channel_abort_cache_deltas_total",
				Help: "Total channel-abort cache deltas: a transcript only appended to since its last read.",
			},
			func() float64 { return float64(channelAbortCacheDeltas.Load()) },
		),
		prometheus.NewCounterFunc(
			prometheus.CounterOpts{
				Name: "attention_channel_abort_cache_fulls_total",
				Help: "Total channel-abort cache full scans: a stat error, a cache miss, or a non-append change.",
			},
			func() float64 { return float64(channelAbortCacheFulls.Load()) },
		),
		prometheus.NewGaugeFunc(
			prometheus.GaugeOpts{
				Name: "attention_channel_abort_cache_touched_per_pass",
				Help: "Distinct transcript paths whose channel-abort facts the last manager wake pass read.",
			},
			func() float64 { return float64(channelAbortTouchedPerPass.Load()) },
		),
	)
}
