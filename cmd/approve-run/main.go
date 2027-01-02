// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command approve-run executes a shell command the operator approved on the
// attention board. It is the Go replacement for ~/.claude/scripts/approve-run.py.
//
// THE CONTRACT: WHAT THE OPERATOR SEES IS WHAT RUNS
// The command is written into the card payload, the operator approves that
// payload, and the run step parses the command back OUT OF THE CARD. Nothing is
// executed from an argument the caller supplies at run time. A card that says
// `make buca` cannot run something else because the two strings are the same
// object: the one the operator read. The run step also re-checks that the parsed
// command matches the one this invocation posted, and refuses on any mismatch.
//
// ⚠️ A card posted by another producer — an attention-ask.py ask with `approve` /
// `not now` options — carries its command as prose, not in the fenced block
// renderPayload writes. Citing such a card with -resume -expect-option requires
// the caller's -cmd to be named in the payload as a backtick span, so the string
// that runs is still the one the operator read on the card (citedCommand).
//
// WHY THIS IS A CLIENT, NOT A DAEMON FEATURE
// Execution stays a child of the agent's own Bash call, so the output lands in
// the transcript and cwd/env are the session's. A launchd-run process would have
// a launchd env, write to a service log, and mean a daemon running arbitrary
// shell. The Python's `refresh_poll_window` and its `posted_at` / `wait` state
// fields existed only for the watcher's `approve_run_polling`, retired with
// attention-watcher on 2026-11-16 (bborbe/claude@ef1cf52); they are not ported.
//
// FAIL CLOSED, ALWAYS
//   - Only an answer whose label is `run it` releases execution.
//   - DECLINED, HIDDEN, an unattributed move, an unreachable store and a
//     timeout all run nothing.
//   - A card is single-use: `used_at` is written before the command starts, so a
//     replayed approval cannot re-run anything.
//   - A declined command is not re-offered for the decline cooldown (2 h).
//   - A MANAGER decline is reported separately (`DECLINED (manager):`) and does
//     not start that cooldown: the cooldown exists to stop re-asking the
//     operator, and a manager's no is not the operator's.
//
// OUTPUT TOKENS (read the token; an approved command's exit status is passed
// through unchanged, so `EXIT: 3` is the command's own code)
//
//	CARD: <item_id>        the card posted, or resumed
//	OPEN: ...              still waiting (printed when the state changes)
//	APPROVED: <item_id>    the operator said run it; the command follows
//	PENDING: <item_id>     timed out unanswered -- the card is still on the board
//	DECLINED: <item_id>    the operator said no; nothing ran
//	DECLINED (manager):    a manager tier said no; nothing ran, no operator cooldown
//	HIDDEN: <item_id>      the operator filed it elsewhere; nothing ran
//	VERSION MOVED: ...     the code moved after the card was asked; nothing ran
//	VERSION UNRESOLVED:    the current version could not be resolved; nothing ran
//	FAILED: <reason>       store unreachable, or the card is unreadable
//	REFUSED: <reason>      bad arguments, or the card and the request disagree
//
// Exit codes: 0 approved and the command succeeded, the command's own rc when it
// failed, 4 pending, 3 declined, 6 manager-declined, 5 hidden, 1 store failure,
// 2 refused, 7 version moved (nothing ran).
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	berrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/version"
)

const (
	// defaultWait bounds one foreground poll so the call returns cleanly before
	// the harness's 600 s Bash cap, leaving the card open on the board.
	defaultWait = 300 * time.Second
	// maxWait caps --wait at 540 s.
	maxWait = 540 * time.Second
	// defaultInterval paces the poll.
	defaultInterval = 3 * time.Second
	// minInterval floors --interval.
	minInterval = 500 * time.Millisecond
	// httpTimeout bounds one store request. It is a STUCK-CONNECTION bound, not a
	// latency budget, so it sits far above the store's worst honest write.
	//
	// ⚠️ It was 5 s, which made the helper give up on a store that was merely
	// busy. The store is one BoltDB-backed process, so a card POST serializes
	// behind whatever write is already in flight and its latency is not bounded by
	// the endpoint's own work. Measured 2026-12-12: four consecutive posts aborted
	// with `context deadline exceeded ... awaiting headers` while the same store
	// answered a validation-error POST in 0.6 s and a GET in 0.05 s. The cost of
	// that cap is not a slow card — it is the fleet's only approval channel going
	// dark for every classifier-refused command.
	//
	// The value stays bounded so one hung request cannot eat the whole --wait
	// budget: 60 s against a 300 s default wait.
	httpTimeout = 60 * time.Second
	// cardTTL is how long a posted card lives on the board.
	cardTTL = 2 * time.Hour
	// declineCooldown is how long a declined command is not re-offered.
	declineCooldown = 2 * time.Hour
	// approveLabel is the only answer label that releases execution.
	approveLabel = pkg.CommandApprovalApproveLabel
	// declineLabel is the label that declines.
	declineLabel = "no"
	// storeItemIDLen is the hex length of a store item id (128-bit, hex).
	storeItemIDLen = 32

	// usageText names the state record and the ambiguity a cleared one creates.
	// A key with no record file and a key that never ran used to look identical;
	// the evidence log is what tells them apart, so it is documented here where
	// an operator or a worker reads it before reaching for `rm`.
	usageText = `approve-run posts one approval card, waits for the answer, and runs the
command on ` + "`run it`" + `.

State. The per-key record is <state-dir>/<key>.json, where key is the first 40
hex of sha256(cwd + NUL + cmd). state-dir defaults to
~/.claude/state/command-approval and honours APPROVE_RUN_STATE_DIR.

Every consumed payload is also appended to <state-dir>/consumed/<key>.jsonl.
That log is written on each run and never rewritten, so it survives a cleared
record. A cleared record is NOT a key that never ran: the helper refuses the
re-run and names the evidence, its used_at and its card id. Deleting the record
to force a fresh card therefore cannot make a consumed key look new — and a test
of the duplicate-card refusal can clear a throwaway record and still assert the
refusal, because the evidence outlives the clear.

A state record whose cited card the store no longer holds refuses with a named
recovery instead of FAILED: no such item. The key is sha256(cwd + NUL + cmd),
so re-running the same command in the same cwd keeps resuming the missing card;
run from a different --cwd to ask again — a different cwd is a fresh key and
posts a fresh card. The record stays as the guard's evidence. A record that
shows the payload already ran is refused as already consumed instead; a
vanished citation is never re-posted automatically.

`
	// consumedCarrier names this client in the delivery trail once it commits
	// to running the approved command.
	//
	// ⚠️ It is what stops an answered card being carried TWICE. The command
	// runs here, in the asking session's own process, so the answer has reached
	// its consumer even though nothing was typed into the pane. Without this
	// record the delivery arm sees only its own failed pane attempts, treats the
	// answer as undelivered past AttentionDeliveryBound, and REOPENS the card —
	// which re-offers an already-run command on the board and re-delivers the
	// operator's next click into the session. Measured 2026-12-04 on card
	// 2eda8418: answered and run at 13:07, reopened at 13:12 and 13:22, then
	// delivered as "run it" at 13:28 for a command that had already run.
	consumedCarrier = pkg.CommandApprovalHelperCarrier
)

// Exit codes, read by callers and by the specs.
const (
	exitOK           = 0
	exitStoreFailure = 1
	exitRefused      = 2
	exitDeclined     = 3
	exitPending      = 4
	exitHidden       = 5
	// exitManagerDeclined is a decline by a MANAGER tier. It is distinct from
	// exitDeclined so the caller can re-post to the operator without the
	// operator's decline cooldown suppressing it (SC4's decline split).
	exitManagerDeclined = 6
	// exitVersionMoved is a start stopped because the code version moved after
	// the card was asked (or the current version could not be resolved).
	// Distinct from exitRefused so the worker can tell an expired approval from
	// a malformed card, and knows to ask again for the new version.
	exitVersionMoved = 7
)

var (
	// secretLeakRe mirrors the credential rules deny-k8s-secret-read.sh refuses,
	// narrowly enough that a command merely naming a secret still passes.
	secretLeakRe = regexp.MustCompile(
		`(?i)kubectl[a-z]*\b[^|;&]*\b(secret|configmap)\b[^|;&]*` +
			`(-o\s*(yaml|json)\b|--raw\b|\.data\b|stringData\b|\.spec\.env\b)` +
			`|kubectl[a-z]*\b[^|;&]*\bedit\b[^|;&]*\b(secret|configmap)\b`,
	)
)

// Clock is the poll's time source. It is injected so a spec advances time
// instead of blocking.
type Clock interface {
	Now() time.Time
	// Timer returns a channel that receives once d has elapsed on this clock.
	Timer(d time.Duration) <-chan time.Time
}

