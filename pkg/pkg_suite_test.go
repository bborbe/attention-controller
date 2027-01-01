// Copyright (c) 2025 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/format"
)

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6@v6.12.2 -generate
func TestSuite(t *testing.T) {
	time.Local = time.UTC
	format.TruncatedDiff = false
	RegisterFailHandler(Fail)
	suiteConfig, reporterConfig := GinkgoConfiguration()
	// The 2-CPU github-update-go-agent pod ran only 2464 of ~3750 specs in
	// 120s (2027-01-01). Keep this below go test's default 10m timeout: if that
	// fires first, it panics without naming the spec that was running.
	suiteConfig.Timeout = 540 * time.Second
	RunSpecs(t, "Test Suite", suiteConfig, reporterConfig)
}
