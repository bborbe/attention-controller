// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("RegisterRoutineBashClassifierMetrics", func() {
	// readAvailable gathers the gauge from registry; a missing series is a failure,
	// not a zero, so the probe proves the metric exists.
	readAvailable := func(registry *prometheus.Registry) float64 {
		families, err := registry.Gather()
		Expect(err).NotTo(HaveOccurred())
		for _, family := range families {
			if family.GetName() != "attention_permission_classifier_available" {
				continue
			}
			Expect(family.GetMetric()).To(HaveLen(1))
			return family.GetMetric()[0].GetGauge().GetValue()
		}
		Fail("metric attention_permission_classifier_available not found")
		return 0
	}

	It("reads 1 when the classifier path exists", func() {
		registry := prometheus.NewRegistry()
		classifier := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
		Expect(os.WriteFile(classifier, []byte("#!/bin/sh\n"), 0o755)).To(Succeed())

		pkg.RegisterRoutineBashClassifierMetrics(registry, classifier)

		Expect(readAvailable(registry)).To(Equal(1.0))
	})

	It("reads 0 when the classifier path is missing", func() {
		registry := prometheus.NewRegistry()

		pkg.RegisterRoutineBashClassifierMetrics(
			registry,
			filepath.Join(GinkgoT().TempDir(), "missing", "claude-wrapper"),
		)

		Expect(readAvailable(registry)).To(Equal(0.0))
	})

	It("reads 0 when the classifier is off", func() {
		registry := prometheus.NewRegistry()

		pkg.RegisterRoutineBashClassifierMetrics(registry, pkg.RoutineBashClassifierOff)

		Expect(readAvailable(registry)).To(Equal(0.0))
	})

	It("follows the file on each scrape, so a deletion after start-up shows up", func() {
		registry := prometheus.NewRegistry()
		classifier := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
		Expect(os.WriteFile(classifier, []byte("#!/bin/sh\n"), 0o755)).To(Succeed())
		pkg.RegisterRoutineBashClassifierMetrics(registry, classifier)
		Expect(readAvailable(registry)).To(Equal(1.0))

		Expect(os.Remove(classifier)).To(Succeed())

		Expect(readAvailable(registry)).To(Equal(0.0))
	})
})