// realClock is the process clock.
type realClock struct{}

// Now returns the process time.
func (realClock) Now() time.Time { return time.Now() }

// Timer returns a one-shot process timer's channel.
func (realClock) Timer(d time.Duration) <-chan time.Time { return time.NewTimer(d).C }

// parsedPayload is the command and cwd as they appear on the card, plus the
// version the card binds when it carries a version line.
type parsedPayload struct {
	Cmd        string
	Cwd        string
	Version    boundVersion
	HasVersion bool
	VersionErr error
}

// storeClient is the client's view of the attention store. A spec injects a
// recording fake, which is how "no store traffic" is proven rather than
// asserted.
type storeClient interface {
	Post(ctx context.Context, request pkg.PushRequest) (pkg.Item, error)
	Get(ctx context.Context, itemID pkg.ItemID) (*pkg.Item, error)
	// List returns every open item the store holds; a held card (open with an
	// answer, not yet settled) is included, which is how the executor sees
	// approve-run cards the operator answered after the helper's wait elapsed.
	// A settled card leaves the open set and is not returned.
	List(ctx context.Context) ([]pkg.Item, error)
	// Delivery reads the card's derived delivery report (the attempt route).
	Delivery(ctx context.Context, itemID pkg.ItemID) (*pkg.DeliveryReport, error)
	// RecordAttempt writes this client's own delivery observation. It is how a
	// run that happened in the session's process is recorded as the answer
	// having arrived, so the controller neither re-delivers it into a pane nor
	// reopens the card as undelivered.
	//
	// ⚠️ targetSession is the ASKER, executedBy is the session running this
	// helper. They are separate because they are separate questions: the record
	// answers "did the answer reach the session that asked", and naming the
	// executor there made a card answered by the operator read `delivered` to a
	// session that never asked.
	RecordAttempt(
		ctx context.Context,
		itemID pkg.ItemID,
		carrier string,
		outcome pkg.DeliveryOutcome,
		reason string,
		targetSession string,
		executedBy string,
		expectedAnsweredAt *libtime.DateTime,
	) error
}

// commandRunner executes the approved command as a child process.
type commandRunner interface {
	// Run executes cmd in cwd and returns the process's exit code.
	Run(ctx context.Context, cmd, cwd string) (int, error)
}

// execRunner runs the command through /bin/sh -c, inheriting the session's
// stdout and stderr so output lands in the transcript.
type execRunner struct {
	stdout io.Writer
	stderr io.Writer
}

// Run executes cmd via the shell.
//
// The command is the operator-approved card payload, parsed back out of the
// card, so exec-from-a-variable is the whole point of this binary.
func (r execRunner) Run(ctx context.Context, cmd, cwd string) (int, error) {
	fmt.Fprintf(r.stdout, "$ %s\n", cmd)
	// #nosec G204 -- cmd is the operator-approved payload parsed from the card.
	process := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	process.Dir = cwd
	process.Stdout = r.stdout
	process.Stderr = r.stderr
	if err := process.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), nil
		}
		return exitStoreFailure, berrors.Wrap(ctx, err, "run command failed")
	}
	return exitOK, nil
}

// options is everything one invocation needs, injected so a spec drives the
// whole binary without a process, a socket or a wall clock.
type options struct {
	Cmd          string
	Reason       string
	Cwd          string
	Wait         time.Duration
	Interval     time.Duration
	Resume       string
	ExpectOption string
	SessionID    string
	StateDir     string
	VersionRepo  string
	VersionRef   string
	VersionPath  string
	Stdout       io.Writer
	Stderr       io.Writer
	Store        storeClient
	Runner       commandRunner
	Clock        Clock
}

// consumedRecord is one answer this key's helper already executed.
type consumedRecord struct {
	Payload string `json:"payload,omitempty"`
	ItemID  string `json:"item_id,omitempty"`
	UsedAt  string `json:"used_at,omitempty"`
}

// state is the per-key record kept between invocations.
type state struct {
	ItemID     string           `json:"item_id,omitempty"`
	Cmd        string           `json:"cmd,omitempty"`
	Cwd        string           `json:"cwd,omitempty"`
	Payload    string           `json:"payload,omitempty"`
	UsedAt     string           `json:"used_at,omitempty"`
	DeclinedAt string           `json:"declined_at,omitempty"`
	Consumed   []consumedRecord `json:"consumed,omitempty"`
	// BoundVersion is the version string the current card is bound to, as it is
	// rendered on the card.
	BoundVersion string `json:"bound_version,omitempty"`
	// VersionStopped is set when a start was stopped because the bound version
	// moved after the card was asked; it names the old and the new version.
	VersionStopped string `json:"version_stopped,omitempty"`
	// HelperPID is the helper process currently waiting on this key's card; the
	// executor leaves the card to the helper while the process is alive.
	HelperPID int `json:"helper_pid,omitempty"`
	// PendingSince is stamped when a helper wait ends PENDING (the operator did
	// not answer inside the wait). It is the marker that lets the executor pick
	// the card up when the answer arrives later.
	PendingSince string `json:"pending_since,omitempty"`
	// ExecStates maps a card's item id to the executor's lifecycle state for it:
	// approved -> accepted -> executing -> completed (or expired / refused /
	// interrupted). Keyed per item, never one slot per key: two answered cards
	// for the same command would otherwise reset each other's state on every
	// pass and neither would ever run.
	ExecStates map[string]execState `json:"exec_states,omitempty"`
	// ExecAnsweredAt maps a card's item id to the answered_at its ExecStates
	// entry was recorded for. A re-answered card (a different answered_at)
	// starts a fresh lifecycle instead of inheriting a terminal state from the
	// old answer.
	ExecAnsweredAt map[string]string `json:"exec_answered_at,omitempty"`
	// PendingRecord maps a card's item id to a board outcome the store refused
	// (a transient failure). The next executor pass retries it before advancing
	// the card, so a transient board failure never leaves a card stuck on a
	// non-terminal status.
	PendingRecord map[string]pendingRecord `json:"pending_record,omitempty"`
}

// pendingRecord is one board outcome awaiting retry, bound to the answer it was
// parked for: a retry must not land against a different (re-answered) answer.
type pendingRecord struct {
	Outcome            pkg.DeliveryOutcome `json:"outcome"`
	Reason             string              `json:"reason,omitempty"`
	ExpectedAnsweredAt *libtime.DateTime   `json:"expected_answered_at,omitempty"`
}

// stateKey is stable across invocations, so a retry resumes the same card.
func stateKey(cmd, cwd string) string {
	sum := sha256.Sum256([]byte(cwd + "\x00" + cmd))
	return hex.EncodeToString(sum[:])[:40]
}

// payloadFingerprint identifies a card payload. It is the helper's own record of
// what it posted and ran, not a re-derivation of the store's ask identity — the
// guard still reads the cited card back from the store for that.
func payloadFingerprint(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])[:40]
}

// statePath is the on-disk record path for one key.
func statePath(dir, key string) string {
	return filepath.Join(dir, key+".json")
}

// loadState reads a key's record, or an empty one when absent or unreadable.
func loadState(dir, key string) state {
	raw, err := os.ReadFile(statePath(dir, key))
	if err != nil {
		return state{}
	}
	var record state
	if err := json.Unmarshal(raw, &record); err != nil {
		return state{}
	}
	return record
}

// saveState writes a key's record atomically, through a unique temp file so a
// concurrent writer never renames a half-written sibling into place.
func saveState(ctx context.Context, dir, key string, record state) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return berrors.Wrap(ctx, err, "create state dir failed")
	}
	raw, err := json.MarshalIndent(record, "", " ")
	if err != nil {
		return berrors.Wrap(ctx, err, "encode state failed")
	}
	tmp, err := os.CreateTemp(dir, key+".tmp-*")
	if err != nil {
		return berrors.Wrap(ctx, err, "create state temp failed")
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return berrors.Wrap(ctx, err, "write state temp failed")
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return berrors.Wrap(ctx, err, "close state temp failed")
	}
	if err := os.Rename(tmpName, statePath(dir, key)); err != nil {
		_ = os.Remove(tmpName)
		return berrors.Wrap(ctx, err, "rename state failed")
	}
	return nil
}

