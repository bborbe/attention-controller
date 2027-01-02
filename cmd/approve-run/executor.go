// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	berrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"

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
	// execStateVersionMoved is a terminal state: the code version moved after
	// the card was asked (or the current version could not be resolved), so
	// nothing ran and the card is not retried.
	execStateVersionMoved execState = "version_moved"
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
func acquireHelperLock(ctx context.Context, dir, key string) error {
	helperLocks.mu.Lock()
	defer helperLocks.mu.Unlock()
	if _, ok := helperLocks.byKey[key]; ok {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return berrors.Wrap(ctx, err, "create helper lock dir failed")
	}
	f, err := os.OpenFile(helperLockPath(dir, key), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return berrors.Wrap(ctx, err, "open helper lock failed")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return berrors.Wrap(ctx, err, "take helper lock failed")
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
//
// ⚠️ Fails closed on any error other than a missing lock file: a permissions or
// I/O error is unknown, so the probe assumes a helper may be waiting rather than
// letting the executor claim a card a helper is guarding.
func helperLockHeld(dir, key string) bool {
	f, err := os.OpenFile(helperLockPath(dir, key), os.O_RDWR, 0o600)
	if err != nil {
		return !os.IsNotExist(err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// execRunLockPath is the lock file the claiming executor holds for the duration
// of a run, so a second executor pass that sees `executing` + consumed does not
// reconcile the card to interrupted while the command is still running.
func execRunLockPath(dir, key, itemID string) string {
	return filepath.Join(dir, key+"."+itemID+".exec.lock")
}

// execRunLocks holds this process's open run-lock files.
var execRunLocks = struct {
	mu   sync.Mutex
	byID map[string]*os.File
}{byID: map[string]*os.File{}}

// acquireExecRunLock takes the card's exclusive run lock for this process.
func acquireExecRunLock(ctx context.Context, dir, key, itemID string) error {
	id := dir + "\x00" + key + "\x00" + itemID
	execRunLocks.mu.Lock()
	defer execRunLocks.mu.Unlock()
	if _, ok := execRunLocks.byID[id]; ok {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return berrors.Wrap(ctx, err, "create exec run lock dir failed")
	}
	f, err := os.OpenFile(execRunLockPath(dir, key, itemID), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return berrors.Wrap(ctx, err, "open exec run lock failed")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return berrors.Wrap(ctx, err, "take exec run lock failed")
	}
	execRunLocks.byID[id] = f
	return nil
}

// releaseExecRunLock drops this process's run lock for the card.
func releaseExecRunLock(dir, key, itemID string) {
	id := dir + "\x00" + key + "\x00" + itemID
	execRunLocks.mu.Lock()
	defer execRunLocks.mu.Unlock()
	f, ok := execRunLocks.byID[id]
	if !ok {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
	delete(execRunLocks.byID, id)
}

// execRunLockHeld reports whether a live executor holds the card's run lock.
// Fails closed on an unexpected probe error (assumes a run may be in flight).
func execRunLockHeld(dir, key, itemID string) bool {
	f, err := os.OpenFile(execRunLockPath(dir, key, itemID), os.O_RDWR, 0o600)
	if err != nil {
		return !os.IsNotExist(err)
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
		// An approved card whose payload carries no readable command or cwd can
		// never run: record a terminal failure once so the watcher settles the
		// card instead of it being held forever.
		executorRefuseUnreadable(ctx, opts, item)
		return
	}
	itemID := item.ItemID.String()
	key := stateKey(parsed.Cmd, parsed.Cwd)
	record := loadState(opts.StateDir, key)
	if retryPendingRecord(ctx, opts, item, itemID, key, record) {
		return
	}
	exec := record.ExecStates[itemID]
	if exec != "" && record.ExecAnsweredAt[itemID] != nowISO(item.AnsweredAt.Time()) {
		// The card was re-answered (a different answered_at): start a fresh
		// lifecycle instead of inheriting a terminal state from the old answer.
		exec = ""
	}
	if consumedForItem(opts.StateDir, key, record, itemID) {
		// already run: the consumed record + evidence log are the idempotency
		// proof a retry reconciles against — never re-run.
		reconcileConsumed(ctx, opts, item, itemID, key, exec)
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

// retryPendingRecord retries a board outcome the store refused on an earlier
// pass and reports whether it handled the card this pass. A superseded answer
// drops the parked outcome instead of retrying it forever.
func retryPendingRecord(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID, key string,
	record state,
) bool {
	pending, ok := record.PendingRecord[itemID]
	if !ok {
		return false
	}
	// ⚠️ The retry is bound to the answer the outcome was parked for, never the
	// card's current answer: a re-answered card must not receive the old
	// outcome (the store refuses it as superseded and the parked record is
	// dropped).
	if err := executorRecordBound(
		ctx, opts, item, pending.Outcome, pending.Reason, pending.ExpectedAnsweredAt,
	); err != nil {
		if errors.Is(err, errAnswerSuperseded) {
			clearPendingRecord(ctx, opts, key, itemID)
		}
		return true
	}
	clearPendingRecord(ctx, opts, key, itemID)
	return true
}

// executorRefuseUnreadable records a terminal failure for an approved card
// whose payload carries no readable command or cwd, once.
func executorRefuseUnreadable(ctx context.Context, opts options, item *pkg.Item) {
	report, err := opts.Store.Delivery(ctx, item.ItemID)
	if err != nil {
		// Unknown board state: do not record a second outcome; retry next pass.
		return
	}
	if executorTerminalOutcome(report) {
		return
	}
	if err := executorRecord(ctx, opts, item, pkg.FailedOutcome,
		"card payload carries no readable command or cwd; nothing ran"); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: record unreadable card %s: %v\n", item.ItemID, err)
	}
}

// executorTerminalOutcome reports whether the report shows a terminal outcome
// this executor already recorded for the card.
func executorTerminalOutcome(report *pkg.DeliveryReport) bool {
	if report == nil || report.Carrier != executorIdentity {
		return false
	}
	switch report.Outcome {
	case pkg.CompletedOutcome, pkg.FailedOutcome, pkg.ExpiredOutcome:
		return true
	}
	return false
}

// reconcileConsumed reconciles a consumed card left in `executing` whose run
// lock is no longer held: the claim owner died between the claim and the exit
// record. While the run lock is held the owner is still running, so the card is
// left alone. If the board already shows a terminal outcome this executor
// recorded (the exit record landed and only the local state save failed), the
// local state adopts it instead of overwriting the board with a failed
// interrupted outcome.
func reconcileConsumed(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID, key string,
	exec execState,
) {
	if exec != execStateExecuting || execRunLockHeld(opts.StateDir, key, itemID) {
		return
	}
	report, err := opts.Store.Delivery(ctx, item.ItemID)
	if err != nil {
		// The board state is unknown: fail closed rather than overwrite a possibly
		// terminal outcome with a failed interrupted one; retry on the next pass.
		return
	}
	if executorTerminalOutcome(report) {
		executorSaveState(ctx, opts, key, itemID, execStateCompleted)
		return
	}
	reason := "interrupted after the command started; whether it ran is unknown, so it was not re-run"
	if !hasConsumedEvidence(opts.StateDir, key, itemID) {
		reason = "interrupted before the command started; nothing ran"
	}
	executorSetState(
		ctx, opts, item, itemID, key, execStateInterrupted, pkg.FailedOutcome, reason,
	)
}

// executorSaveState writes only the local lifecycle state for the card (and
// clears any parked board outcome), without recording anything on the board.
func executorSaveState(ctx context.Context, opts options, key, itemID string, next execState) {
	if err := updateState(ctx, opts.StateDir, key, func(record *state) {
		if record.ExecStates == nil {
			record.ExecStates = map[string]execState{}
		}
		record.ExecStates[itemID] = next
		if record.PendingRecord != nil {
			delete(record.PendingRecord, itemID)
		}
	}); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: save state for %s: %v\n", itemID, err)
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
	recordErr := executorRecord(ctx, opts, item, outcome, reason)
	if recordErr != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: record %s for %s: %v\n", outcome, itemID, recordErr)
	}
	if err := updateState(ctx, opts.StateDir, key, func(record *state) {
		if record.ExecStates == nil {
			record.ExecStates = map[string]execState{}
		}
		record.ExecStates[itemID] = next
		if item.AnsweredAt != nil {
			if record.ExecAnsweredAt == nil {
				record.ExecAnsweredAt = map[string]string{}
			}
			record.ExecAnsweredAt[itemID] = nowISO(item.AnsweredAt.Time())
		}
		// ⚠️ The local lifecycle state is saved even when the board record fails,
		// so a completed command is never reconciled to `interrupted`; the refused
		// outcome is parked in pending_record and retried on the next pass so the
		// card does not stay non-terminal on the board either.
		if recordErr != nil {
			if record.PendingRecord == nil {
				record.PendingRecord = map[string]pendingRecord{}
			}
			record.PendingRecord[itemID] = pendingRecord{
				Outcome:            outcome,
				Reason:             reason,
				ExpectedAnsweredAt: item.AnsweredAt,
			}
		} else if record.PendingRecord != nil {
			delete(record.PendingRecord, itemID)
		}
	}); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: save state for %s: %v\n", itemID, err)
	}
}

// clearPendingRecord removes a card's parked board outcome after the retry
// landed (or the answer it was bound to was superseded).
func clearPendingRecord(ctx context.Context, opts options, key, itemID string) {
	if err := updateState(ctx, opts.StateDir, key, func(record *state) {
		delete(record.PendingRecord, itemID)
	}); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: clear pending record for %s: %v\n", itemID, err)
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
	return executorRecordBound(ctx, opts, item, outcome, reason, item.AnsweredAt)
}

// executorRecordBound writes one executor outcome bound to the answer the
// outcome belongs to (a pending retry passes the answer it was parked for).
func executorRecordBound(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	outcome pkg.DeliveryOutcome,
	reason string,
	expectedAnsweredAt *libtime.DateTime,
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
		expectedAnsweredAt,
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
	key, itemID, payload, answeredAt string,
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
		if record.ExecAnsweredAt == nil {
			record.ExecAnsweredAt = map[string]string{}
		}
		record.ExecAnsweredAt[itemID] = answeredAt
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
	// ⚠️ Check the bound version directly before the claim: a moved version must
	// leave the card unconsumed and nothing run, and the card record must say
	// why it stopped.
	if stop := boundVersionStop(ctx, parsed.Cwd, parsed); stop != nil {
		executorSetState(ctx, opts, item, itemID, key, execStateVersionMoved,
			pkg.FailedOutcome, stop.Reason())
		// Clear the citation only when the version MOVED (the next payload binds
		// the new version); an unresolved version leaves the payload identical,
		// so the citation stays rather than re-posting a redundant re-raise.
		if stop.Err == nil {
			clearVersionCitation(ctx, opts, key, itemID, stop.Reason())
		}
		return
	}
	// Take the card's run lock before claiming: a second executor pass that sees
	// `executing` + consumed must see this lock held and leave the running card
	// alone instead of reconciling it to interrupted.
	if err := acquireExecRunLock(ctx, opts.StateDir, key, itemID); err != nil {
		fmt.Fprintf(opts.Stderr, "FAILED: run lock %s: %v\n", itemID, err)
		return
	}
	claimed, entry, err := claimForExecution(
		ctx, opts, key, itemID, string(item.Payload), nowISO(item.AnsweredAt.Time()),
	)
	if err != nil || !claimed {
		releaseExecRunLock(opts.StateDir, key, itemID)
		if err != nil {
			fmt.Fprintf(opts.Stderr, "FAILED: claim %s: %v\n", itemID, err)
		}
		// Another path consumed the card or a helper still holds the key's helper
		// lock: write NOTHING to the board — a losing executor must never overwrite
		// the winner's terminal outcome with a non-terminal `executing`.
		return
	}
	defer releaseExecRunLock(opts.StateDir, key, itemID)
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
	if item.AnsweredAt == nil {
		return false
	}
	deadline := item.ExpiresAt
	if deadline == nil && !item.CreatedAt.Time().IsZero() {
		d := item.CreatedAt.Add(pkg.DefaultItemExpiry)
		deadline = &d
	}
	if deadline == nil {
		return false
	}
	// Same boundary as the store's isExpired: at or after the deadline is expired.
	return !item.AnsweredAt.Time().Before(deadline.Time())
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
	if err := acquireHelperLock(ctx, opts.StateDir, key); err != nil {
		return berrors.Wrap(ctx, err, "mark helper waiting failed")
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
