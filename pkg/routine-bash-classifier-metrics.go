// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "github.com/prometheus/client_golang/prometheus"

// RegisterRoutineBashClassifierMetrics registers the permission classifier's
// availability gauge on registry: 1 when the setting resolves to an existing
// classifier, 0 when it is off, not absolute, or missing.
//
// ⚠️ The resolution runs on every scrape rather than at start-up, so a
// classifier deleted after the process started reads 0 without a restart —
// exactly the 2026-12-21 silent deletion (permission-tier.py removed under a
// running controller) this signal exists to catch.
func RegisterRoutineBashClassifierMetrics(registry prometheus.Registerer, setting string) {
	registry.MustRegister(
		prometheus.NewGaugeFunc(
			prometheus.GaugeOpts{
				Name: "attention_permission_classifier_available",
				Help: "1 when the permission-tier classifier resolves to an existing executable, 0 when off, not absolute, or missing.",
			},
			func() float64 {
				if path, _ := routineBashClassifierPath(setting); path == "" {
					return 0
				}
				return 1
			},
		),
	)
}