// updateState runs a load-modify-save of the key's record under an exclusive
// flock on <key>.lock, so the helper and the resident executor — two OS
// processes writing the same record — never interleave a read and a write and
// lose each other's fields (helper_pid, used_at, consumed, exec_state).
func updateState(ctx context.Context, dir, key string, mutate func(*state)) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return berrors.Wrap(ctx, err, "create state dir failed")
	}
	lock, err := os.OpenFile(filepath.Join(dir, key+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return berrors.Wrap(ctx, err, "open state lock failed")
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return berrors.Wrap(ctx, err, "lock state failed")
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	record := loadState(dir, key)
	mutate(&record)
	return saveState(ctx, dir, key, record)
}

// markUsed records that the approved command is starting, BEFORE it runs, so a
// long-running command is never mistaken for an unconsumed card. The payload it
// ran is kept per key, so a re-run of an ALREADY-RUN payload is still refused
// after a different reason has posted and run a later card.
func markUsed(ctx context.Context, dir, key, itemID, payload string) {
	var entry consumedRecord
	err := updateState(ctx, dir, key, func(record *state) {
		record.ItemID = itemID
		record.UsedAt = nowISO(time.Now())
		if payload != "" {
			entry = consumedRecord{
				Payload: payloadFingerprint(payload),
				ItemID:  itemID,
				UsedAt:  record.UsedAt,
			}
			record.Consumed = appendConsumed(record.Consumed, entry)
		}
	})
	if err != nil {
		glog.Warningf("approve-run: mark used for %s failed: %v", itemID, err)
	}
	if payload != "" {
		// ⚠️ The evidence log is written OUTSIDE the record file on purpose, so a
		// later clear of <key>.json cannot erase the proof that this payload ran.
		if err := appendConsumedEvidence(ctx, dir, key, entry); err != nil {
			glog.Warningf("approve-run: record consumed evidence for %s failed: %v", itemID, err)
		}
	}
}

// appendConsumed records one executed payload, replacing an earlier entry for the
// same payload AND card so the list stays one entry per (payload, item). The card
// id is part of the key because two separately approved cards for the same
// command carry the same payload and each must keep its own consumed entry.
func appendConsumed(list []consumedRecord, entry consumedRecord) []consumedRecord {
	out := make([]consumedRecord, 0, len(list)+1)
	for _, existing := range list {
		if existing.Payload != entry.Payload || existing.ItemID != entry.ItemID {
			out = append(out, existing)
		}
	}
	return append(out, entry)
}

// consumedEvidencePath is the append-only evidence log for one key. It lives in a
// subdirectory of the state dir on purpose: clearing the record file
// (`rm <key>.json`) is the documented way to force a fresh card, and that clear
// must not destroy the proof that the key was consumed.
func consumedEvidencePath(dir, key string) string {
	return filepath.Join(dir, "consumed", key+".jsonl")
}

// appendConsumedEvidence appends one executed payload to the key's evidence log.
// The log is written on every consumption and never rewritten, so a key whose
// record was cleared stays distinguishable from a key that never ran.
func appendConsumedEvidence(ctx context.Context, dir, key string, entry consumedRecord) error {
	path := consumedEvidencePath(dir, key)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return berrors.Wrap(ctx, err, "create consumed evidence dir failed")
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return berrors.Wrap(ctx, err, "encode consumed evidence failed")
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return berrors.Wrap(ctx, err, "open consumed evidence failed")
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(append(line, '\n')); err != nil {
		return berrors.Wrap(ctx, err, "write consumed evidence failed")
	}
	return nil
}

// loadConsumedEvidence reads the key's evidence log, one entry per payload. A
// missing log is no evidence; a malformed line is skipped rather than aborting,
// so one torn append cannot blind the guard.
func loadConsumedEvidence(dir, key string) []consumedRecord {
	raw, err := os.ReadFile(consumedEvidencePath(dir, key))
	if err != nil {
		return nil
	}
	var out []consumedRecord
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry consumedRecord
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.Payload != "" {
			out = appendConsumed(out, entry)
		}
	}
	return out
}

// findConsumedEvidence returns the evidence entry for a payload, if any.
func findConsumedEvidence(dir, key, fingerprint string) (consumedRecord, bool) {
	for _, entry := range loadConsumedEvidence(dir, key) {
		if entry.Payload == fingerprint {
			return entry, true
		}
	}
	return consumedRecord{}, false
}

// stateKeyForItem scans the state dir for the key whose item_id matches.
func stateKeyForItem(dir, itemID string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		key := strings.TrimSuffix(name, ".json")
		if loadState(dir, key).ItemID == itemID {
			return key
		}
	}
	return ""
}

// nowISO renders a time as an RFC3339 UTC second string, matching the Python.
func nowISO(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

// parseISO parses an RFC3339 string, returning ok=false when it is absent or
// malformed.
func parseISO(value string) (time.Time, bool) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// renderPayload builds the operator-facing card payload.
func renderPayload(cmd, cwd, reason string) string {
	head := ""
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		head = trimmed + "\n\n"
	}
	return head + "```\n" + cmd + "\n```\n\ncwd: `" + cwd + "`"
}

// renderPayloadBound builds the card payload with the bound version named on
// its own line under the cwd line, so the operator sees the code the answer
// covers and the record carries it back to the run.
func renderPayloadBound(cmd, cwd, reason string, version boundVersion) string {
	return renderPayload(cmd, cwd, reason) + "\n" + renderVersionLine(version)
}

// parsePayload returns the command and cwd as they appear on the card.
//
// ⚠️ The parse itself lives in `pkg.ParseApprovePayload`, and the STORE calls
// the same function to tier the card. That is the point: the command the store
// rates and the command this helper executes are read by one parser, so they
// cannot drift. A private copy here was the shape that would let a card be
// tiered on a benign string while a different command ran.
func parsePayload(payload string) (parsedPayload, bool) {
	cmd, cwd, ok := pkg.ParseApprovePayload(pkg.Payload(payload))
	if !ok {
		return parsedPayload{}, false
	}
	version, found, versionErr := parseBoundVersion(payload)
	return parsedPayload{
		Cmd:        cmd,
		Cwd:        cwd,
		Version:    version,
		HasVersion: found,
		VersionErr: versionErr,
	}, true
}

// buildPushRequest constructs the card declaration from the store's real types.
func buildPushRequest(payload, key, producerID string, clock Clock) pkg.PushRequest {
	expires := libtime.DateTime(clock.Now().Add(cardTTL))
	return pkg.PushRequest{
		ProducerID:      pkg.ProducerID(producerID),
		ProducerKind:    pkg.SessionProducerKind,
		LivenessRef:     pkg.LivenessRef("owner:" + producerID),
		DedupKey:        pkg.DedupKey(pkg.CommandApprovalDedupPrefix + key),
		InterruptClass:  pkg.InterruptClass("approve"),
		Risk:            pkg.ElevatedRisk,
		Payload:         pkg.Payload(payload),
		AnswerMechanism: pkg.MessageAnswerMechanism,
		Options: pkg.AnswerOptions{
			{Label: approveLabel, Recommended: true},
			{Label: declineLabel},
		},
		ExpiresAt: &expires,
	}
}

