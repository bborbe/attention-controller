// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

// This file covers the citation of a card the store reports as answered with an
// option the caller names in -expect-option, where the option label is NOT the
// helper's own `run it`: a card posted by another producer (attention-ask.py's
// `approve` / `not now`) carries an option verdict() has never seen, so the
// helper refused it as "unanswered" although the store carried the answer
// (measured 2026-12-13, card 2b9dee0c).

import (
	"bytes"
	"context"
	"path/filepath"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// citationOptions builds the invocation for a -resume citation against the
// recording fake store.
func citationOptions(
	dir string,
	store *fakeStore,
	runner *fakeRunner,
	out *bytes.Buffer,
	expect string,
) options {
	return options{
		Cwd:          dir,
		Wait:         0,
		Interval:     minInterval,
		SessionID:    "session-1",
		StateDir:     dir,
		Resume:       testItemID,
		ExpectOption: expect,
		Stdout:       out,
		Stderr:       &bytes.Buffer{},
		Store:        store,
		Runner:       runner,
		Clock:        &fakeClock{now: time.Now()},
	}
}

var _ = Describe("a citation answered with a non-helper option label", func() {
	var (
		ctx   context.Context
		dir   string
		store *fakeStore
		run_  *fakeRunner
	)
	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		store = &fakeStore{}
		run_ = &fakeRunner{}
	})

	It("resumes and executes a card answered with the option the caller names", func() {
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return answeredCard("echo hi", dir, "approve"), nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitOK))
		Expect(run_.calls).To(Equal([]string{"echo hi"}))
		Expect(out.String()).To(ContainSubstring("CARD: " + testItemID + " (resumed)"))
		Expect(out.String()).To(ContainSubstring("APPROVED: " + testItemID + " -- approve"))
		Expect(out.String()).To(ContainSubstring("EXIT: 0"))
	})

	It("runs the -cmd the cited card's payload names when the payload is prose", func() {
		item := &pkg.Item{
			ItemID:     pkg.ItemID(testItemID),
			ProducerID: pkg.ProducerID("producer-1"),
			State:      pkg.ClosedState,
			Payload:    pkg.Payload("approve: `echo hi` — restarts the thing"),
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "approve"},
			AnsweredBy: "attention-board",
			AnsweredClient: &pkg.AnsweredClient{
				UserAgent: "board", RemoteAddr: "127.0.0.1",
			},
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		opts := citationOptions(dir, store, run_, out, "approve")
		opts.Cmd = "echo hi"
		code := run(ctx, opts)

		Expect(code).To(Equal(exitOK))
		Expect(run_.calls).To(Equal([]string{"echo hi"}))
		Expect(out.String()).To(ContainSubstring("CARD: " + testItemID + " (resumed)"))
		Expect(out.String()).To(ContainSubstring("APPROVED: " + testItemID + " -- approve"))
	})

	It("refuses a -cmd the cited card's payload does not name", func() {
		item := &pkg.Item{
			ItemID:     pkg.ItemID(testItemID),
			ProducerID: pkg.ProducerID("producer-1"),
			State:      pkg.ClosedState,
			Payload:    pkg.Payload("approve: `echo other` — restarts the thing"),
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "approve"},
			AnsweredBy: "attention-board",
			AnsweredClient: &pkg.AnsweredClient{
				UserAgent: "board", RemoteAddr: "127.0.0.1",
			},
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		opts := citationOptions(dir, store, run_, out, "approve")
		opts.Cmd = "echo hi"
		code := run(ctx, opts)

		Expect(code).To(Equal(exitRefused))
		Expect(run_.calls).To(BeEmpty())
		Expect(out.String()).To(ContainSubstring("carries no readable command"))
	})

	It("declines a decline label even when the caller names it exactly", func() {
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return answeredCard("echo hi", dir, "not now"), nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "not now"))

		Expect(code).To(Equal(exitDeclined))
		Expect(run_.calls).To(BeEmpty(), "a decline must never release execution")
		Expect(out.String()).To(ContainSubstring("DECLINED: " + testItemID + " -- nothing ran"))
	})

	It("declines a card option the card marks as not recommended", func() {
		item := answeredCard("echo hi", dir, "proceed")
		item.Options = pkg.AnswerOptions{
			{Label: "proceed", Recommended: true},
			{Label: "later", Recommended: false},
		}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "later"}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "later"))

		Expect(code).To(Equal(exitDeclined))
		Expect(run_.calls).To(BeEmpty(), "a non-recommended option must never release execution")
		Expect(out.String()).To(ContainSubstring("DECLINED: " + testItemID + " -- nothing ran"))
	})

	It("executes a held open card carrying an answer stamp", func() {
		now := libtime.NewCurrentDateTime().Now()
		item := answeredCard("echo hi", dir, "approve")
		item.State = pkg.OpenState
		item.AnsweredAt = &now
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitOK))
		Expect(run_.calls).To(Equal([]string{"echo hi"}))
	})

	It("executes an awaiting-evidence card answered with the expected option", func() {
		item := answeredCard("echo hi", dir, "approve")
		item.State = pkg.AwaitingEvidenceState
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitOK))
		Expect(run_.calls).To(Equal([]string{"echo hi"}))
	})

	It("refuses when the answer changes to a different option while polling", func() {
		approved := answeredCard("echo hi", dir, "approve")
		changed := answeredCard("echo hi", dir, "maybe")
		calls := 0
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			calls++
			if calls == 1 {
				return approved, nil
			}
			return changed, nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitRefused))
		Expect(run_.calls).To(BeEmpty())
		Expect(out.String()).To(ContainSubstring(`answered "maybe", expected "approve"`))
	})

	It("refuses a prose payload whose first backtick span is not the -cmd", func() {
		item := &pkg.Item{
			ItemID:     pkg.ItemID(testItemID),
			ProducerID: pkg.ProducerID("producer-1"),
			State:      pkg.ClosedState,
			Payload:    pkg.Payload("approve: `echo hi`; note `echo other` is separate"),
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "approve"},
			AnsweredBy: "attention-board",
			AnsweredClient: &pkg.AnsweredClient{
				UserAgent: "board", RemoteAddr: "127.0.0.1",
			},
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		opts := citationOptions(dir, store, run_, out, "approve")
		opts.Cmd = "echo other"
		code := run(ctx, opts)

		Expect(code).To(Equal(exitRefused))
		Expect(run_.calls).To(BeEmpty())
		Expect(out.String()).To(ContainSubstring("carries no readable command"))
	})

	It("refuses an empty -cmd on a prose payload", func() {
		item := &pkg.Item{
			ItemID:     pkg.ItemID(testItemID),
			ProducerID: pkg.ProducerID("producer-1"),
			State:      pkg.ClosedState,
			Payload:    pkg.Payload("approve: `echo hi` — restarts the thing"),
			Answer:     &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "approve"},
			AnsweredBy: "attention-board",
			AnsweredClient: &pkg.AnsweredClient{
				UserAgent: "board", RemoteAddr: "127.0.0.1",
			},
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitRefused))
		Expect(run_.calls).To(BeEmpty())
		Expect(out.String()).To(ContainSubstring("carries no readable command"))
	})
})

