// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/gateguard"
)

var _ = Describe("parse", func() {
	It("defaults to the tick verb", func() {
		cfg, code := parse(nil)
		Expect(code).To(Equal(exitOK))
		Expect(cfg.verb).To(Equal("tick"))
		Expect(cfg.label).To(Equal(defaultLabel))
	})

	It("accepts the on verb with an owner", func() {
		cfg, code := parse([]string{"on", "--owner", "session-abc"})
		Expect(code).To(Equal(exitOK))
		Expect(cfg.owner).To(Equal("session-abc"))
	})

	It("refuses the on verb without an owner", func() {
		_, code := parse([]string{"on"})
		Expect(code).To(Equal(exitRefused))
	})

	It("refuses an unknown verb", func() {
		_, code := parse([]string{"explode"})
		Expect(code).To(Equal(exitRefused))
	})

	It("carries the ttl and ceiling flags", func() {
		cfg, code := parse([]string{"tick", "--ttl", "10m", "--ceiling", "20m"})
		Expect(code).To(Equal(exitOK))
		Expect(cfg.ttl).To(Equal(10 * time.Minute))
		Expect(cfg.ceiling).To(Equal(20 * time.Minute))
	})
})

var _ = Describe("printOutcome", func() {
	It("prints one line per outcome kind", func() {
		window := &gateguard.State{Owner: "session-abc"}
		cases := map[string]string{
			gateguard.OutcomeOff:     "gate off",
			gateguard.OutcomeWithin:  "within window",
			gateguard.OutcomeOverdue: "card posted",
			gateguard.OutcomeHealed:  "job reloaded",
		}
		for kind, want := range cases {
			var out bytes.Buffer
			printOutcome(gateguard.Outcome{Kind: kind, Window: window}, &out)
			Expect(out.String()).To(ContainSubstring(want), "kind %s", kind)
		}
	})
})
