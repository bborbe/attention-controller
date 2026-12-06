// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

// This file covers a re-run of an identical command whose card was already
// answered AND executed: it must refuse immediately, naming the -resume form,
// and must not post a second card. A re-run whose --reason changed is a NEW ask
// the store leaves open, so it must still post.
//
// ⚠️ It drives the REAL helper against a REAL store, so the duplicate is the one
// the store would close as `redundant_reraise` (measured 2026-12-04: card
// 70dfe4c9 was answered and run at 17:06:03Z; the identical re-run at 17:07:06Z
// posted e5658a38, which the store closed redundant_reraise at 17:08:12Z, and
// the helper then waited out its 300 s timeout on the closed twin).
//
// ⚠️ The discriminator is the Post COUNT, not the elapsed time: on the broken
// build the re-run posts (the store's durable answered index closes the twin
// later, out of the helper's sight), so `posts == 0` fails immediately. The 5 s
// wall-clock bound only catches a fix that still waits.

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// countingStore records how many cards a helper invocation posts.
type countingStore struct {
	realStoreClient
	posts int
}

func (c *countingStore) Post(ctx context.Context, req pkg.PushRequest) (pkg.Item, error) {
	c.posts++
	return c.realStoreClient.Post(ctx, req)
}

var _ = Describe("a re-run after the approved command already ran", func() {
	It("refuses within the bound, runs nothing again, and posts no duplicate", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = db.Close() })

		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store := pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)

		dir := GinkgoT().TempDir()
		cmd := "brew upgrade --cask attention-controller"
		session := "session-1"
		key := stateKey(cmd, dir)

		// The card an earlier invocation posted, answered on the board.
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(session),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:" + session),
			DedupKey:        pkg.DedupKey("command-approval:" + key),
			InterruptClass:  "approve",
			Risk:            pkg.ElevatedRisk,
			Payload:         pkg.Payload(renderPayload(cmd, dir, "")),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: approveLabel, Recommended: true},
				{Label: declineLabel},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		automation := false
		_, err = store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: approveLabel},
			nil,
			&pkg.AnsweredClient{
				UserAgent:  "board",
				RemoteAddr: "127.0.0.1",
				Automation: &automation,
			},
		)
		Expect(err).NotTo(HaveOccurred())

		// The earlier invocation left its key pointing at that card.
		Expect(saveState(ctx, dir, key, state{
			ItemID: item.ItemID.String(),
			Cmd:    cmd,
			Cwd:    dir,
		})).To(Succeed())

		storeClient := &countingStore{realStoreClient: realStoreClient{store: store}}
		runner := &fakeRunner{}
		base := options{
			Cmd:       cmd,
			Cwd:       dir,
			Wait:      0,
			Interval:  minInterval,
			SessionID: session,
			StateDir:  dir,
			Stdout:    &bytes.Buffer{},
			Stderr:    &bytes.Buffer{},
			Store:     storeClient,
			Runner:    runner,
			Clock:     realClock{},
		}

		// First run resumes the answered card and executes it exactly once.
		Expect(run(ctx, base)).To(Equal(0))
		Expect(runner.calls).To(Equal([]string{cmd}))
		Expect(storeClient.posts).To(Equal(0), "resuming an answered card must not post")

		// Second run, identical: the answer was already consumed. The wait is set
		// ABOVE the 5 s bound so a fix that still polls fails the elapsed check
		// rather than passing it by returning early.
		out := &bytes.Buffer{}
		rerun := base
		rerun.Stdout = out
		rerun.Wait = 10 * time.Second
		start := time.Now()
		rc := run(ctx, rerun)
		elapsed := time.Since(start)

		Expect(rc).To(Equal(exitRefused),
			"a re-run after execution must refuse, not fail on the store")
		Expect(elapsed).To(BeNumerically("<", 5*time.Second),
			"a re-run must not wait out the poll timeout")
		Expect(out.String()).To(ContainSubstring("-resume "+item.ItemID.String()),
			"the refusal must name the -resume form and the card")
		Expect(out.String()).To(ContainSubstring("-expect-option"),
			"the refusal must name the expected option")
		Expect(runner.calls).To(Equal([]string{cmd}),
			"the approved command must run exactly once for one answer")
		Expect(storeClient.posts).To(Equal(0),
			"a re-run must add no store item under the answered key")

		// A different --reason changes the payload, which is part of the store's
		// re-raise identity: that is a NEW ask it leaves open, so the helper must
		// post rather than refuse.
		posted := &bytes.Buffer{}
		changed := base
		changed.Stdout = posted
		changed.Reason = "a different reason"
		changed.Wait = 0
		Expect(run(ctx, changed)).NotTo(Equal(0), "an unanswered new ask exits PENDING")
		Expect(storeClient.posts).To(Equal(1),
			"a changed reason is a new ask and must still post")
		Expect(posted.String()).To(ContainSubstring("CARD: "),
			"a changed reason must post a card, not refuse")

		// The changed-reason card runs too, then the ORIGINAL payload is re-run.
		// The state now cites the newer card, so only the consumed list can still
		// recognise the first payload — and it must.
		var secondID string
		for _, line := range strings.Split(posted.String(), "\n") {
			if strings.HasPrefix(line, "CARD: ") {
				secondID = strings.TrimSpace(strings.TrimPrefix(line, "CARD: "))
			}
		}
		Expect(secondID).NotTo(BeEmpty(), "the posted card's id must be readable")

		_, err = store.Answer(
			ctx,
			pkg.ItemID(secondID),
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: approveLabel},
			nil,
			&pkg.AnsweredClient{
				UserAgent:  "board",
				RemoteAddr: "127.0.0.1",
				Automation: &automation,
			},
		)
		Expect(err).NotTo(HaveOccurred())

		answered := base
		answered.Stdout = &bytes.Buffer{}
		answered.Reason = "a different reason"
		answered.Wait = 0
		Expect(run(ctx, answered)).To(Equal(0), "the changed-reason card runs")
		Expect(runner.calls).To(Equal([]string{cmd, cmd}))

		original := base
		original.Stdout = &bytes.Buffer{}
		original.Wait = 0
		Expect(run(ctx, original)).To(Equal(exitRefused),
			"the original payload is still consumed after a different reason ran")
		Expect(storeClient.posts).To(Equal(1),
			"re-running the original payload must not post a third card")
		Expect(runner.calls).To(Equal([]string{cmd, cmd}),
			"the original payload must not run a second time")
	})

	It("fails closed when the store cannot read the consumed card", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		cmd := "brew upgrade --cask attention-controller"
		key := stateKey(cmd, dir)
		Expect(saveState(ctx, dir, key, state{
			ItemID: "70dfe4c9ae131048b3cbb092e54761f9",
			Cmd:    cmd,
			Cwd:    dir,
			UsedAt: "2026-12-04T17:06:03Z",
		})).To(Succeed())

		fake := &fakeStore{
			getFunc: func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return nil, errors.New("store exploded")
			},
		}
		runner := &fakeRunner{}
		rc := run(ctx, options{
			Cmd:       cmd,
			Cwd:       dir,
			Wait:      0,
			Interval:  minInterval,
			SessionID: "session-1",
			StateDir:  dir,
			Stdout:    &bytes.Buffer{},
			Stderr:    &bytes.Buffer{},
			Store:     fake,
			Runner:    runner,
			Clock:     realClock{},
		})

		Expect(rc).To(Equal(exitStoreFailure),
			"a store error must fail closed, not fall through to Post")
		Expect(fake.posts).To(BeEmpty(), "no card may be posted after a failed read")
		Expect(runner.calls).To(BeEmpty(), "nothing may run after a failed read")
	})
})