var _ = Describe("citation refusal messages", func() {
	var (
		ctx   context.Context
		dir   string
		store *fakeStore
		run_  *fakeRunner
	)
	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		store = &fakeStore{}
		run_ = &fakeRunner{}
	})

	It("says open for a card with no answer", func() {
		openItem := &pkg.Item{
			ItemID:     pkg.ItemID(testItemID),
			ProducerID: pkg.ProducerID("producer-1"),
			State:      pkg.OpenState,
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return openItem, nil
		}
		openOut := &bytes.Buffer{}
		openCode := run(ctx, citationOptions(dir, store, run_, openOut, "approve"))
		Expect(openCode).To(Equal(exitRefused))
		Expect(openOut.String()).To(ContainSubstring("is open, not ANSWERED"))
		Expect(run_.calls).To(BeEmpty())
	})

	It("names state, answer and expected when the answered card is unreadable", func() {
		now := libtime.NewCurrentDateTime().Now()
		unreadable := &pkg.Item{
			ItemID:     pkg.ItemID(testItemID),
			ProducerID: pkg.ProducerID("producer-1"),
			State:      pkg.AnsweredState,
			AnsweredAt: &now,
			AnsweredBy: "operator",
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return unreadable, nil
		}
		unreadableOut := &bytes.Buffer{}
		unreadableCode := run(ctx, citationOptions(dir, store, run_, unreadableOut, "approve"))
		Expect(unreadableCode).To(Equal(exitRefused))
		Expect(unreadableOut.String()).To(ContainSubstring("state: answered"))
		Expect(unreadableOut.String()).To(ContainSubstring("answer: none"))
		Expect(unreadableOut.String()).To(ContainSubstring(`expected "approve"`))
		Expect(unreadableOut.String()).NotTo(ContainSubstring("is open, not ANSWERED"))
		Expect(run_.calls).To(BeEmpty())
	})

	It("names what the card answered when it answered a different option", func() {
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return answeredCard("echo hi", dir, "not now"), nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitRefused))
		Expect(out.String()).To(ContainSubstring(`answered "not now", expected "approve"`))
		Expect(run_.calls).To(BeEmpty())
	})

	It("refuses a hidden answer kind", func() {
		item := answeredCard("echo hi", dir, "approve")
		item.Answer = &pkg.Answer{Kind: pkg.HiddenAnswerKind}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitRefused))
		Expect(out.String()).To(ContainSubstring("is hidden, not ANSWERED"))
		Expect(run_.calls).To(BeEmpty())
	})

	It("refuses a skip answer kind", func() {
		item := answeredCard("echo hi", dir, "approve")
		item.Answer = &pkg.Answer{Kind: pkg.SkipAnswerKind}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitRefused))
		Expect(out.String()).To(ContainSubstring(`answered "", expected "approve"`))
		Expect(run_.calls).To(BeEmpty())
	})

	It("names a multi-value answer by its joined values", func() {
		item := answeredCard("echo hi", dir, "approve")
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Values: []string{"approve", "yes"}}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return item, nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, run_, out, "approve"))

		Expect(code).To(Equal(exitRefused))
		Expect(out.String()).To(ContainSubstring(`answered "approve, yes", expected "approve"`))
		Expect(run_.calls).To(BeEmpty())
	})
})

