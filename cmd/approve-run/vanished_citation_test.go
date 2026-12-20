// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

// This file covers a state record citing a card the store no longer holds: the
// helper must refuse with a named recovery instead of printing FAILED: no such
// item, must never re-post automatically, and must keep the live-citation and
// consumed-citation paths intact.
//
// ⚠️ The discriminator is the OUTPUT and the POST COUNT, not elapsed time alone:
// the old branch returned FAILED: no such item immediately too, so a test that
// only asserted a fast non-zero exit would pass on the broken build.

import (
	"bytes"
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("a state record citing a vanished card", func() {
	It("refuses with a named recovery, never FAILED: no such item, and posts nothing", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		cmd := "launchctl kickstart -k gui/501/com.bborbe.attention-controller"
		key := stateKey(cmd, dir)
		missing := "0ded237aa03427116d2e42d80dac51ca"

		Expect(saveState(ctx, dir, key, state{
			ItemID: missing,
			Cmd:    cmd,
			Cwd:    dir,
		})).To(Succeed())

		store := &fakeStore{
			getFunc: func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return nil, pkg.ErrItemNotFound
			},
		}
		runner := &fakeRunner{}
		out := &bytes.Buffer{}
		start := time.Now()
		rc := run(ctx, options{
			Cmd:       cmd,
			Cwd:       dir,
			Wait:      10 * time.Second,
			Interval:  minInterval,
			SessionID: "session-1",
			StateDir:  dir,
			Stdout:    out,
			Stderr:    &bytes.Buffer{},
			Store:     store,
			Runner:    runner,
			Clock:     realClock{},
		})
		elapsed := time.Since(start)

		Expect(rc).To(Equal(exitRefused),
			"a vanished citation must refuse with the named-recovery exit code")
		Expect(elapsed).To(BeNumerically("<", 5*time.Second),
			"a vanished citation must not wait out the poll timeout")
		Expect(out.String()).NotTo(ContainSubstring("FAILED: no such item"),
			"the FAILED: no such item dead end is the defect this task removes")
		Expect(out.String()).To(ContainSubstring("REFUSED:"))
		Expect(out.String()).To(ContainSubstring("--cwd"),
			"the refusal must name the measured recovery (a different --cwd)")
		Expect(out.String()).To(ContainSubstring("fresh card"),
			"the refusal must say the recovery posts a fresh card")
		Expect(out.String()).NotTo(ContainSubstring("CARD: "+missing+" (resumed)"),
			"a missing card must not be announced as resumed")
		Expect(store.posts).To(BeEmpty(),
			"a vanished citation must not post a fresh card automatically")
		Expect(runner.calls).To(BeEmpty(), "nothing may run")
	})

	It("distinguishes an executed record from a merely expired one", func() {
		ctx := context.Background()
		cmd := "brew upgrade --cask attention-controller"

		// Fixture A: the consumed entry ran — refused as already consumed.
		dirA := GinkgoT().TempDir()
		payload := renderPayload(cmd, dirA, "")
		Expect(saveState(ctx, dirA, stateKey(cmd, dirA), state{
			ItemID: "aed1f831ea239560d26cd2e486a6f0b3",
			Cmd:    cmd,
			Cwd:    dirA,
			Consumed: []consumedRecord{
				{
					Payload: payloadFingerprint(payload),
					ItemID:  "aed1f831ea239560d26cd2e486a6f0b3",
					UsedAt:  "2026-12-06T18:09:43Z",
				},
			},
		})).To(Succeed())
		executedStore := &fakeStore{}
		executedOut := &bytes.Buffer{}
		executedRC := run(ctx, options{
			Cmd:       cmd,
			Cwd:       dirA,
			Wait:      0,
			Interval:  minInterval,
			SessionID: "session-1",
			StateDir:  dirA,
			Stdout:    executedOut,
			Stderr:    &bytes.Buffer{},
			Store:     executedStore,
			Runner:    &fakeRunner{},
			Clock:     realClock{},
		})
		Expect(executedRC).To(Equal(exitRefused))
		Expect(executedOut.String()).To(ContainSubstring("already consumed"))
		Expect(executedOut.String()).To(ContainSubstring("-resume"))
		Expect(executedStore.posts).To(BeEmpty(),
			"an executed record must not re-post")

		// Fixture B: the card merely expired — refused as a vanished citation.
		dirB := GinkgoT().TempDir()
		Expect(saveState(ctx, dirB, stateKey(cmd, dirB), state{
			ItemID: "0ded237aa03427116d2e42d80dac51ca",
			Cmd:    cmd,
			Cwd:    dirB,
		})).To(Succeed())
		expiredStore := &fakeStore{
			getFunc: func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return nil, pkg.ErrItemNotFound
			},
		}
		expiredOut := &bytes.Buffer{}
		expiredRC := run(ctx, options{
			Cmd:       cmd,
			Cwd:       dirB,
			Wait:      0,
			Interval:  minInterval,
			SessionID: "session-1",
			StateDir:  dirB,
			Stdout:    expiredOut,
			Stderr:    &bytes.Buffer{},
			Store:     expiredStore,
			Runner:    &fakeRunner{},
			Clock:     realClock{},
		})
		Expect(expiredRC).To(Equal(exitRefused))
		Expect(expiredOut.String()).To(ContainSubstring("no longer holds"))
		Expect(expiredOut.String()).To(ContainSubstring("--cwd"))
		Expect(expiredOut.String()).NotTo(ContainSubstring("already consumed"))
		Expect(expiredStore.posts).To(BeEmpty())

		Expect(executedOut.String()).NotTo(Equal(expiredOut.String()),
			"the executed and expired records must produce different refusals")
	})

	It("refuses a legacy consumed record whose cited card is gone", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		cmd := "brew upgrade --cask attention-controller"
		Expect(saveState(ctx, dir, stateKey(cmd, dir), state{
			ItemID:  "70dfe4c9ae131048b3cbb092e54761f9",
			Cmd:     cmd,
			Cwd:     dir,
			UsedAt:  "2026-12-04T17:06:03Z",
			Payload: renderPayload(cmd, dir, ""),
		})).To(Succeed())
		store := &fakeStore{
			getFunc: func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return nil, pkg.ErrItemNotFound
			},
		}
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
			"a used_at record whose card is gone must refuse, not re-ask")
		Expect(out.String()).To(ContainSubstring("already consumed"))
		Expect(store.posts).To(BeEmpty(), "an executed record must not re-post")
		Expect(runner.calls).To(BeEmpty(), "nothing may run")
	})

	It("still resumes a live citation and waits to its deadline", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		cmd := "echo hi"
		live := "b2c2c2c2b2c2c2c2b2c2c2c2b2c2c2c2"
		Expect(saveState(ctx, dir, stateKey(cmd, dir), state{
			ItemID: live,
			Cmd:    cmd,
			Cwd:    dir,
		})).To(Succeed())

		store := &fakeStore{
			getFunc: func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return &pkg.Item{ItemID: pkg.ItemID(live), State: pkg.OpenState}, nil
			},
		}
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
			Clock:     &fakeClock{now: time.Now()},
		})

		Expect(rc).To(Equal(exitPending),
			"a live citation must still resume and reach its deadline")
		Expect(out.String()).To(ContainSubstring("CARD: " + live + " (resumed)"))
		Expect(out.String()).To(ContainSubstring("PENDING: " + live))
		Expect(store.posts).To(BeEmpty())
		Expect(runner.calls).To(BeEmpty())
	})
})
