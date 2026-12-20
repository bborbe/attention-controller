// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/bborbe/attention-controller/pkg"
)

// executorIdentity names the resident executor in the delivery trail of a card
// it ran after the helper's wait elapsed.
const executorIdentity = "approve-run:executor"

// executor states kept in the key's state record (state.ExecState).
const (
	execStateApproved  = "approved"
	execStateAccepted  = "accepted"
	execStateExecuting = "executing"
	execStateExpired   = "expired"
	execStateCompleted = "completed"
)

// runExecutor is the resident executor: every interval it scans the store for
// an approve-run card the operator answered after the helper's wait elapsed and
// advances it one state, so each of approved, accepted, executing and completed
// is visible on the card's board record.
func runExecutor(ctx context.Context, opts options, interval time.Duration) int {
	if interval < minInterval {
		interval = minInterval
	}
	for {
		executorPass(ctx, opts)
		select {
		case <-opts.Clock.Timer(interval):
		case <-ctx.Done():
			return exitOK
		}
	}
}

// executorPass scans the store once and advances every eligible card one state.
func executorPass(ctx context.Context, opts options) {
	items, err := opts.Store.List(ctx)
	if err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: attention store unreachable (%v)\n", err)
		return
	}
	for i := range items {
		executorAdvance(ctx, opts, &items[i])
	}
}

// isApproveRunCard reports whether the item is a command-approval card the
// helper posted.
func isApproveRunCard(item *pkg.Item) bool {
	return strings.HasPrefix(string(item.DedupKey), pkg.CommandApprovalDedupPrefix) &&
		item.InterruptClass == pkg.ApproveInterruptClass
}

// executorAdvance advances one card by at most one state. It never runs a card
// the operator did not answer `run it`, a card already consumed, a card whose
// helper is still waiting, or a card answered after its expires_at.
func executorAdvance(ctx context.Context, opts options, item *pkg.Item) {
	if !isApproveRunCard(item) || item.AnsweredAt == nil {
		return
	}
	outcome, text := verdict(item)
	if outcome != "approved" {
		// declined / hidden / skipped: nothing runs (SC5).
		return
	}
	parsed, ok := parsePayload(string(item.Payload))
	if !ok || parsed.Cmd == "" || parsed.Cwd == "" {
		return
	}
	itemID := item.ItemID.String()
	key := stateKey(parsed.Cmd, parsed.Cwd)
	record := loadState(opts.StateDir, key)
	if consumedForItem(opts.StateDir, key, record, itemID) {
		// already run: the consumed record + evidence log are the idempotency
		// proof a retry reconciles against — never re-run (SC4).
		return
	}
	if record.HelperPID > 0 && processAlive(record.HelperPID) {
		// the helper is still waiting and will run the command itself.
		return
	}
	if record.ExecItemID != itemID {
		record.ExecItemID = itemID
		record.ExecState = ""
	}
	if answerExpired(item) {
		if record.ExecState != execStateExpired {
			executorSetState(ctx, opts, item, itemID, key, &record, execStateExpired,
				pkg.ExpiredOutcome, "answer arrived after the card's expires_at; nothing ran")
		}
		return
	}
	switch record.ExecState {
	case "":
		executorSetState(ctx, opts, item, itemID, key, &record, execStateApproved,
			pkg.ApprovedOutcome, "operator answered run it; queued for the approve-run executor")
	case execStateApproved:
		executorSetState(ctx, opts, item, itemID, key, &record, execStateAccepted,
			pkg.AcceptedOutcome, "accepted by the approve-run executor")
	case execStateAccepted:
		executorExecute(ctx, opts, item, itemID, text, key, &record)
	}
}

// executorSetState records one lifecycle state on the card's board record and
// saves it in the key's state record.
func executorSetState(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID, key string,
	record *state,
	next string,
	outcome pkg.DeliveryOutcome,
	reason string,
) {
	if err := executorRecord(ctx, opts, item, outcome, reason); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: record %s for %s: %v\n", outcome, itemID, err)
		return
	}
	record.ExecItemID = itemID
	record.ExecState = next
	if err := saveState(ctx, opts.StateDir, key, *record); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: save state for %s: %v\n", itemID, err)
	}
}