// isStoreItemID reports whether candidate has the shape the store mints. Shape
// only: a well-formed unknown id still reaches the store to be told it is gone.
func isStoreItemID(candidate string) bool {
	if len(candidate) != storeItemIDLen {
		return false
	}
	for _, char := range candidate {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

// answerText is the operator's chosen label, or "" when the item carries none.
func answerText(item *pkg.Item) string {
	if item == nil || item.Answer == nil {
		return ""
	}
	if len(item.Answer.Values) > 0 {
		return strings.Join(item.Answer.Values, ", ")
	}
	return item.Answer.Value
}

// citationVerdict classifies a cited card against the option the caller named in
// -expect-option.
//
// ⚠️ verdict() knows only the helper's own menu (`run it` / `no`). A card posted
// by another producer — an attention-ask.py ask with `approve` / `not now` — is
// answered with a label verdict has never seen, so verdict called the operator's
// `approve` answer "unanswered" and the citation was refused although the store
// carried the answer (measured 2026-12-13, card 2b9dee0c). Here the caller's
// named option is the release condition, but a decline never releases: an answer
// label the helper reads as a decline (`no` prefix, `skip`) or one the card
// itself marks as not recommended (when it declares a recommended option) is
// classified declined whatever -expect-option names, so a caller naming the
// card's decline option cannot turn the operator's decline into an execution.
// An answer KIND that can never release (hidden, skip) stays refused whatever
// the label says.
func citationVerdict(item *pkg.Item, expectOption string) (string, string) {
	if item == nil {
		return "unanswered", ""
	}
	text := strings.TrimSpace(answerText(item))
	if item.Answer != nil {
		switch item.Answer.Kind {
		case pkg.HiddenAnswerKind:
			return "hidden", text
		case pkg.SkipAnswerKind:
			return "declined", text
		}
	}
	if !answeredAtAll(item) {
		if item.State == pkg.OpenState {
			return "open", text
		}
		return "unanswered", text
	}
	if text == "" {
		return "unanswered", text
	}
	if isDeclineLabel(text) || isUnrecommendedOption(item, text) {
		return "declined", text
	}
	if text != expectOption {
		return "mismatch", text
	}
	return "approved", text
}

// isDeclineLabel reports whether an answer label reads as a decline to the
// helper: the helper's own `no` label (or a label starting with it, such as
// `not now`) or `skip`.
func isDeclineLabel(text string) bool {
	lowered := strings.ToLower(text)
	return strings.HasPrefix(lowered, declineLabel) || lowered == "skip"
}

// isUnrecommendedOption reports whether the card declares a recommended option
// and the answer label is a declared option that is NOT recommended — the
// card's own marking of the decline choice. A card with no declared options, or
// with no option marked recommended, leaves the decision to the label checks.
func isUnrecommendedOption(item *pkg.Item, text string) bool {
	if item == nil || len(item.Options) == 0 {
		return false
	}
	hasRecommended := false
	for _, option := range item.Options {
		if option.Recommended {
			hasRecommended = true
		}
	}
	if !hasRecommended {
		return false
	}
	for _, option := range item.Options {
		if option.Label == text {
			return !option.Recommended
		}
	}
	return false
}

// answeredAtAll reports whether the card carries the store's record of an
// answer: an answered_at stamp (including a held card still open while its
// answer is delivered), an answer payload, or a state only an answer reaches.
func answeredAtAll(item *pkg.Item) bool {
	if item.AnsweredAt != nil || item.Answer != nil {
		return true
	}
	return item.State == pkg.AnsweredState || item.State == pkg.AwaitingEvidenceState
}

// answerReading renders the answer record a refusal read: the kind and value
// the store holds, or "none" when the card carries no answer content.
func answerReading(item *pkg.Item) string {
	if item == nil || item.Answer == nil {
		return "none"
	}
	if len(item.Answer.Values) > 0 {
		return fmt.Sprintf(
			"kind=%s values=%q",
			item.Answer.Kind,
			strings.Join(item.Answer.Values, ", "),
		)
	}
	if item.Answer.Kind == "" && item.Answer.Value == "" {
		return "none"
	}
	return fmt.Sprintf("kind=%s value=%q", item.Answer.Kind, item.Answer.Value)
}

// verdict classifies an item as open / approved / declined / hidden /
// unanswered, plus the operator's text.
func verdict(item *pkg.Item) (string, string) {
	text := strings.TrimSpace(answerText(item))
	lowered := strings.ToLower(text)
	if strings.HasPrefix(lowered, approveLabel) {
		return "approved", text
	}
	if item.Answer != nil {
		switch item.Answer.Kind {
		case pkg.HiddenAnswerKind:
			return "hidden", text
		case pkg.SkipAnswerKind:
			return "declined", text
		}
	}
	if strings.HasPrefix(lowered, declineLabel) || lowered == "skip" {
		return "declined", text
	}
	if item.State == pkg.OpenState {
		return "open", text
	}
	// A reap or an acknowledgement moved the record without the operator
	// speaking. Not a release.
	return "unanswered", text
}

// managerDecline reports whether a declined card was declined by a MANAGER tier
// rather than the operator.
//
// The tier that owns a card is recorded on its Target as a kinded subject —
// `goal:<slug>`, `topic:<slug>` or `fleet` — and it survives the answer, so the
// decline's source is readable at poll time with no registry lookup.
//
// ⚠️ The discriminator is Target, NOT AnsweredBy/ResolvedBy. Measured 2026-12-04
// on cards 7fa7e14b and 21c74730: AnsweredBy carries the answerer identity
// (`supervisor:gate-answerer`) and ResolvedBy the answering session id — neither
// carries the kinded subject, so keying on them would misread every manager
// answer as an operator one.
func managerDecline(item *pkg.Item) bool {
	if item == nil {
		return false
	}
	target := string(item.Target)
	return target == string(pkg.FleetTarget) ||
		strings.HasPrefix(target, pkg.GoalTargetPrefix) ||
		strings.HasPrefix(target, pkg.TopicTargetPrefix)
}

// attribution reports (ok, why-not): was this answered by a client that is not
// the asker? Three guards: a real client answered, that client is not automated,
// and the answer is not self-approval.
func attribution(item *pkg.Item, sessionID string) (bool, string) {
	if item.AnsweredClient == nil {
		return false, "the record carries no answered_client, so the answering client is unknown — the gate is not released"
	}
	if item.AnsweredClient.Automation != nil && *item.AnsweredClient.Automation {
		return false, "the answering client reported automation: true, so a script drove this answer — the gate is not released"
	}
	answerers := map[string]struct{}{}
	for _, value := range []string{item.AnsweredBy, item.ResolvedBy} {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			answerers[trimmed] = struct{}{}
		}
	}
	askers := map[string]struct{}{}
	for _, value := range []string{item.ProducerID.String(), strings.TrimSpace(sessionID)} {
		if value != "" {
			askers[value] = struct{}{}
		}
	}
	for answerer := range answerers {
		if _, self := askers[answerer]; self {
			return false, "the card was answered by the session that posted it — self-approval is not an approval"
		}
	}
	return true, ""
}

// waitAndRun polls until answered, then runs the command the CARD carries.
func waitAndRun(
	ctx context.Context,
	opts options,
	itemID string,
	expect string,
	expectSet bool,
	wait, interval time.Duration,
	sessionID string,
	onApprove func(),
) (int, bool) {
	deadline := opts.Clock.Now().Add(wait)
	last := ""
	for {
		item, err := opts.Store.Get(ctx, pkg.ItemID(itemID))
		if err != nil {
			if errors.Is(err, pkg.ErrItemNotFound) {
				fmt.Fprintf(opts.Stdout, "FAILED: no such item %s; nothing ran\n", itemID)
				return exitStoreFailure, false
			}
			fmt.Fprintf(opts.Stdout, "FAILED: attention store unreachable (%v); nothing ran\n", err)
			return exitStoreFailure, false
		}

		outcome, text := verdict(item)
		if opts.ExpectOption != "" {
			outcome, text = citationVerdict(item, opts.ExpectOption)
		}
		switch outcome {
		case "approved":
			rc := handleApproved(
				ctx,
				opts,
				item,
				itemID,
				text,
				expect,
				expectSet,
				sessionID,
				onApprove,
			)
			return rc, false
		case "declined":
			if managerDecline(item) {
				fmt.Fprintf(
					opts.Stdout,
					"DECLINED (manager): %s -- nothing ran; no operator cooldown applied\n",
					itemID,
				)
				return exitManagerDeclined, false
			}
			fmt.Fprintf(opts.Stdout, "DECLINED: %s -- nothing ran\n", itemID)
			return exitDeclined, false
		case "hidden":
			fmt.Fprintf(opts.Stdout, "HIDDEN: %s -- nothing ran\n", itemID)
			return exitHidden, false
		case "mismatch":
			return refuseCitation(opts, itemID, item, "mismatch", text), false
		}

		if outcome != last {
			fmt.Fprintf(opts.Stdout, "OPEN: %s -- waiting for the operator\n", itemID)
			last = outcome
		}
		if !opts.Clock.Now().Before(deadline) {
			fmt.Fprintf(
				opts.Stdout,
				"PENDING: %s -- unanswered after %gs; the card is still on the board and re-running this exact command resumes it while it is unanswered\n",
				itemID,
				wait.Seconds(),
			)
			return exitPending, true
		}
		select {
		case <-opts.Clock.Timer(interval):
		case <-ctx.Done():
			return exitStoreFailure, false
		}
	}
}

// approveChecks validates an approved card and returns the command it carries.
// Shared by the in-wait helper (handleApproved) and the resident executor, so
// the two paths can never disagree on what a card releases.
func approveChecks(
	opts options,
	item *pkg.Item,
	itemID, expect string,
	expectSet bool,
	sessionID string,
) (parsedPayload, int, bool) {
	ok, why := attribution(item, sessionID)
	if !ok {
		fmt.Fprintf(opts.Stdout, "REFUSED: %s; nothing ran\n", why)
		return parsedPayload{}, exitRefused, false
	}
	parsed, parsedOK := parsePayload(string(item.Payload))
	if !parsedOK {
		parsed, parsedOK = citedCommand(item, opts)
	}
	if !parsedOK {
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: card %s carries no readable command; nothing ran\n",
			itemID,
		)
		return parsedPayload{}, exitRefused, false
	}
	if parsed.VersionErr != nil {
		// ⚠️ Fail closed: a card whose version line is unreadable cannot be
		// checked against the code, so the version it claims is unknown.
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: card %s carries an unreadable version line (%v); nothing ran\n",
			itemID,
			parsed.VersionErr,
		)
		return parsedPayload{}, exitRefused, false
	}
	if expectSet && parsed.Cmd != expect {
		fmt.Fprintln(
			opts.Stdout,
			"REFUSED: the card's command is not the command this invocation posted; nothing ran",
		)
		return parsedPayload{}, exitRefused, false
	}
	if parsed.Cwd == "" || !isDir(parsed.Cwd) {
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: card cwd is not a directory: %q; nothing ran\n",
			parsed.Cwd,
		)
		return parsedPayload{}, exitRefused, false
	}
	// ⚠️ The secret-print guard is re-applied here, not only when the helper
	// composes a command: a card posted by another producer under the
	// command-approval prefix reaches this check without passing run()'s.
	if secretLeakRe.MatchString(parsed.Cmd) {
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: card %s carries a command that prints Secret/ConfigMap values; nothing ran\n",
			itemID,
		)
		return parsedPayload{}, exitRefused, false
	}
	return parsed, 0, true
}

