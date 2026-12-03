// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package version_test

import (
	"bytes"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/version"
)

var _ = Describe("PrintIfRequested", func() {
	var stdout *bytes.Buffer

	BeforeEach(func() {
		stdout = &bytes.Buffer{}
	})

	// The four released binaries are compared against each other through
	// exactly this output, so the assertion is on the exact line rather than a
	// substring: a stray prefix would make four tags look different from one
	// another.
	DescribeTable("answers the version for a recognised spelling",
		func(arg string) {
			Expect(version.PrintIfRequested(stdout, []string{arg})).To(BeTrue())
			Expect(stdout.String()).To(Equal(version.Version + "\n"))
		},
		Entry("double dash", "--version"),
		Entry("single dash", "-version"),
	)

	It("prints nothing and reports false when the version was not asked for", func() {
		Expect(version.PrintIfRequested(stdout, []string{"-listen=localhost:18080"})).To(BeFalse())
		Expect(stdout.String()).To(BeEmpty())
	})

	It("prints nothing for no arguments", func() {
		Expect(version.PrintIfRequested(stdout, nil)).To(BeFalse())
		Expect(stdout.String()).To(BeEmpty())
	})

	// `-v` is the root command's verbosity flag, so treating it as a version
	// request would silently print the version instead of raising the log
	// level.
	It("does not treat -v as a version request", func() {
		Expect(version.PrintIfRequested(stdout, []string{"-v=2"})).To(BeFalse())
		Expect(stdout.String()).To(BeEmpty())
	})

	It("defaults the version to dev", func() {
		// The actual value is overridden at build time; this pins the local
		// default so a build without ldflags is recognisable as one.
		Expect(version.Version).To(Equal("dev"))
	})
})
