// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/format"
)

// ⚠️ This directive is load-bearing, and it is here rather than only in
// client.go. `make generate` does `rm -rf mocks` and then `go generate ./...`,
// and `go generate` executes `//go:generate` lines — never counterfeiter's own
// `//counterfeiter:generate`. The one `//go:generate` that drives counterfeiter
// lives in `pkg/pkg_suite_test.go` and runs with `pkg/` as its working
// directory, so counterfeiter scans `pkg/` and never descends into
// `pkg/vaultapi`. Without this line the mock is deleted by every generate run
// and never rebuilt, and the deletion is silent.
//
//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6@v6.12.2 -generate

func TestVaultAPI(t *testing.T) {
	time.Local = time.UTC
	format.TruncatedDiff = false
	RegisterFailHandler(Fail)
	suiteConfig, reporterConfig := GinkgoConfiguration()
	suiteConfig.Timeout = 120 * time.Second
	RunSpecs(t, "Vault API Test Suite", suiteConfig, reporterConfig)
}