// handleApproved validates an approved card and runs the command it carries.
//
// ⚠️ The command is parsed back OUT OF THE CARD, never from the invocation's own
// argument, and a parsed command that differs from the one this invocation
// posted is refused. That is the whole contract: what the operator approved is
// what runs.
func handleApproved(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID, text, expect string,
	expectSet bool,
	sessionID string,
	onApprove func(),
) int {
	parsed, rc, ok := approveChecks(opts, item, itemID, expect, expectSet, sessionID)
	if !ok {
		return rc
	}
	// ⚠️ Never run a card another consumer already executed: the executor may
	// have claimed and run it while this helper waited or was resumed. The
	// consumed record is the shared proof, so a helper that finds it refuses
	// instead of running the command a second time.
	consumedKey := stateKey(parsed.Cmd, parsed.Cwd)
	if consumedForItem(
		opts.StateDir,
		consumedKey,
		loadState(opts.StateDir, consumedKey),
		itemID,
	) {
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: %s was already consumed — the approved command ran, or its answer was consumed before it started; nothing ran\n",
			itemID,
		)
		return exitRefused
	}
	// ⚠️ The bound version is checked directly before the start, after the
	// card is validated and before the card is consumed or marked used: a moved
	// version must leave nothing consumed and nothing run.
	if stop := boundVersionStop(ctx, parsed.Cwd, parsed); stop != nil {
		return stopVersionRun(ctx, opts, item, itemID, parsed, stop, sessionID)
	}
	// ⚠️ Record the answer as CONSUMED on the board BEFORE the local consumed
	// proof (onApprove → markUsed) is written: a failed or superseded receipt
	// must leave the card unconsumed, or the local consumed proof would block
	// every later run, re-answer and -resume and leave the card held forever.
	// The receipt is still written before the command runs.
	if err := recordConsumed(ctx, opts, item, itemID, sessionID); err != nil {
		if errors.Is(err, errAnswerSuperseded) {
			fmt.Fprintf(
				opts.Stdout,
				"REFUSED: the card was reopened since this approval was read; nothing ran\n",
			)
			return exitRefused
		}
		// ⚠️ FAIL CLOSED. The command may only run once the board has CONFIRMED the
		// answer was consumed; running without that confirmation risks the very
		// double-run this receipt exists to prevent.
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: could not confirm the answer was consumed (%v); nothing ran\n",
			err,
		)
		return exitStoreFailure
	}
	fmt.Fprintf(opts.Stdout, "APPROVED: %s -- %s\n", itemID, text)
	if onApprove != nil {
		onApprove()
	}
	rc, runErr := opts.Runner.Run(ctx, parsed.Cmd, parsed.Cwd)
	if runErr != nil {
		fmt.Fprintf(opts.Stdout, "FAILED: %v\n", runErr)
		return exitStoreFailure
	}
	fmt.Fprintf(opts.Stdout, "EXIT: %d\n", rc)
	return rc
}

// errAnswerSuperseded is the client's view of the store's ErrAnswerSuperseded:
// the card was reopened (its answer cleared) since this approval was read.
var errAnswerSuperseded = errors.New("answer superseded")

// errConditionalUnconfirmed means the board answered 2xx but did not confirm it
// honoured the conditional receipt — the shape an older board returns when it
// silently ignores `expected_answered_at`. Running on it would let that board
// settle a reopened card by item ID, so the helper fails closed.
var errConditionalUnconfirmed = errors.New("conditional receipt not confirmed")

// recordConsumed writes a `delivered` attempt under consumedCarrier, bound to
// the answer this invocation read, so the delivery trail says the answer reached
// the asking session even though this client typed nothing into a pane.
//
// ⚠️ The caller must NOT run the command on ANY error: errAnswerSuperseded means
// the card was reopened, and any other error means the consumption was not
// confirmed. Running without that confirmation risks the double-run this record
// prevents.
func recordConsumed(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID string,
	sessionID string,
) error {
	return recordApprovalAttempt(
		ctx,
		opts,
		item,
		itemID,
		pkg.DeliveredOutcome,
		"approved on the board; the command was handed to the executing session",
		sessionID,
	)
}

// recordApprovalAttempt writes this client's attempt for the card under the
// helper carrier, bound to the answer the attempt belongs to.
//
// ⚠️ The record's target is the ASKER (`item.ProducerID`), and the session
// running this helper goes in `executedBy`. This helper used to name itself as
// the target, so a card the operator answered and another session executed read
// `delivered` to that session and the asking session never appeared in its own
// card's trail — measured 2026-12-08 over a 7-day window: 8 of 4,127 answered
// cards misrouted, every one this carrier. `buildPushRequest` sets ProducerID and
// `LivenessRef: owner:<ProducerID>` to the same session, so the producer IS the
// session that asked.
func recordApprovalAttempt(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID string,
	outcome pkg.DeliveryOutcome,
	reason string,
	sessionID string,
) error {
	executedBy := strings.TrimSpace(sessionID)
	target := ""
	if item != nil {
		target = strings.TrimSpace(item.ProducerID.String())
	}
	// An item that carries no producer cannot name an asker, so the executor is
	// the only session the record can honestly name. It stays in `executedBy`
	// only when a target exists.
	if target == "" {
		target = executedBy
		executedBy = ""
	}
	var expected *libtime.DateTime
	if item != nil {
		expected = item.AnsweredAt
	}
	return opts.Store.RecordAttempt(
		ctx,
		pkg.ItemID(itemID),
		consumedCarrier,
		outcome,
		reason,
		target,
		executedBy,
		expected,
	)
}

// stopVersionRun reports a start the bound version stopped: a distinct token and
// exit code, the reason on the card record, and the citation cleared so the next
// run asks again for the new version.
func stopVersionRun(
	ctx context.Context,
	opts options,
	item *pkg.Item,
	itemID string,
	parsed parsedPayload,
	stop *versionStop,
	sessionID string,
) int {
	reason := stop.Reason()
	fmt.Fprintf(opts.Stdout, "%s: %s -- %s\n", stop.Token(), itemID, reason)
	// The card record says why it stopped, so the operator sees it on the board.
	if err := recordApprovalAttempt(
		ctx, opts, item, itemID, pkg.FailedOutcome, reason, sessionID,
	); err != nil {
		fmt.Fprintf(opts.Stderr, "WARNING: record version stop for %s failed: %v\n", itemID, err)
	}
	// A MOVED version changes the next payload (it binds the new version), so
	// the citation is cleared and the next run posts a fresh card; an
	// UNRESOLVED version leaves the payload identical, so the citation stays —
	// re-posting it would be a redundant re-raise the store suppresses.
	if stop.Err == nil {
		clearVersionCitation(ctx, opts, stateKey(parsed.Cmd, parsed.Cwd), itemID, reason)
	}
	return exitVersionMoved
}

// isDir reports whether path is an existing directory.
func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// clamp bounds value into [low, high].
func clamp(value, low, high time.Duration) time.Duration {
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}

