// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// approveRunCard builds a command-approval card the operator answered with an
// option label (or a kind).
func approveRunCard(cmd, cwd, label string) *pkg.Item {
	now := libtime.NewCurrentDateTime().Now()
	item := answeredCard(cmd, cwd, label)
	item.State = pkg.OpenState
	item.DedupKey = pkg.DedupKey(pkg.CommandApprovalDedupPrefix + "test-key")
	item.InterruptClass = pkg.ApproveInterruptClass
	item.AnsweredAt = &now
	return item
}

var _ = Describe("approve-run executor", func() {
	var (
		ctx   context.Context
		dir   string
		store *fakeStore
		run_  *fakeRunner
		clock *fakeClock
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		dir, err = os.MkdirTemp("", "approve-run-executor-test")
		Expect(err).NotTo(HaveOccurred())
		store = &fakeStore{}
		run_ = &fakeRunner{}
		clock = &fakeClock{now: time.Now()}
	})

	AfterEach(func() {
		_ = os.RemoveAll(dir)
	})

	newOptions := func() options {
		return options{
			Interval: minInterval,
			StateDir: dir,
			Stdout:   &bytes.Buffer{},
			Stderr:   &bytes.Buffer{},
			Store:    store,
			Runner:   run_,
			Clock:    clock,
		}
	}

	// outcomesOf returns the outcome of every attempt recorded so far.
	outcomesOf := func() []pkg.DeliveryOutcome {
		out := make([]pkg.DeliveryOutcome, 0, len(store.attempts))
		for _, a := range store.attempts {
			out = append(out, a.Outcome)
		}
		return out
	}

	It(
		"advances an answered card approved -> accepted -> executing -> completed, running the command once",
		func() {
			store.listFunc = func(context.Context) ([]pkg.Item, error) {
				return []pkg.Item{*approveRunCard("echo hi", dir, approveLabel)}, nil
			}
			opts := newOptions()

			executorPass(ctx, opts)
			Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.ApprovedOutcome}))
			Expect(run_.calls).To(BeEmpty())

			executorPass(ctx, opts)
			Expect(
				outcomesOf(),
			).To(Equal([]pkg.DeliveryOutcome{pkg.ApprovedOutcome, pkg.AcceptedOutcome}))
			Expect(run_.calls).To(BeEmpty())

			executorPass(ctx, opts)
			Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
				pkg.ApprovedOutcome, pkg.AcceptedOutcome, pkg.ExecutingOutcome, pkg.CompletedOutcome,
			}))
			Expect(run_.calls).To(Equal([]string{"echo hi"}))

			// consumed: a later pass reconciles against the consumed log and does not re-run.
			executorPass(ctx, opts)
			Expect(run_.calls).To(HaveLen(1))
			Expect(outcomesOf()).To(HaveLen(4))
		},
	)

	It("leaves a card alone while its helper is still waiting", func() {
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*approveRunCard("echo hi", dir, approveLabel)}, nil
		}
		opts := newOptions()
		key := stateKey("echo hi", dir)
		record := loadState(dir, key)
		record.HelperPID = os.Getpid()
		Expect(saveState(ctx, dir, key, record)).To(Succeed())

		executorPass(ctx, opts)
		Expect(store.attempts).To(BeEmpty())
		Expect(run_.calls).To(BeEmpty())
	})

	It("runs nothing for a declined, hidden or skipped card", func() {
		declined := approveRunCard("echo hi", dir, declineLabel)
		hidden := approveRunCard("echo hi", dir, "")
		hidden.Answer = &pkg.Answer{Kind: pkg.HiddenAnswerKind}
		skipped := approveRunCard("echo hi", dir, "")
		skipped.Answer = &pkg.Answer{Kind: pkg.SkipAnswerKind}
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*declined, *hidden, *skipped}, nil
		}

		executorPass(ctx, newOptions())
		Expect(run_.calls).To(BeEmpty())
		Expect(store.attempts).To(BeEmpty())
	})

	It("does not run a card answered after its expires_at and records the expiry reason", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		past := libtime.DateTime(card.AnsweredAt.Time().Add(-time.Hour))
		card.ExpiresAt = &past
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}

		executorPass(ctx, newOptions())
		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.ExpiredOutcome}))
		Expect(store.attempts[0].Reason).To(ContainSubstring("expires_at"))
	})

	It(
		"reconciles against the consumed log instead of re-running after an uncertain execution",
		func() {
			card := approveRunCard("echo hi", dir, approveLabel)
			store.listFunc = func(context.Context) ([]pkg.Item, error) {
				return []pkg.Item{*card}, nil
			}
			key := stateKey("echo hi", dir)
			// the command wrote its line and the executor stopped before completion
			// was recorded: the consumed record and evidence log are already written.
			markUsed(ctx, dir, key, card.ItemID.String(), string(card.Payload))
			Expect(filepath.Join(dir, "consumed", key+".jsonl")).To(BeAnExistingFile())

			executorPass(ctx, newOptions())
			Expect(run_.calls).To(BeEmpty())
			Expect(store.attempts).To(BeEmpty())
		},
	)

	It(
		"keeps the consumed record written before the run so a crash mid-run cannot double a side effect",
		func() {
			card := approveRunCard("echo hi", dir, approveLabel)
			store.listFunc = func(context.Context) ([]pkg.Item, error) {
				return []pkg.Item{*card}, nil
			}
			opts := newOptions()
			executorPass(ctx, opts) // approved
			executorPass(ctx, opts) // accepted
			run_.onRun = func() {
				key := stateKey("echo hi", dir)
				Expect(
					consumedForItem(dir, key, loadState(dir, key), card.ItemID.String()),
				).To(BeTrue())
			}
			executorPass(ctx, opts) // executing + run + completed
			Expect(run_.calls).To(HaveLen(1))
			key := stateKey("echo hi", dir)
			entries := loadConsumedEvidence(dir, key)
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].ItemID).To(Equal(card.ItemID.String()))
		},
	)

	It(
		"marks the helper pending when its wait ends unanswered, so the executor picks the card up",
		func() {
			store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
				return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				card := approveRunCard("echo hi", dir, "")
				card.AnsweredAt = nil
				card.Answer = nil
				return card, nil
			}
			opts := newOptions()
			opts.Cmd = "echo hi"
			opts.Cwd = dir
			opts.Wait = 0
			opts.SessionID = "session-1"

			rc := run(ctx, opts)
			Expect(rc).To(Equal(exitPending))
			record := loadState(dir, stateKey("echo hi", dir))
			Expect(record.PendingSince).NotTo(BeEmpty())
			Expect(record.HelperPID).To(BeZero())
		},
	)

	It("writes the executor's identity and the answer's timestamp on every attempt", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		opts := newOptions()
		executorPass(ctx, opts)
		Expect(store.attempts).To(HaveLen(1))
		Expect(store.attempts[0].Carrier).To(Equal(executorIdentity))
		Expect(store.attempts[0].ExecutedBy).To(Equal(executorIdentity))
		Expect(store.attempts[0].ExpectedAnsweredAt).NotTo(BeNil())
		Expect(
			strings.TrimSpace(store.attempts[0].TargetSession),
		).To(Equal(string(card.ProducerID)))
	})
})
