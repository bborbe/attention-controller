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
const executorIdentity = pkg.CommandApprovalExecutorCarrier

// execState is the executor's lifecycle state for one card, kept per item id in
// the key's state record (state.ExecStates).
type execState string

// executor states kept in the key's state record (state.ExecStates).
const (
	execStateApproved  execState = "approved"
	execStateAccepted  execState = "accepted"
	execStateExecuting execState = "executing"
	execStateExpired   execState = "expired"
	execStateRefused   execState = "refused"
	execStateCompleted execState = "completed"
	// execStateInterrupted is a card claimed (consumed written) whose command's
	// completion was never recorded — the process died between the claim and the
	// exit record. Whether the command ran is unknown, so it is not re-run and
	// the board records `failed`, never `completed`.
	execStateInterrupted execState = "interrupted"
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
		if ctx.Err() != nil {
			return
		}
		executorAdvance(ctx, opts, &items[i])
	}
}

// isApproveRunCard reports whether the item is a command-approval card the
// helper posted.
func isApproveRunCard(item *pkg.Item) bool {
	return strings.HasPrefix(string(item.DedupKey), pkg.CommandApprovalDedupPrefix) &&
		item.InterruptClass == pkg.ApproveInterruptClass
}

// helperWaiting reports whether a live helper is still inside its wait on the
// card. A helper that exited PENDING cleared helper_pid and stamped
// pending_since, so a record carrying pending_since is never treated as waiting
// even if an unrelated process later reused the pid.
func helperWaiting(record state) bool {
	return record.HelperPID > 0 &&
		record.PendingSince == "" &&
		processAlive(record.HelperPID)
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
		// declined / hidden / skipped: nothing runs.
		return
	}
	parsed, ok := parsePayload(string(item.Payload))
	if !ok || parsed.Cmd == "" || parsed.Cwd == "" {
		return
	}
	itemID := item.ItemID.String()
	key := stateKey(parsed.Cmd, parsed.Cwd)
	record := loadState(opts.StateDir, key)
	exec := record.ExecStates[itemID]
	if consumedForItem(opts.StateDir, key, record, itemID) {
		// already run: the consumed record + evidence log are the idempotency
		// proof a retry reconciles against — never re-run. A card left in
		// `executing` is a process that died after the claim and before the exit
		// record: whether the command ran is unknown, so it reconciles to
		// `interrupted` (board `failed`), never `completed`.
		if exec == execStateExecuting {
			executorSetState(
				ctx,
				opts,
				item,
				itemID,
				key,
				execStateInterrupted,
				pkg.FailedOutcome,
				"interrupted after the command was claimed; whether it ran is unknown, so it was not re-run",
			)
		}
		return
	}
	if helperWaiting(record) {
		// the helper is still waiting and will run the command itself.
		return
	}
	if answerExpired(item) {
		if exec != execStateExpired {
			executorSetState(ctx, opts, item, itemID, key, execStateExpired,
				pkg.ExpiredOutcome, "answer arrived after the card's expires_at; nothing ran")
		}
		return
	}
	switch exec {
	case "":
		reason := "operator answered run it; queued for the approve-run executor"
		if record.PendingSince != "" {
			reason = "operator answered run it after the helper's wait ended at " +
				record.PendingSince + "; queued for the approve-run executor"
		}
		executorSetState(ctx, opts, item, itemID, key, execStateApproved,
			pkg.ApprovedOutcome, reason)
	case execStateApproved:
		executorSetState(ctx, opts, item, itemID, key, execStateAccepted,
			pkg.AcceptedOutcome, "accepted by the approve-run executor")
	case execStateAccepted, execStateExecuting:
		// claimForExecution writes `executing` only together with the consumed
		// record, so `executing` here means the record was written another way;
		// nothing was consumed, so the command has not started and runs now.
		executorExecute(ctx, opts, item, itemID, text, key)
	}
}

