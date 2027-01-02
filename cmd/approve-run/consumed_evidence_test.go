// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

// This file is SC3's test: the duplicate-card refusal must be exercisable
// WITHOUT destroying the only record that a key was consumed.
//
// ⚠️ The failure it pins is a test-design failure, not a code one. <key>.json was
// both the guard's state and its evidence, and the documented way to force a
// fresh card is to delete it — so any test of the refusal had to choose between
// proving the guard works and keeping the proof that it could. Measured
// 2026-12-06: a worker cleared the record and re-ran, and the helper posted
// duplicate card aed1f831… then held 338 s past its 300 s deadline.
//
// ⚠️ The assertion is on the OUTPUT and the POST COUNT, not on a log line: a
// fix that still posts and merely logs differently must fail here.

import (
	"bytes"
	"context"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("a consumed key whose record was cleared", func() {
	It("still refuses the re-run, names the surviving evidence, and posts nothing", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		cmd := "brew upgrade --cask attention-controller"
		key := stateKey(cmd, dir)
		itemID := "aed1f831ea239560d26cd2e486a6f0b3"
		payload := noneBoundPayload(cmd, dir)

		// The helper consumed the key once: the record and the evidence log both exist.
		markUsed(ctx, dir, key, itemID, payload)
		evidence := consumedEvidencePath(dir, key)
		Expect(evidence).To(BeARegularFile(), "consumption must write the evidence log")

		// The documented workaround: clear the record to force a fresh card. This
		// is exactly what made the guard untestable — it used to erase the proof.
		Expect(os.Remove(statePath(dir, key))).To(Succeed())
		Expect(statePath(dir, key)).NotTo(BeAnExistingFile())
		Expect(evidence).To(BeARegularFile(), "clearing the record must not touch the evidence")

		store := &fakeStore{}
		runner := &fakeRunner{}
		out := &bytes.Buffer{}
		rc := run(ctx, options{
			Cmd:       cmd,
			Cwd:       dir,
			Wait:      0,
			Interval:  minInterval,
			SessionID: "session-1",
			StateDir:  dir,
			Stdout:    out,
			Stderr:    &bytes.Buffer{},
			Store:     store,
			Runner:    runner,
			Clock:     realClock{},
		})

		Expect(rc).To(Equal(exitRefused),
			"a cleared record must refuse, not fall through to a fresh Post")
		Expect(store.posts).To(BeEmpty(),
			"a cleared consumed key must not mint a duplicate card")
		Expect(runner.calls).To(BeEmpty(),
			"a cleared consumed key must run nothing")

		// SC2's observable: the output names the cleared state and the evidence,
		// so it is distinguishable from a genuine first run.
		Expect(out.String()).To(ContainSubstring("it was cleared"),
			"the refusal must say the record was cleared, not treat the run as new")
		Expect(out.String()).To(ContainSubstring(evidence),
			"the refusal must name the evidence path")
		Expect(out.String()).To(ContainSubstring(itemID),
			"the refusal must name the consumed card")
		Expect(out.String()).To(ContainSubstring("-expect-option"),
			"the refusal must keep the deliberate re-run form")
	})

	It("does not refuse a key that never ran", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		cmd := "brew upgrade --cask attention-controller"

		// No record, no evidence: the negative control. Without this the first
		// spec would pass on a helper that refused every invocation.
		_, stop := refuseConsumedReRun(
			ctx, options{StateDir: dir}, cmd, dir, renderPayload(cmd, dir, ""), state{},
		)
		Expect(stop).To(BeFalse(), "a key that never ran must not be refused")
	})
})
