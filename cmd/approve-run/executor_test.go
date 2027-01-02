// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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
			card := approveRunCard("echo hi", dir, approveLabel)
			store.listFunc = func(context.Context) ([]pkg.Item, error) {
				return []pkg.Item{*card}, nil
			}
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return card, nil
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
		Expect(markHelperWaiting(ctx, opts, key, testItemID)).To(Succeed())
		defer markHelperDone(ctx, opts, key, testItemID, false)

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
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return card, nil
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
				// helper_pid is already on record before the card exists, so an
				// answer landing the instant the post is accepted cannot race it.
				Expect(loadState(dir, stateKey("echo hi", dir)).HelperPID).To(Equal(os.Getpid()))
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

	It("preserves the consumed record when it saves completed after the claim", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		opts := newOptions()
		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		executorPass(ctx, opts) // claim (executing + consumed) + run + completed

		key := stateKey("echo hi", dir)
		record := loadState(dir, key)
		Expect(record.ExecStates[card.ItemID.String()]).To(Equal(execStateCompleted))
		Expect(record.UsedAt).NotTo(BeEmpty(), "completed must not clobber the claim's used_at")
		Expect(record.Consumed).To(HaveLen(1),
			"completed must not clobber the claim's consumed entry")
		Expect(consumedForItem(dir, key, record, card.ItemID.String())).To(BeTrue())
	})

	It("picks up a card whose helper pid is dead", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		cmd := exec.Command("true")
		Expect(cmd.Start()).To(Succeed())
		deadPID := cmd.Process.Pid
		Expect(cmd.Wait()).To(Succeed())

		key := stateKey("echo hi", dir)
		record := loadState(dir, key)
		record.HelperPID = deadPID
		Expect(saveState(ctx, dir, key, record)).To(Succeed())

		executorPass(ctx, newOptions())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.ApprovedOutcome}))
	})

	It("treats a record stamped pending_since as no longer waiting on its helper pid", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		key := stateKey("echo hi", dir)
		record := loadState(dir, key)
		record.HelperPID = os.Getpid() // a live pid, reused after the helper exited PENDING
		record.PendingSince = "2026-12-20T22:00:00Z"
		Expect(saveState(ctx, dir, key, record)).To(Succeed())

		executorPass(ctx, newOptions())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.ApprovedOutcome}))
		Expect(store.attempts[0].Reason).To(ContainSubstring("2026-12-20T22:00:00Z"))
	})

	It("returns exitOK when the context is cancelled", func() {
		store.listFunc = func(context.Context) ([]pkg.Item, error) { return nil, nil }
		opts := newOptions()
		opts.Clock = realClock{}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		Expect(runExecutor(cancelled, opts, time.Hour)).To(Equal(exitOK))
	})

	It("refuses a card without attribution and records the refusal once", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		card.AnsweredClient = nil
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		opts := newOptions()
		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		executorPass(ctx, opts) // refused

		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
			pkg.ApprovedOutcome, pkg.AcceptedOutcome, pkg.FailedOutcome,
		}))
		Expect(store.attempts[2].Reason).To(ContainSubstring("refused"))
		Expect(loadState(dir, stateKey("echo hi", dir)).ExecStates[card.ItemID.String()]).
			To(Equal(execStateRefused))

		executorPass(ctx, opts)
		Expect(outcomesOf()).To(HaveLen(3), "a refused card is not retried every pass")
	})

	It("reconciles an interrupted execution that was already consumed without re-running", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		key := stateKey("echo hi", dir)
		itemID := card.ItemID.String()
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ExecStates = map[string]execState{itemID: execStateExecuting}
			record.ExecAnsweredAt = map[string]string{itemID: nowISO(card.AnsweredAt.Time())}
		})).To(Succeed())
		markUsed(ctx, dir, key, itemID, string(card.Payload))

		executorPass(ctx, newOptions())
		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.FailedOutcome}))
		Expect(store.attempts[0].Reason).To(ContainSubstring("interrupted"))
		Expect(store.attempts[0].Reason).To(ContainSubstring("not re-run"))
		Expect(loadState(dir, key).ExecStates[itemID]).To(Equal(execStateInterrupted))
	})

	It("reconciles a claim whose command never started to interrupted without running", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		key := stateKey("echo hi", dir)
		itemID := card.ItemID.String()
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ExecStates = map[string]execState{itemID: execStateExecuting}
			record.ExecAnsweredAt = map[string]string{itemID: nowISO(card.AnsweredAt.Time())}
			record.Consumed = []consumedRecord{{
				Payload: payloadFingerprint(string(card.Payload)),
				ItemID:  itemID,
			}}
		})).To(Succeed())

		executorPass(ctx, newOptions())
		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.FailedOutcome}))
		Expect(store.attempts[0].Reason).To(ContainSubstring("before the command started"))
		Expect(loadState(dir, key).ExecStates[itemID]).To(Equal(execStateInterrupted))
	})

	It("runs a card left in executing with no consumed record, since nothing started", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		key := stateKey("echo hi", dir)
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ExecStates = map[string]execState{card.ItemID.String(): execStateExecuting}
			record.ExecAnsweredAt = map[string]string{
				card.ItemID.String(): nowISO(card.AnsweredAt.Time()),
			}
		})).To(Succeed())

		executorPass(ctx, newOptions())
		Expect(run_.calls).To(Equal([]string{"echo hi"}))
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
			pkg.ExecutingOutcome, pkg.CompletedOutcome,
		}))
	})

	It("claims a card atomically: executing and consumed are written together", func() {
		key := stateKey("echo hi", dir)
		itemID := testItemID
		payload := renderPayload("echo hi", dir, "")
		claimed, entry, err := claimForExecution(
			ctx,
			newOptions(),
			key,
			itemID,
			payload,
			"2026-12-21T05:00:00Z",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(claimed).To(BeTrue())
		Expect(entry.ItemID).To(Equal(itemID))
		record := loadState(dir, key)
		Expect(record.ExecStates[itemID]).To(Equal(execStateExecuting))
		Expect(record.UsedAt).NotTo(BeEmpty())
		Expect(consumedForItem(dir, key, record, itemID)).To(BeTrue())

		// a second claim on the same card loses: it is already consumed
		claimed, _, err = claimForExecution(
			ctx,
			newOptions(),
			key,
			itemID,
			payload,
			"2026-12-21T05:00:00Z",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(claimed).To(BeFalse())
	})

	It("does not claim a card while a live helper is waiting", func() {
		key := stateKey("echo hi", dir)
		opts := newOptions()
		Expect(markHelperWaiting(ctx, opts, key, testItemID)).To(Succeed())
		defer markHelperDone(ctx, opts, key, testItemID, false)

		claimed, _, err := claimForExecution(
			ctx, opts, key, testItemID, renderPayload("echo hi", dir, ""), "2026-12-21T05:00:00Z",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(claimed).To(BeFalse())
		Expect(loadState(dir, key).ExecStates).To(BeEmpty())
	})

	It("writes nothing to the board when it loses the claim to a waiting helper", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		key := stateKey("echo hi", dir)
		itemID := card.ItemID.String()
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ExecStates = map[string]execState{itemID: execStateAccepted}
		})).To(Succeed())
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		opts := newOptions()
		Expect(markHelperWaiting(ctx, opts, key, itemID)).To(Succeed())
		defer markHelperDone(ctx, opts, key, itemID, false)

		executorExecute(ctx, opts, card, itemID, approveLabel, key)
		Expect(store.attempts).To(BeEmpty(),
			"a losing executor must not overwrite the board with a non-terminal outcome")
		Expect(run_.calls).To(BeEmpty())
	})

	It("executes two answered cards for the same command, each exactly once", func() {
		cardA := approveRunCard("echo hi", dir, approveLabel)
		cardB := approveRunCard("echo hi", dir, approveLabel)
		cardB.ItemID = pkg.ItemID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*cardA, *cardB}, nil
		}
		store.getFunc = func(_ context.Context, id pkg.ItemID) (*pkg.Item, error) {
			if id == cardA.ItemID {
				return cardA, nil
			}
			return cardB, nil
		}
		opts := newOptions()
		executorPass(ctx, opts)
		executorPass(ctx, opts)
		executorPass(ctx, opts)
		executorPass(ctx, opts)

		Expect(run_.calls).To(Equal([]string{"echo hi", "echo hi"}))
		key := stateKey("echo hi", dir)
		record := loadState(dir, key)
		Expect(record.ExecStates[cardA.ItemID.String()]).To(Equal(execStateCompleted))
		Expect(record.ExecStates[cardB.ItemID.String()]).To(Equal(execStateCompleted))
		Expect(consumedForItem(dir, key, record, cardA.ItemID.String())).To(BeTrue())
		Expect(consumedForItem(dir, key, record, cardB.ItemID.String())).To(BeTrue())
	})

	It("does not run a card whose answer was reopened since the list snapshot", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		reopened := *card
		reopened.AnsweredAt = nil
		reopened.Answer = nil
		reopened.State = pkg.OpenState
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return &reopened, nil
		}
		opts := newOptions()
		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		executorPass(ctx, opts) // re-read sees the reopened card

		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
			pkg.ApprovedOutcome, pkg.AcceptedOutcome,
		}))
		Expect(
			consumedForItem(
				dir,
				stateKey("echo hi", dir),
				loadState(dir, stateKey("echo hi", dir)),
				card.ItemID.String(),
			),
		).
			To(BeFalse())
	})

	It("does not run a card whose answer was superseded since the list snapshot", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		reanswered := *card
		later := libtime.DateTime(card.AnsweredAt.Time().Add(time.Minute))
		reanswered.AnsweredAt = &later
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return &reanswered, nil
		}
		opts := newOptions()
		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		executorPass(ctx, opts) // re-read sees the new answered_at

		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
			pkg.ApprovedOutcome, pkg.AcceptedOutcome,
		}))
	})

	It("fails closed when the executing receipt cannot be recorded", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		opts := newOptions()
		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		store.recordErr = errors.New("answer superseded")
		executorPass(ctx, opts) // executing receipt refused: nothing may run

		Expect(run_.calls).To(BeEmpty())
		key := stateKey("echo hi", dir)
		record := loadState(dir, key)
		Expect(consumedForItem(dir, key, record, card.ItemID.String())).To(BeFalse(),
			"a refused receipt must release the claim")
		Expect(record.ExecStates[card.ItemID.String()]).To(BeEmpty())
		Expect(record.UsedAt).To(BeEmpty())

		// once the store accepts the receipt, the card advances again and runs.
		store.recordErr = nil
		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		executorPass(ctx, opts) // executing + run + completed
		Expect(run_.calls).To(Equal([]string{"echo hi"}))
	})

	It("refuses a card whose command prints Secret/ConfigMap values", func() {
		card := approveRunCard("kubectl get secret foo -o yaml", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		opts := newOptions()
		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		executorPass(ctx, opts) // refused

		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
			pkg.ApprovedOutcome, pkg.AcceptedOutcome, pkg.FailedOutcome,
		}))
		Expect(
			loadState(dir, stateKey("kubectl get secret foo -o yaml", dir)).
				ExecStates[card.ItemID.String()],
		).To(Equal(execStateRefused))
	})

	It(
		"records pending_since on a -resume of a cited card with no state record and releases the helper lock",
		func() {
			card := approveRunCard("echo hi", dir, "")
			card.AnsweredAt = nil
			card.Answer = nil
			card.State = pkg.OpenState
			store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
				return card, nil
			}
			opts := newOptions()
			opts.Resume = card.ItemID.String()
			opts.Wait = 0
			opts.SessionID = "session-1"

			Expect(runResume(ctx, opts, 0, minInterval)).To(Equal(exitPending))
			key := stateKey("echo hi", dir)
			record := loadState(dir, key)
			Expect(record.ItemID).To(Equal(card.ItemID.String()))
			Expect(record.HelperPID).To(BeZero())
			Expect(record.PendingSince).NotTo(BeEmpty())
			Expect(helperLockHeld(dir, key)).To(BeFalse(),
				"the helper lock must be released when the wait ends")
		},
	)

	It("refuses to run a card another consumer already consumed", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		key := stateKey("echo hi", dir)
		usedAt := "2026-12-21T04:00:00Z"
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ItemID = card.ItemID.String()
			record.UsedAt = usedAt
			record.Consumed = []consumedRecord{{
				Payload: payloadFingerprint(string(card.Payload)),
				ItemID:  card.ItemID.String(),
				UsedAt:  usedAt,
			}}
		})).To(Succeed())
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		opts := newOptions()
		opts.Resume = card.ItemID.String()
		opts.ExpectOption = approveLabel
		opts.Wait = 0
		opts.SessionID = "session-1"

		Expect(run(ctx, opts)).To(Equal(exitRefused))
		Expect(run_.calls).To(BeEmpty())
	})

	It("retries a parked board outcome bound to the answer it was parked for", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		key := stateKey("echo hi", dir)
		itemID := card.ItemID.String()
		parkedAt := libtime.DateTime(card.AnsweredAt.Time().Add(-time.Minute))
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ExecStates = map[string]execState{itemID: execStateCompleted}
			record.PendingRecord = map[string]pendingRecord{itemID: {
				Outcome:            pkg.CompletedOutcome,
				Reason:             "exit code 0",
				ExpectedAnsweredAt: &parkedAt,
			}}
		})).To(Succeed())

		executorPass(ctx, newOptions())
		Expect(store.attempts).To(HaveLen(1))
		Expect(store.attempts[0].ExpectedAnsweredAt).NotTo(BeNil())
		Expect(store.attempts[0].ExpectedAnsweredAt.Time().Equal(parkedAt.Time())).To(BeTrue(),
			"the retry must bind to the answer the outcome was parked for, not the current one")
		Expect(loadState(dir, key).PendingRecord).To(BeEmpty())
	})

	It("does not stamp pending_since when the approved command exits with code 4", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		run_.rc = exitPending
		opts := newOptions()
		opts.Cmd = "echo hi"
		opts.Cwd = dir
		opts.Wait = 0
		opts.SessionID = "session-1"

		Expect(run(ctx, opts)).To(Equal(exitPending))
		Expect(loadState(dir, stateKey("echo hi", dir)).PendingSince).To(BeEmpty(),
			"a command exiting 4 is not the helper's PENDING")
	})

	It("records a terminal failure for an approved card with no readable command", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		card.Payload = "no fenced block here"
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		opts := newOptions()
		executorPass(ctx, opts)
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.FailedOutcome}))
		Expect(store.attempts[0].Reason).To(ContainSubstring("no readable command"))

		// once the executor's terminal outcome is on the board it is not re-recorded.
		store.deliveryFunc = func(context.Context, pkg.ItemID) (*pkg.DeliveryReport, error) {
			return &pkg.DeliveryReport{
				Carrier: executorIdentity,
				Outcome: pkg.FailedOutcome,
				Status:  pkg.FailedStatus,
			}, nil
		}
		executorPass(ctx, opts)
		Expect(outcomesOf()).To(HaveLen(1))
	})

	It("treats an answer at exactly expires_at as expired, matching the store", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		at := libtime.DateTime(card.AnsweredAt.Time())
		card.ExpiresAt = &at
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		executorPass(ctx, newOptions())
		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.ExpiredOutcome}))
	})

	It("starts a fresh lifecycle when a card is re-answered", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		key := stateKey("echo hi", dir)
		itemID := card.ItemID.String()
		old := libtime.DateTime(card.AnsweredAt.Time().Add(-time.Hour))
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ExecStates = map[string]execState{itemID: execStateRefused}
			record.ExecAnsweredAt = map[string]string{itemID: nowISO(old.Time())}
		})).To(Succeed())
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		executorPass(ctx, newOptions())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.ApprovedOutcome}),
			"the new answer starts a fresh lifecycle")
	})

	It("adopts an already-terminal executor outcome instead of recording interrupted", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.deliveryFunc = func(context.Context, pkg.ItemID) (*pkg.DeliveryReport, error) {
			return &pkg.DeliveryReport{
				Carrier: executorIdentity,
				Outcome: pkg.CompletedOutcome,
				Status:  pkg.CompletedStatus,
			}, nil
		}
		key := stateKey("echo hi", dir)
		itemID := card.ItemID.String()
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ExecStates = map[string]execState{itemID: execStateExecuting}
			record.ExecAnsweredAt = map[string]string{itemID: nowISO(card.AnsweredAt.Time())}
		})).To(Succeed())
		markUsed(ctx, dir, key, itemID, string(card.Payload))

		executorPass(ctx, newOptions())
		Expect(store.attempts).To(BeEmpty(),
			"a completed board outcome must not be overwritten with failed")
		Expect(loadState(dir, key).ExecStates[itemID]).To(Equal(execStateCompleted))
	})

	It("refuses to post when another helper holds the key's helper lock", func() {
		key := stateKey("echo hi", dir)
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		f, err := os.OpenFile(helperLockPath(dir, key), os.O_CREATE|os.O_RDWR, 0o600)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = f.Close() }()
		Expect(syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)).To(Succeed())
		defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()

		opts := newOptions()
		opts.Cmd = "echo hi"
		opts.Cwd = dir
		opts.Wait = 0
		opts.SessionID = "session-1"
		Expect(run(ctx, opts)).To(Equal(exitRefused))
		Expect(store.posts).To(BeEmpty())
		Expect(run_.calls).To(BeEmpty())
	})

	It("keeps the completed state when the completed board record fails", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return card, nil
		}
		opts := newOptions()
		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		run_.onRun = func() { store.recordErr = errors.New("store down") }
		executorPass(ctx, opts) // claim + executing + run + completed record fails

		Expect(run_.calls).To(Equal([]string{"echo hi"}))
		key := stateKey("echo hi", dir)
		Expect(loadState(dir, key).ExecStates[card.ItemID.String()]).To(Equal(execStateCompleted))

		store.recordErr = nil
		executorPass(ctx, opts)
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
			pkg.ApprovedOutcome, pkg.AcceptedOutcome, pkg.ExecutingOutcome, pkg.CompletedOutcome,
		}), "the refused completed record is retried; a completed command is not reconciled to interrupted")
		Expect(loadState(dir, key).PendingRecord).To(BeEmpty())
	})

	It("does not reconcile a card whose run lock is still held by a running executor", func() {
		card := approveRunCard("echo hi", dir, approveLabel)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		key := stateKey("echo hi", dir)
		itemID := card.ItemID.String()
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.ExecStates = map[string]execState{itemID: execStateExecuting}
			record.ExecAnsweredAt = map[string]string{itemID: nowISO(card.AnsweredAt.Time())}
		})).To(Succeed())
		markUsed(ctx, dir, key, itemID, string(card.Payload))
		opts := newOptions()
		Expect(acquireExecRunLock(ctx, dir, key, itemID)).To(Succeed())

		executorPass(ctx, opts)
		Expect(outcomesOf()).To(BeEmpty(),
			"a running executor's claim must not be reconciled to interrupted")

		releaseExecRunLock(dir, key, itemID)
		executorPass(ctx, opts)
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{pkg.FailedOutcome}))
		Expect(loadState(dir, key).ExecStates[itemID]).To(Equal(execStateInterrupted))
	})

	It("releaseClaim clears used_at even when another card's consumed entry remains", func() {
		key := stateKey("echo hi", dir)
		Expect(updateState(ctx, dir, key, func(record *state) {
			record.Consumed = []consumedRecord{{
				Payload: "p1",
				ItemID:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				UsedAt:  "2026-12-21T03:00:00Z",
			}}
		})).To(Succeed())
		opts := newOptions()
		claimed, entry, err := claimForExecution(
			ctx, opts, key, testItemID, renderPayload("echo hi", dir, ""), "2026-12-21T05:00:00Z",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(claimed).To(BeTrue())

		releaseClaim(ctx, opts, key, testItemID, entry.UsedAt)
		record := loadState(dir, key)
		Expect(record.UsedAt).To(BeEmpty())
		Expect(record.Consumed).To(HaveLen(1))
		Expect(record.Consumed[0].ItemID).To(Equal("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	})
})
