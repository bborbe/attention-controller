// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("parseSessionLedgerRetention", func() {
	var ctx context.Context

	BeforeEach(func() { ctx = context.Background() })

	It("parses a duration", func() {
		got, err := parseSessionLedgerRetention(ctx, "336h")
		Expect(err).To(BeNil())
		Expect(got).NotTo(BeNil())
	})

	// An empty value is "no window" — the behaviour before the bound existed — so a
	// caller that builds the application without the flag keeps serving every row
	// rather than failing to start. A fixture does exactly that.
	It("treats an empty value as no window", func() {
		got, err := parseSessionLedgerRetention(ctx, "")
		Expect(err).To(BeNil())
		Expect(got).NotTo(BeNil())
		Expect(*got).To(Equal(libtime.Duration(0)))
	})

	It("refuses zero", func() {
		_, err := parseSessionLedgerRetention(ctx, "0s")
		Expect(err).NotTo(BeNil())
	})

	It("refuses a negative value", func() {
		_, err := parseSessionLedgerRetention(ctx, "-1h")
		Expect(err).NotTo(BeNil())
	})

	It("refuses an unparseable value", func() {
		_, err := parseSessionLedgerRetention(ctx, "not-a-duration")
		Expect(err).NotTo(BeNil())
	})
})
