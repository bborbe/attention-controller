// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package boardmetrics_test

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/attention-controller/pkg/boardmetrics"
)

// ⚠️ This test exists because the projection counter is read by an operator
// comparing two scrapes, and both failure modes are silent: a series that is
// never pre-initialised reads "no data" instead of 0 (so an absent route and a
// zero count look the same), and a mis-named or nil CounterVec would still
// increment without ever appearing under the name the scrape greps for. Neither
// shows up through the counterfeiter mock the handler specs use.
func TestLedgerProjectionCounterIsPreInitialisedAndCounts(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := boardmetrics.NewMetrics(registry)

	if got := projectionValue(t, registry); got != 0 {
		t.Fatalf("pre-initialised value = %v, want 0 (an absent series must not read as zero)", got)
	}

	metrics.LedgerProjectionRequestsTotalCounterInc()
	metrics.LedgerProjectionRequestsTotalCounterInc()

	if got := projectionValue(t, registry); got != 2 {
		t.Fatalf("after two increments value = %v, want 2", got)
	}
}

// projectionValue reads the identity projection's series off a registry, failing
// the test when the series or its `projection="identity"` label is missing.
func projectionValue(t *testing.T, registry *prometheus.Registry) float64 {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather failed: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "attention_session_ledger_projection_requests_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "projection" && label.GetValue() == "identity" {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	t.Fatal(
		"series attention_session_ledger_projection_requests_total{projection=\"identity\"} is absent",
	)
	return 0
}