// run executes one invocation and returns its exit code.
func run(ctx context.Context, opts options) int {
	if opts.ExpectOption != "" && opts.Resume == "" {
		fmt.Fprintln(opts.Stdout, "REFUSED: -expect-option requires -resume")
		return exitRefused
	}
	if (strings.TrimSpace(opts.VersionRepo) == "") != (strings.TrimSpace(opts.VersionRef) == "") {
		fmt.Fprintln(opts.Stdout, "REFUSED: -version-repo and -version-ref must be given together")
		return exitRefused
	}
	if strings.TrimSpace(opts.VersionPath) != "" && strings.TrimSpace(opts.VersionRepo) == "" {
		fmt.Fprintln(opts.Stdout, "REFUSED: -version-path needs -version-repo and -version-ref")
		return exitRefused
	}
	wait := clamp(opts.Wait, 0, maxWait)
	interval := opts.Interval
	if interval < minInterval {
		interval = minInterval
	}

	if opts.Resume != "" {
		return runResume(ctx, opts, wait, interval)
	}

	cmd := strings.TrimSpace(opts.Cmd)
	if cmd == "" || strings.ContainsRune(cmd, 0) {
		fmt.Fprintln(opts.Stdout, "REFUSED: --cmd must be a non-empty shell command")
		return exitRefused
	}
	if secretLeakRe.MatchString(cmd) {
		fmt.Fprintln(
			opts.Stdout,
			"REFUSED: this command prints Secret/ConfigMap values. That is not an approval gate — the output would land in the transcript — so the helper will not carry it. Read one non-secret field with -o jsonpath, or compare hashes.",
		)
		return exitRefused
	}
	cwd, err := filepath.Abs(opts.Cwd)
	if err != nil || !isDir(cwd) {
		fmt.Fprintf(opts.Stdout, "REFUSED: --cwd is not a directory: %s\n", opts.Cwd)
		return exitRefused
	}

	return runCommand(ctx, opts, cmd, cwd, wait, interval)
}

// runCommand posts the card (or resumes one), polls it, and runs the approved
// command. It is split out of run so each function stays within the repo's
// statement limit.
func runCommand(
	ctx context.Context,
	opts options,
	cmd, cwd string,
	wait, interval time.Duration,
) int {
	key := stateKey(cmd, cwd)
	record := loadState(opts.StateDir, key)

	if declinedAt, ok := withinDeclineCooldown(record); ok {
		fmt.Fprintf(
			opts.Stdout,
			"DECLINED: %s -- the operator declined this exact command at %s; not re-asking inside %dh\n",
			firstOr(record.ItemID, "?"),
			declinedAt,
			int(declineCooldown.Hours()),
		)
		return exitDeclined
	}

	// ⚠️ Bind the version before the consumed check and before posting: the
	// consumed fingerprint is the bound payload the card carries, and a version
	// that cannot be bound must not reach the operator as an unbound card.
	version, payload, bindErr := bindCardPayload(ctx, opts, cmd, cwd)
	if bindErr != nil {
		fmt.Fprintf(opts.Stdout, "FAILED: could not bind the version (%v); nothing ran\n", bindErr)
		return exitStoreFailure
	}

	if rc, stop := refuseConsumedReRun(ctx, opts, cmd, cwd, payload, record); stop {
		return rc
	}

	if record.UsedAt == "" && record.ItemID != "" {
		return resumeCitedCard(ctx, opts, key, cmd, cwd, record, wait, interval)
	}

	producerID := opts.SessionID
	if producerID == "" {
		fmt.Fprintln(
			opts.Stdout,
			"REFUSED: CLAUDE_CODE_SESSION_ID is unset, so the card could never be polled back by this session",
		)
		return exitRefused
	}

	// ⚠️ Record the waiting helper BEFORE posting the card: an operator answer can
	// land the instant the store accepts the post, and a helper_pid written after
	// Post leaves a window where the executor sees the answered card and runs it
	// while this helper also does. Fails closed: a helper that cannot take the
	// lock refuses to post rather than run unguarded.
	if err := markHelperWaiting(ctx, opts, key, ""); err != nil {
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: another helper is already waiting on this command's card (%v); nothing ran\n",
			err,
		)
		return exitRefused
	}
	item, err := opts.Store.Post(ctx, buildPushRequest(payload, key, producerID, opts.Clock))
	if err != nil {
		markHelperDone(ctx, opts, key, "", false)
		fmt.Fprintf(opts.Stdout, "FAILED: attention store unreachable (%v); nothing ran\n", err)
		return exitStoreFailure
	}
	itemID := item.ItemID.String()
	if itemID == "" {
		markHelperDone(ctx, opts, key, "", false)
		fmt.Fprintf(opts.Stdout, "FAILED: store returned no item id: %+v; nothing ran\n", item)
		return exitStoreFailure
	}
	// ⚠️ Load-modify-save, not a fresh struct: the consumed list must survive a
	// new post, or a re-run of an earlier payload would post a redundant twin.
	err = updateState(ctx, opts.StateDir, key, func(next *state) {
		next.ItemID = itemID
		next.Cmd = cmd
		next.Cwd = cwd
		next.Payload = payload
		next.BoundVersion = version.String()
		next.VersionStopped = ""
		next.UsedAt = ""
		next.DeclinedAt = ""
	})
	if err != nil {
		glog.Warningf("approve-run: save state for %s failed: %v", itemID, err)
	}
	fmt.Fprintf(opts.Stdout, "CARD: %s\n", itemID)

	return waitPostedCard(ctx, opts, key, itemID, cmd, payload, wait, interval)
}

// waitPostedCard waits on the posted card, runs the approved command, and
// records an operator decline's cooldown.
func waitPostedCard(
	ctx context.Context,
	opts options,
	key, itemID, cmd, payload string,
	wait, interval time.Duration,
) int {
	rc, pending := waitAndRun(ctx, opts, itemID, cmd, true, wait, interval, opts.SessionID, func() {
		markUsed(ctx, opts.StateDir, key, itemID, payload)
	})
	markHelperDone(ctx, opts, key, itemID, pending)
	// Only an OPERATOR decline starts the cooldown. A manager decline returns
	// exitManagerDeclined, so the worker's re-post to the operator is not
	// suppressed by a cooldown meant for the operator (SC4's decline split).
	if rc == exitDeclined {
		recordDecline(ctx, opts.StateDir, key, itemID)
	}
	return rc
}

// refuseConsumedReRun refuses a re-run whose key's answer was already consumed
// for this exact payload. It returns the exit code and true when the caller must
// stop.
//
// ⚠️ A key whose answer was already consumed must not post a fresh card. The
// store keeps a durable answered index, and closeRedundantReraises closes any
// later open item under the same dedup key and payload as a redundant_reraise —
// out of this helper's sight. Posting would therefore park the caller on a card
// the operator is never shown, for the whole poll timeout (measured 2026-12-04
// on card e5658a38).
//
// ⚠️ The comparison is against the CARD's own payload, read back from the store —
// not against a locally re-derived identity. The payload is what the store pairs
// with the dedup key, and it embeds --reason, so a re-run whose reason changed is
// a new ask the store leaves open and renders.
//
// ⚠️ A store ERROR fails closed, as runResume does: posting after a failed read
// could still succeed and would re-open exactly the stranding this removes. Only
// a card the store no longer holds falls through.
func refuseConsumedReRun(
	ctx context.Context,
	opts options,
	cmd, cwd, payload string,
	record state,
) (int, bool) {
	// The fingerprint is the BOUND payload the card carries (the version line
	// included), the same string markUsed records. A record written before the
	// version binding stored the UNBOUND renderPayload fingerprint, so both
	// fingerprints match: the guard must still refuse a command consumed before
	// the upgrade.
	fingerprints := consumedFingerprints(cmd, cwd, opts.Reason, payload)

	// ⚠️ The consumed list is checked FIRST, not only the card the record
	// currently cites: once a changed-reason invocation posts and runs a second
	// card, the record cites THAT card, and a re-run of the earlier payload would
	// otherwise post a twin the store still closes as redundant_reraise.
	for _, done := range record.Consumed {
		if matchesAnyFingerprint(fingerprints, done.Payload) {
			return refuseAlreadyConsumed(opts, done.ItemID, done.UsedAt), true
		}
	}

	// ⚠️ The evidence log is checked next, and this is the branch that survives a
	// clear. <key>.json is both the guard's state and its evidence, so the
	// documented way to force a fresh card — delete that file — destroys the only
	// in-record tombstone. The log is appended on every consumption and never
	// rewritten, so a key whose record was cleared still refuses, and says which
	// of the two states it is in, instead of silently treating the run as new.
	key := stateKey(cmd, cwd)
	if done, ok := findConsumedEvidenceAny(opts.StateDir, key, fingerprints); ok {
		if record.UsedAt == "" && record.ItemID == "" {
			return refuseClearedRecord(
				opts,
				consumedEvidencePath(opts.StateDir, key),
				done.ItemID,
				done.UsedAt,
			), true
		}
		return refuseAlreadyConsumed(opts, done.ItemID, done.UsedAt), true
	}

	// The cited card covers a record written before the consumed list existed.
	if record.UsedAt == "" || record.ItemID == "" {
		return 0, false
	}
	cited, getErr := opts.Store.Get(ctx, pkg.ItemID(record.ItemID))
	if errors.Is(getErr, pkg.ErrItemNotFound) {
		// ⚠️ A record whose used_at is set shows this key already ran, and the
		// card that proved it is gone. Refuse unless the record's stored payload
		// names a different ask — a changed --reason is a new ask and may post.
		if record.Payload != "" &&
			!matchesAnyFingerprint(fingerprints, payloadFingerprint(record.Payload)) {
			return 0, false
		}
		return refuseAlreadyConsumed(opts, record.ItemID, record.UsedAt), true
	}
	if getErr != nil {
		fmt.Fprintf(
			opts.Stdout,
			"FAILED: store returned an error for %s; nothing ran\n",
			record.ItemID,
		)
		return exitStoreFailure, true
	}
	if !matchesAnyFingerprint(fingerprints, payloadFingerprint(string(cited.Payload))) {
		return 0, false
	}
	return refuseAlreadyConsumed(opts, record.ItemID, record.UsedAt), true
}