// executorSetState records one lifecycle state on the card's board record and
// saves it in the key's state record.
//
// ⚠️ It load-modify-saves the record under the key's lock instead of writing a
// snapshot taken earlier in the pass: markUsed (and the helper) write UsedAt /
// Consumed / HelperPID into the same file, and saving a stale snapshot would
// erase them — losing the consumed proof would let an already-run card run
// again.
func executorSetState(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID, key string,
	next execState,
	outcome pkg.DeliveryOutcome,
	reason string,
) {
	if err := executorRecord(ctx, opts, item, outcome, reason); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: record %s for %s: %v\n", outcome, itemID, err)
		return
	}
	if err := updateState(ctx, opts.StateDir, key, func(record *state) {
		if record.ExecStates == nil {
			record.ExecStates = map[string]execState{}
		}
		record.ExecStates[itemID] = next
	}); err != nil {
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

// claimForExecution atomically claims the card for execution and writes the
// consumed record in ONE critical section under the key's lock: it re-checks
// that the card is not already consumed and that no live helper is waiting,
// then sets `executing`, `used_at` and the consumed entry together. The
// evidence log is appended after the lock is released.
//
// ⚠️ The check and the write must be one locked step. Checking consumed in one
// lock and writing it in another leaves a window where the helper (or a second
// executor process) can consume the same card between them, and both would run
// the command. It also means a crash can never leave `executing` recorded
// without the consumed record that reconciles it.
//
// Reports whether this process now owns the run.
func claimForExecution(
	ctx context.Context,
	opts options,
	key, itemID, payload string,
) (bool, error) {
	var (
		claimed bool
		entry   consumedRecord
	)
	err := updateState(ctx, opts.StateDir, key, func(record *state) {
		if consumedForItem(opts.StateDir, key, *record, itemID) {
			return
		}
		if helperWaiting(*record) {
			return
		}
		usedAt := nowISO(opts.Clock.Now())
		record.ItemID = itemID
		record.UsedAt = usedAt
		if record.ExecStates == nil {
			record.ExecStates = map[string]execState{}
		}
		record.ExecStates[itemID] = execStateExecuting
		if payload != "" {
			entry = consumedRecord{
				Payload: payloadFingerprint(payload),
				ItemID:  itemID,
				UsedAt:  usedAt,
			}
			record.Consumed = appendConsumed(record.Consumed, entry)
		}
		claimed = true
	})
	if err != nil {
		return false, err
	}
	if claimed && payload != "" {
		// ⚠️ The evidence log is written OUTSIDE the record file on purpose, so a
		// later clear of <key>.json cannot erase the proof that this payload ran.
		if err := appendConsumedEvidence(ctx, opts.StateDir, key, entry); err != nil {
			fmt.Fprintf(
				opts.Stderr,
				"WARNING: record consumed evidence for %s failed: %v\n",
				itemID,
				err,
			)
		}
	}
	return claimed, nil
}

// executorExecute re-reads the card, validates it, claims it atomically
// (setting `executing` and the consumed record together BEFORE the command
// runs), runs it, and records `completed` with the exit code. A crash after the
// claim but before `completed` leaves the consumed record in place, so the next
// pass reconciles it to `interrupted` instead of re-running.
func executorExecute(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID, text, key string,
) {
	// ⚠️ Re-read the card before running: the list snapshot may be stale. A card
	// reopened since (its answer cleared), or answered again with a different
	// option or at a different time, must not run on the old answer.
	current, err := opts.Store.Get(ctx, item.ItemID)
	if err != nil {
		return
	}
	if current.AnsweredAt == nil || item.AnsweredAt == nil ||
		!current.AnsweredAt.Time().Equal(item.AnsweredAt.Time()) {
		return
	}
	if outcome, _ := verdict(current); outcome != "approved" {
		return
	}
	item = current
	parsed, _, ok := approveChecks(opts, item, itemID, "", false, executorIdentity)
	if !ok {
		executorSetState(ctx, opts, item, itemID, key, execStateRefused,
			pkg.FailedOutcome, "approve-run checks refused the card; nothing ran")
		return
	}
	// ⚠️ Record `executing` BEFORE the claim and FAIL CLOSED on any error: the
	// store refuses the write with a superseded-answer error when the card was
	// reopened or re-answered since the read, and running anyway would defeat
	// that guard. Nothing is claimed or consumed when this write fails.
	if err := executorRecord(ctx, opts, item, pkg.ExecutingOutcome, "command executing"); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: record executing for %s: %v\n", itemID, err)
		return
	}
	claimed, err := claimForExecution(ctx, opts, key, itemID, string(item.Payload))
	if err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: claim %s: %v\n", itemID, err)
		return
	}
	if !claimed {
		// consumed by another path, or a helper is still waiting: do not run.
		return
	}
	fmt.Fprintf(opts.Stdout, "APPROVED: %s -- %s\n", itemID, text)
	runRC, runErr := opts.Runner.Run(ctx, parsed.Cmd, parsed.Cwd)
	if runErr != nil {
		fmt.Fprintf(opts.Stdout, "FAILED: %v\n", runErr)
		executorSetState(ctx, opts, item, itemID, key, execStateCompleted,
			pkg.FailedOutcome, "executor could not start the command: "+runErr.Error())
		return
	}
	fmt.Fprintf(opts.Stdout, "EXIT: %d\n", runRC)
	executorSetState(ctx, opts, item, itemID, key, execStateCompleted,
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
//
// ⚠️ Signal(0) cannot tell a live helper from a zombie or a reused pid; a
// zombie is reaped by its parent, and the pending_since stamp in
// helperWaiting covers the reuse-after-PENDING case.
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
	err := updateState(ctx, opts.StateDir, key, func(record *state) {
		if itemID != "" {
			record.ItemID = itemID
		}
		record.HelperPID = os.Getpid()
		record.PendingSince = ""
	})
	if err != nil {
		fmt.Fprintf(opts.Stderr, "WARNING: record waiting helper for %s failed: %v\n", itemID, err)
	}
}

// markHelperDone clears the waiting pid when the wait ends; a wait that ended
// PENDING stamps pending_since, which is what lets the executor pick the card
// up when the operator answers after the wait elapsed.
func markHelperDone(ctx context.Context, opts options, key, itemID string, pending bool) {
	err := updateState(ctx, opts.StateDir, key, func(record *state) {
		record.HelperPID = 0
		if pending {
			record.PendingSince = nowISO(opts.Clock.Now())
		}
	})
	if err != nil {
		fmt.Fprintf(opts.Stderr, "WARNING: record helper done for %s failed: %v\n", itemID, err)
	}
}
