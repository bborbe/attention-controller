// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	// exit record. It is not re-run and the board records `failed`, never
	// `completed`.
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

// helperLockPath is the lock file a waiting helper holds an exclusive flock on
// for the life of its wait. The kernel releases the lock when the helper exits,
// including on a crash, so a stale helper_pid later reused by another process
// cannot make the executor wait forever.
func helperLockPath(dir, key string) string {
	return filepath.Join(dir, key+".helper.lock")
}

// helperLocks holds this process's open helper-lock files by key.
var helperLocks = struct {
	mu    sync.Mutex
	byKey map[string]*os.File
}{byKey: map[string]*os.File{}}

// acquireHelperLock takes the key's exclusive helper lock for this process and
// keeps the file open until releaseHelperLock.
func acquireHelperLock(dir, key string) error {
	helperLocks.mu.Lock()
	defer helperLocks.mu.Unlock()
	if _, ok := helperLocks.byKey[key]; ok {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(helperLockPath(dir, key), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return err
	}
	helperLocks.byKey[key] = f
	return nil
}

// releaseHelperLock drops this process's helper lock for the key.
func releaseHelperLock(key string) {
	helperLocks.mu.Lock()
	defer helperLocks.mu.Unlock()
	f, ok := helperLocks.byKey[key]
	if !ok {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
	delete(helperLocks.byKey, key)
}

// helperLockHeld reports whether a live helper holds the key's helper lock.
func helperLockHeld(dir, key string) bool {
	f, err := os.OpenFile(helperLockPath(dir, key), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// helperWaiting reports whether a live helper is still inside its wait on the
// card: it holds the key's helper lock for the life of the wait, so the lock —
// not the recorded pid — is the liveness proof.
func helperWaiting(dir, key string) bool {
	return helperLockHeld(dir, key)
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
		// record: reconcile it to `interrupted` (board `failed`), never
		// `completed`.
		if exec == execStateExecuting {
			reason := "interrupted after the command started; whether it ran is unknown, so it was not re-run"
			if !hasConsumedEvidence(opts.StateDir, key, itemID) {
				reason = "interrupted before the command started; nothing ran"
			}
			executorSetState(
				ctx, opts, item, itemID, key, execStateInterrupted, pkg.FailedOutcome, reason,
			)
		}
		return
	}
	if helperWaiting(opts.StateDir, key) {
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
		// ⚠️ The local lifecycle state is saved even when the board record fails:
		// leaving a completed card in `executing` would make the next pass
		// reconcile it to `interrupted` and misreport a command that ran.
		fmt.Fprintf(opts.Stderr, "FAILED: record %s for %s: %v\n", outcome, itemID, err)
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

// claimForExecution atomically claims the card for execution and records the
// consumed entry in ONE critical section under the key's lock: it re-checks that
// the card is not already consumed and that no live helper holds the key's
// helper lock, then sets `executing`, `used_at` and the consumed entry together.
// The evidence log is NOT appended here: the caller appends it only after the
// executing receipt is accepted, so a refused receipt can release the claim
// cleanly.
//
// ⚠️ The check and the write must be one locked step. Checking consumed in one
// lock and writing it in another leaves a window where the helper (or a second
// executor process) can consume the same card between them, and both would run
// the command.
//
// Reports whether this process now owns the run, and the consumed entry written.
func claimForExecution(
	ctx context.Context,
	opts options,
	key, itemID, payload string,
) (bool, consumedRecord, error) {
	var (
		claimed bool
		entry   consumedRecord
	)
	err := updateState(ctx, opts.StateDir, key, func(record *state) {
		if consumedForItem(opts.StateDir, key, *record, itemID) {
			return
		}
		if helperWaiting(opts.StateDir, key) {
			return
		}
		usedAt := nowISO(opts.Clock.Now())
		record.ItemID = itemID
		record.UsedAt = usedAt
		if record.ExecStates == nil {
			record.ExecStates = map[string]execState{}
		}
		record.ExecStates[itemID] = execStateExecuting
		entry = consumedRecord{UsedAt: usedAt}
		if payload != "" {
			entry.Payload = payloadFingerprint(payload)
			entry.ItemID = itemID
			record.Consumed = appendConsumed(record.Consumed, entry)
		}
		claimed = true
	})
	if err != nil {
		return false, consumedRecord{}, err
	}
	return claimed, entry, nil
}

// releaseClaim undoes a claim whose executing receipt the store refused: it
// removes the card's consumed entry and clears its executing state, and clears
// used_at when it is the stamp this claim wrote, so no stale used_at survives.
func releaseClaim(ctx context.Context, opts options, key, itemID, usedAt string) {
	err := updateState(ctx, opts.StateDir, key, func(record *state) {
		if record.ExecStates[itemID] == execStateExecuting {
			delete(record.ExecStates, itemID)
		}
		kept := make([]consumedRecord, 0, len(record.Consumed))
		for _, entry := range record.Consumed {
			if entry.ItemID != itemID {
				kept = append(kept, entry)
			}
		}
		record.Consumed = kept
		if usedAt != "" && record.UsedAt == usedAt {
			record.UsedAt = ""
		}
	})
	if err != nil {
		fmt.Fprintf(opts.Stderr, "WARNING: release claim for %s failed: %v\n", itemID, err)
	}
}

// hasConsumedEvidence reports whether the card's consumed entry reached the
// append-only evidence log, which is written only after the executing receipt is
// accepted and before the command starts.
func hasConsumedEvidence(dir, key, itemID string) bool {
	for _, entry := range loadConsumedEvidence(dir, key) {
		if entry.ItemID == itemID {
			return true
		}
	}
	return false
}

// executorExecute re-reads the card, validates it, claims it atomically, records
// `executing` (fail-closed) and only then runs the command and records
// `completed` with the exit code. A losing claim writes nothing to the board,
// so it can never overwrite a winner's terminal outcome with `executing`.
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
	claimed, entry, err := claimForExecution(ctx, opts, key, itemID, string(item.Payload))
	if err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: claim %s: %v\n", itemID, err)
		return
	}
	if !claimed {
		// Another path consumed the card or a helper still holds the key's helper
		// lock: write NOTHING to the board — a losing executor must never overwrite
		// the winner's terminal outcome with a non-terminal `executing`.
		return
	}
	// ⚠️ Only the claim owner writes `executing`, and it fails closed: the store
	// refuses the write with a superseded-answer error when the card was reopened
	// or re-answered since the read. On any error the claim is released and
	// nothing runs.
	if err := executorRecord(ctx, opts, item, pkg.ExecutingOutcome, "command executing"); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: record executing for %s: %v\n", itemID, err)
		releaseClaim(ctx, opts, key, itemID, entry.UsedAt)
		return
	}
	if entry.Payload != "" {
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

// markHelperWaiting records that this process is the helper waiting on the card:
// it takes the key's exclusive helper lock for the life of the wait and records
// helper_pid for diagnostics. The executor leaves the card to the helper while
// the lock is held.
//
// ⚠️ FAILS CLOSED: when the lock cannot be taken (another helper already holds
// it, or the lock file cannot be created) the error is returned and the caller
// must refuse to wait — a helper that runs without holding the lock would race
// the executor and could execute the same approved command twice.
func markHelperWaiting(ctx context.Context, opts options, key, itemID string) error {
	if err := acquireHelperLock(opts.StateDir, key); err != nil {
		return err
	}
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
	return nil
}

// markHelperDone releases the helper lock and clears the waiting pid when the
// wait ends; a wait that ended PENDING stamps pending_since, which is what lets
// the executor pick the card up when the operator answers after the wait
// elapsed.
func markHelperDone(ctx context.Context, opts options, key, itemID string, pending bool) {
	releaseHelperLock(key)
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