// consumedFingerprints returns the bound payload's fingerprint and, when it
// differs, the legacy unbound renderPayload fingerprint, so a record written
// before the version binding still matches.
func consumedFingerprints(cmd, cwd, reason, payload string) []string {
	fingerprints := []string{payloadFingerprint(payload)}
	if legacy := renderPayload(cmd, cwd, reason); legacy != payload {
		fingerprints = append(fingerprints, payloadFingerprint(legacy))
	}
	return fingerprints
}

// matchesAnyFingerprint reports whether candidate equals any of fingerprints.
func matchesAnyFingerprint(fingerprints []string, candidate string) bool {
	for _, fingerprint := range fingerprints {
		if candidate == fingerprint {
			return true
		}
	}
	return false
}

// findConsumedEvidenceAny looks for any of fingerprints in the key's evidence
// log.
func findConsumedEvidenceAny(
	dir, key string,
	fingerprints []string,
) (consumedRecord, bool) {
	for _, fingerprint := range fingerprints {
		if done, ok := findConsumedEvidence(dir, key, fingerprint); ok {
			return done, true
		}
	}
	return consumedRecord{}, false
}

// resumeCitedCard resumes the card a key's state record cites, after confirming
// the store still holds it. A record outlives the card it cites (the store
// prunes, the record persists); resuming a missing card used to print
// CARD: (resumed) and then FAILED: no such item, wedging the key in both
// directions with no path forward.
func resumeCitedCard(
	ctx context.Context,
	opts options,
	key, cmd, cwd string,
	record state,
	wait, interval time.Duration,
) int {
	itemID := record.ItemID
	cited, getErr := opts.Store.Get(ctx, pkg.ItemID(itemID))
	if getErr != nil {
		if errors.Is(getErr, pkg.ErrItemNotFound) {
			return refuseVanishedCitation(opts, itemID)
		}
		fmt.Fprintf(opts.Stdout, "FAILED: attention store unreachable (%v); nothing ran\n", getErr)
		return exitStoreFailure
	}
	fmt.Fprintf(opts.Stdout, "CARD: %s (resumed)\n", itemID)
	resumedPayload := record.Payload
	if resumedPayload == "" && cited != nil {
		// The cited card's own payload is what the operator approved, so the
		// consumed fingerprint names the same string the next bind computes.
		resumedPayload = string(cited.Payload)
	}
	if resumedPayload == "" {
		resumedPayload = renderPayload(cmd, cwd, opts.Reason)
	}
	if err := markHelperWaiting(ctx, opts, key, itemID); err != nil {
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: another helper is already waiting on this command's card (%v); nothing ran\n",
			err,
		)
		return exitRefused
	}
	rc, pending := waitAndRun(ctx, opts, itemID, cmd, true, wait, interval, opts.SessionID, func() {
		markUsed(ctx, opts.StateDir, key, itemID, resumedPayload)
	})
	markHelperDone(ctx, opts, key, itemID, pending)
	return rc
}

// refuseVanishedCitation prints the refusal for a state record citing a card the
// store no longer holds, and names the recovery: the key is sha256(cwd + NUL +
// cmd), so a different --cwd is a fresh key and posts a fresh card. It never
// offers deleting the record — that is the guard's evidence — and it never
// re-posts automatically: a vanished card could have been answered `run it`
// before it left the store, and a record showing an executed answer is refused
// as already consumed instead.
func refuseVanishedCitation(opts options, itemID string) int {
	fmt.Fprintf(
		opts.Stdout,
		"REFUSED: the state record for this command cites card %s, which the attention store no longer holds; nothing ran. The key is sha256(cwd + NUL + cmd), so re-running the same command in the same cwd keeps resuming that missing card. To ask again, run from a different --cwd: a different cwd is a fresh key and posts a fresh card. The record stays as the guard's evidence; nothing ran\n",
		itemID,
	)
	return exitRefused
}

// refuseAlreadyConsumed prints the refusal for an already-consumed answer and
// returns exitRefused.
func refuseAlreadyConsumed(opts options, itemID, usedAt string) int {
	fmt.Fprintf(
		opts.Stdout,
		"REFUSED: %s was already consumed at %s — the approved command ran, or its answer was consumed before it started; re-running would post a card the store closes as a redundant re-raise. To run it again, cite the answer: -resume %s -expect-option '%s'; nothing ran\n",
		itemID,
		usedAt,
		itemID,
		approveLabel,
	)
	return exitRefused
}

// refuseClearedRecord prints the refusal for a key whose state record is gone but
// whose consumed evidence survives it. Without this branch a cleared record and a
// key that never ran printed identically, so the helper could not tell the
// operator which one it was looking at.
func refuseClearedRecord(opts options, evidencePath, itemID, usedAt string) int {
	fmt.Fprintf(
		opts.Stdout,
		"REFUSED: this key has no state record — it was cleared — but the consumed evidence at %s records this payload as already run at %s on card %s; a cleared record is not a key that never ran. To run it again, cite the answer: -resume %s -expect-option '%s'; nothing ran\n",
		evidencePath,
		usedAt,
		itemID,
		itemID,
		approveLabel,
	)
	return exitRefused
}

// withinDeclineCooldown reports whether a key's last decline is still inside the
// cooldown, and when it happened.
func withinDeclineCooldown(record state) (string, bool) {
	declinedAt, ok := parseISO(record.DeclinedAt)
	if !ok || time.Since(declinedAt) >= declineCooldown {
		return "", false
	}
	return record.DeclinedAt, true
}

// recordDecline records that the operator declined this exact command.
func recordDecline(ctx context.Context, dir, key, itemID string) {
	err := updateState(ctx, dir, key, func(record *state) {
		record.ItemID = itemID
		record.DeclinedAt = nowISO(time.Now())
	})
	if err != nil {
		glog.Warningf("approve-run: record decline for %s failed: %v", itemID, err)
	}
}

// runResume waits on a card already posted, validating any citation before
// anything runs.
func runResume(ctx context.Context, opts options, wait, interval time.Duration) int {
	itemID := opts.Resume
	if !isStoreItemID(itemID) {
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: %q is not a store item id — one is %d hex characters, and this is %d.\n",
			itemID,
			storeItemIDLen,
			len(itemID),
		)
		return exitRefused
	}
	cited, err := opts.Store.Get(ctx, pkg.ItemID(itemID))
	if err != nil {
		if errors.Is(err, pkg.ErrItemNotFound) {
			fmt.Fprintf(
				opts.Stdout,
				"REFUSED: citation %s resolves to no store item; nothing ran\n",
				itemID,
			)
			return exitRefused
		}
		fmt.Fprintf(opts.Stdout, "FAILED: store returned an error for %s; nothing ran\n", itemID)
		return exitStoreFailure
	}
	if opts.ExpectOption != "" {
		outcome, text := citationVerdict(cited, opts.ExpectOption)
		switch outcome {
		case "approved":
		case "declined":
			if text != opts.ExpectOption {
				return refuseCitation(opts, itemID, cited, "mismatch", text)
			}
			return declinedExit(opts, itemID, cited)
		default:
			return refuseCitation(opts, itemID, cited, outcome, text)
		}
	}
	fmt.Fprintf(opts.Stdout, "CARD: %s (resumed)\n", itemID)
	key := resumeKeyForCitation(opts, itemID, cited)
	var onApprove func()
	if key != "" {
		onApprove = func() { markUsed(ctx, opts.StateDir, key, itemID, string(cited.Payload)) }
		if err := markHelperWaiting(ctx, opts, key, itemID); err != nil {
			fmt.Fprintf(
				opts.Stdout,
				"REFUSED: another helper is already waiting on this command's card (%v); nothing ran\n",
				err,
			)
			return exitRefused
		}
	}
	expect := strings.TrimSpace(opts.Cmd)
	rc, pending := waitAndRun(
		ctx,
		opts,
		itemID,
		expect,
		expect != "",
		wait,
		interval,
		opts.SessionID,
		onApprove,
	)
	if key != "" {
		markHelperDone(ctx, opts, key, itemID, pending)
	}
	return rc
}

