// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build e2e

package e2e

import (
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/handler"
)

// readinessElapsed extracts the elapsed duration waitReady reports after
// "after " in its timeout error.
func readinessElapsed(err error) time.Duration {
	parts := strings.SplitN(err.Error(), "after ", 2)
	ExpectWithOffset(1, parts).To(HaveLen(2), "error carries no elapsed duration: %s", err.Error())
	elapsed, parseErr := time.ParseDuration(strings.TrimSpace(parts[1]))
	ExpectWithOffset(1, parseErr).NotTo(HaveOccurred(), "unparseable duration in: %s", err.Error())
	return elapsed
}

// The readiness timeout error must name the init step the startup gate is
// holding and how long the wait ran, so a red `make e2e` names its cause.
//
// ⚠️ The stub is the REAL StartupGate, not a hand-written body: a shape the
// binary never emits would let the parser pass on a fixture while the live
// gate still timed out bare. Two distinct step names and two distinct waits
// defeat a hardcoded string or constant.
var _ = Describe("waitReady", func() {
	DescribeTable("names the init step still running and the elapsed wait",
		func(step string, wait time.Duration) {
			gate := handler.NewStartupGate(nil)
			gate.Step(step)
			server := httptest.NewServer(gate)
			defer server.Close()

			err := waitReady(server.URL+"/", time.Now().Add(wait))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(step))

			elapsed := readinessElapsed(err)
			Expect(elapsed).To(BeNumerically(">=", wait))
			Expect(elapsed).To(BeNumerically("<=", wait+2*time.Second))
		},
		Entry("build-task-index", "build-task-index", 250*time.Millisecond),
		Entry("create-store", "create-store", 650*time.Millisecond),
	)
})