var _ = Describe("the known-good run it citation", func() {
	It("still resumes and executes the card exactly once", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		store := &fakeStore{}
		runner := &fakeRunner{}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return answeredCard("echo hi", dir, approveLabel), nil
		}
		out := &bytes.Buffer{}
		code := run(ctx, citationOptions(dir, store, runner, out, approveLabel))

		Expect(code).To(Equal(exitOK))
		Expect(runner.calls).To(Equal([]string{"echo hi"}),
			"the run it fixture must execute exactly once")
		Expect(out.String()).To(ContainSubstring("CARD: " + testItemID + " (resumed)"))
		Expect(out.String()).To(ContainSubstring("APPROVED: " + testItemID + " -- run it"))
	})
})

var _ = Describe("a citation after the store reopens its persisted state", func() {
	It("cites an answered card within two minutes of the restart", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "store.bolt")

		db1, err := libboltkv.OpenFile(ctx, path)
		Expect(err).NotTo(HaveOccurred())
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store1 := pkg.NewAttentionStore(
			db1,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)

		// A card shaped like the one another producer posted: prose payload,
		// `approve` / `not now` options.
		item, err := store1.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("session-1"),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:session-1"),
			DedupKey:        pkg.DedupKey("command-approval:restart"),
			InterruptClass:  "pick",
			Risk:            pkg.ElevatedRisk,
			Payload:         pkg.Payload("approve: `echo hi` — restarts the thing"),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "approve", Recommended: true},
				{Label: "not now"},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		automation := false
		_, err = store1.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "approve"},
			nil,
			&pkg.AnsweredClient{
				UserAgent:  "board",
				RemoteAddr: "127.0.0.1",
				Automation: &automation,
			},
		)
		Expect(err).NotTo(HaveOccurred())
		// The card is closed, the shape card 2b9dee0c carries now.
		_, err = store1.Close(ctx, item.ItemID, "attention-board", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(db1.Close()).To(Succeed())

		// Restart: a fresh store instance over the same file, as the process does
		// after a restart.
		restartedAt := time.Now()
		db2, err := libboltkv.OpenFile(ctx, path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = db2.Close() })
		store2 := pkg.NewAttentionStore(
			db2,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)

		out := &bytes.Buffer{}
		runner := &fakeRunner{}
		code := run(ctx, options{
			Cmd:          "echo hi",
			Cwd:          dir,
			Wait:         0,
			Interval:     minInterval,
			SessionID:    "session-1",
			StateDir:     dir,
			Resume:       item.ItemID.String(),
			ExpectOption: "approve",
			Stdout:       out,
			Stderr:       &bytes.Buffer{},
			Store:        realStoreClient{store: store2},
			Runner:       runner,
			Clock:        realClock{},
		})

		Expect(code).To(Equal(exitOK))
		Expect(time.Since(restartedAt)).To(BeNumerically("<", 2*time.Minute))
		Expect(runner.calls).To(Equal([]string{"echo hi"}))
		Expect(out.String()).To(ContainSubstring("CARD: " + item.ItemID.String() + " (resumed)"))
		Expect(
			out.String(),
		).To(ContainSubstring("APPROVED: " + item.ItemID.String() + " -- approve"))
	})
})