// executorRecord writes one executor outcome on the card's board record, bound
// to the answer the executor read.
func executorRecord(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	outcome pkg.DeliveryOutcome,
	reason string,
) error {
	target := strings.TrimSpace(item.ProducerID.String())
	return opts.Store.RecordAttempt(
		ctx,
		item.ItemID,
		executorIdentity,
		outcome,
		reason,
		target,
		executorIdentity,
		item.AnsweredAt,
	)
}

// executorExecute validates the approved card, records `executing`, writes the
// consumed record BEFORE the command runs, runs it, and records `completed`
// with the exit code. A crash after markUsed but before `completed` leaves the
// consumed record in place, so the next pass reconciles instead of re-running.
func executorExecute(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID, text, key string,
	record *state,
) {
	parsed, rc, ok := approveChecks(opts, item, itemID, "", false, executorIdentity)
	if !ok {
		_ = rc
		return
	}
	if err := executorRecord(ctx, opts, item, pkg.ExecutingOutcome, "command executing"); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: record executing for %s: %v\n", itemID, err)
		return
	}
	record.ExecItemID = itemID
	record.ExecState = execStateExecuting
	if err := saveState(ctx, opts.StateDir, key, *record); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: save state for %s: %v\n", itemID, err)
	}
	markUsed(ctx, opts.StateDir, key, itemID, string(item.Payload))
	fmt.Fprintf(opts.Stdout, "APPROVED: %s -- %s\n", itemID, text)
	runRC, runErr := opts.Runner.Run(ctx, parsed.Cmd, parsed.Cwd)
	if runErr != nil {
		fmt.Fprintf(opts.Stdout, "FAILED: %v\n", runErr)
		executorSetState(ctx, opts, item, itemID, key, record, execStateCompleted,
			pkg.FailedOutcome, "executor could not start the command: "+runErr.Error())
		return
	}
	fmt.Fprintf(opts.Stdout, "EXIT: %d\n", runRC)
	executorSetState(ctx, opts, item, itemID, key, record, execStateCompleted,
		pkg.CompletedOutcome, fmt.Sprintf("exit code %d", runRC))
}

// consumedForItem reports whether the card is already recorded as consumed for
// this key — in the in-record list or in the evidence log that survives a
// cleared record.
func consumedForItem(dir, key string, record state, itemID string) bool {
	for _, done := range record.Consumed {
		if done.ItemID == itemID {
			return true
		}
	}
	for _, entry := range loadConsumedEvidence(dir, key) {
		if entry.ItemID == itemID {
			return true
		}
	}
	return false
}

// answerExpired reports whether the operator answered after the card's
// expires_at.
func answerExpired(item *pkg.Item) bool {
	if item.ExpiresAt == nil || item.AnsweredAt == nil {
		return false
	}
	return item.AnsweredAt.Time().After(item.ExpiresAt.Time())
}

// processAlive reports whether pid names a live process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// markHelperWaiting records that this process is the helper waiting on the card,
// so the executor leaves the card to the helper while the helper is alive.
func markHelperWaiting(ctx context.Context, opts options, key, itemID string) {
	record := loadState(opts.StateDir, key)
	record.ItemID = itemID
	record.HelperPID = os.Getpid()
	record.PendingSince = ""
	if err := saveState(ctx, opts.StateDir, key, record); err != nil {
		fmt.Fprintf(opts.Stderr, "WARNING: record waiting helper for %s failed: %v\n", itemID, err)
	}
}

// markHelperDone clears the waiting pid when the wait ends; a wait that ended
// PENDING stamps pending_since, which is what lets the executor pick the card
// up when the operator answers after the wait elapsed.
func markHelperDone(ctx context.Context, opts options, key, itemID string, pending bool) {
	record := loadState(opts.StateDir, key)
	record.HelperPID = 0
	if pending {
		record.PendingSince = nowISO(time.Now())
	}
	if err := saveState(ctx, opts.StateDir, key, record); err != nil {
		fmt.Fprintf(opts.Stderr, "WARNING: record helper done for %s failed: %v\n", itemID, err)
	}
}