// resumeKeyForCitation resolves the key whose state record belongs to the cited
// card: the record citing it, the key derived from the card's payload, or — for
// a prose payload (not the helper's fenced block) — the key derived from the
// invocation's own -cmd / -cwd, the same command citedCommand will run. Without
// it a `-resume` of such a card would wait with no helper lock, and the executor
// would not see that a helper is waiting.
func resumeKeyForCitation(opts options, itemID string, cited *pkg.Item) string {
	if key := resumeStateKey(opts.StateDir, itemID, cited); key != "" {
		return key
	}
	cmd := strings.TrimSpace(opts.Cmd)
	if cmd == "" {
		return ""
	}
	cwd, err := filepath.Abs(opts.Cwd)
	if err != nil || !isDir(cwd) {
		return ""
	}
	return stateKey(cmd, cwd)
}

// resumeStateKey resolves the key whose state record belongs to the cited card:
// the record already citing it, or — when no record exists yet — the key
// derived from the card's own payload. Without the derived key a `-resume` of a
// card the helper did not post (or whose record was cleared) would wait with no
// helper_pid on record, and the executor would not see that a helper is
// waiting.
func resumeStateKey(dir, itemID string, cited *pkg.Item) string {
	if key := stateKeyForItem(dir, itemID); key != "" {
		return key
	}
	parsed, ok := parsePayload(string(cited.Payload))
	if !ok || parsed.Cmd == "" || parsed.Cwd == "" {
		return ""
	}
	return stateKey(parsed.Cmd, parsed.Cwd)
}

// declinedExit reports a cited card the operator answered with a decline — the
// same way waitAndRun reports a declined card: DECLINED, nothing ran.
func declinedExit(opts options, itemID string, cited *pkg.Item) int {
	if managerDecline(cited) {
		fmt.Fprintf(
			opts.Stdout,
			"DECLINED (manager): %s -- nothing ran; no operator cooldown applied\n",
			itemID,
		)
		return exitManagerDeclined
	}
	fmt.Fprintf(opts.Stdout, "DECLINED: %s -- nothing ran\n", itemID)
	return exitDeclined
}

// refuseCitation prints the refusal for a cited card whose answer cannot
// release, and returns the refusal exit code.
//
// A genuinely unanswered card (state open, no answer) prints `is open, not
// ANSWERED`; a card in an answered state whose answer carries no readable
// option label names what the refusal read — state, answer and the expected
// option — so the two cases cannot be mistaken for each other.
func refuseCitation(opts options, itemID string, cited *pkg.Item, outcome, text string) int {
	switch outcome {
	case "mismatch", "declined":
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: citation %s answered %q, expected %q; nothing ran\n",
			itemID,
			text,
			opts.ExpectOption,
		)
	case "hidden":
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: citation %s is hidden, not ANSWERED; nothing ran\n",
			itemID,
		)
	case "open":
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: citation %s is open, not ANSWERED; nothing ran\n",
			itemID,
		)
	default:
		state := ""
		if cited != nil {
			state = string(cited.State)
		}
		fmt.Fprintf(
			opts.Stdout,
			"REFUSED: citation %s is answered but its answer is unreadable (state: %s, answer: %s), expected %q; nothing ran\n",
			itemID,
			state,
			answerReading(cited),
			opts.ExpectOption,
		)
	}
	return exitRefused
}

// citedCommand resolves the command for a cited card whose payload is not an
// approve payload.
//
// A card posted by another producer — an attention-ask.py ask whose options are
// `approve` / `not now` — carries its command as prose, not in the fenced block
// renderPayload writes. The caller supplies -cmd and -cwd; the payload must name
// that exact command as its FIRST backtick span, so a payload that mentions
// several backticked spans can only release the one the operator read first,
// and the string that runs is still the one the operator read on the card. A
// payload that does not name it, or an invocation with no -cmd, runs nothing.
func citedCommand(item *pkg.Item, opts options) (parsedPayload, bool) {
	cmd := strings.TrimSpace(opts.Cmd)
	if cmd == "" {
		return parsedPayload{}, false
	}
	if firstBacktickSpan(string(item.Payload)) != cmd {
		return parsedPayload{}, false
	}
	cwd, err := filepath.Abs(opts.Cwd)
	if err != nil || !isDir(cwd) {
		return parsedPayload{}, false
	}
	return parsedPayload{Cmd: cmd, Cwd: cwd}, true
}

// firstBacktickSpan returns the text of the first `...` span in payload, or ""
// when the payload carries none.
func firstBacktickSpan(payload string) string {
	start := strings.Index(payload, "`")
	if start < 0 {
		return ""
	}
	rest := payload[start+1:]
	end := strings.Index(rest, "`")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

// firstOr returns value, or fallback when value is empty.
func firstOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// storeURL resolves the store base URL, honouring the Python's env names first.
func storeURL() string {
	for _, name := range []string{"ATTENTION_STORE_URL", "ATTENTION_BOARD_URL"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return "http://localhost:18080"
}

// stateDir resolves the state directory, defaulting under ~/.claude/state.
func stateDir() string {
	if value := strings.TrimSpace(os.Getenv("APPROVE_RUN_STATE_DIR")); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".command-approval"
	}
	return filepath.Join(home, ".claude", "state", "command-approval")
}

// main parses flags and runs one invocation.
func main() {
	if version.PrintIfRequested(os.Stdout, os.Args[1:]) {
		return
	}
	flags := flag.NewFlagSet("approve-run", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() {
		fmt.Fprint(flags.Output(), usageText)
		fmt.Fprintln(flags.Output(), "Flags:")
		flags.PrintDefaults()
	}
	cmd := flags.String("cmd", "", "the exact shell command to run")
	reason := flags.String("reason", "", "why it is gated; shown above the command")
	cwd := flags.String("cwd", "", "working directory (default: current)")
	wait := flags.Duration("wait", defaultWait, "seconds to wait for the answer")
	interval := flags.Duration("interval", defaultInterval, "poll interval")
	resume := flags.String("resume", "", "wait on a card already posted")
	expect := flags.String(
		"expect-option",
		"",
		"the option the cited card must already have been answered with (-resume only)",
	)
	executor := flags.Bool(
		"executor",
		false,
		"run as the resident executor: scan the store for approve-run cards answered after the helper's wait elapsed and run them",
	)
	versionRepo := flags.String(
		"version-repo",
		"",
		"bind a remote version instead of the cwd checkout: the repo URL, path or owner/name (e.g. bborbe/nuke)",
	)
	versionRef := flags.String(
		"version-ref",
		"",
		"the remote branch or tag the command's code comes from (-version-repo only)",
	)
	versionPath := flags.String(
		"version-path",
		"",
		"optional path inside the remote repo the command uses (-version-repo only)",
	)
	if err := flags.Parse(os.Args[1:]); err != nil {
		os.Exit(exitRefused)
	}
	workingDir := *cwd
	if workingDir == "" {
		workingDir, _ = os.Getwd()
	}
	opts := options{
		Cmd:          *cmd,
		Reason:       *reason,
		Cwd:          workingDir,
		Wait:         *wait,
		Interval:     *interval,
		Resume:       *resume,
		ExpectOption: *expect,
		SessionID:    strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID")),
		StateDir:     stateDir(),
		VersionRepo:  *versionRepo,
		VersionRef:   *versionRef,
		VersionPath:  *versionPath,
		Stdout:       os.Stdout,
		Stderr:       os.Stderr,
		Store: newHTTPStoreClient(
			storeURL(),
			os.Getenv("ATTENTION_STORE_TOKEN"),
			httpTimeout,
		),
		Runner: execRunner{stdout: os.Stdout, stderr: os.Stderr},
		Clock:  realClock{},
	}
	if *executor {
		os.Exit(runExecutor(context.Background(), opts, *interval))
	}
	os.Exit(run(context.Background(), opts))
}

// Compile-time guards: the concrete types must satisfy their interfaces.
var (
	_ Clock       = realClock{}
	_ storeClient = (*httpStoreClient)(nil)
)
