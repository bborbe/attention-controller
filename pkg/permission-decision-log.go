// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/attnlog"
)

// EventIngestPermissionDecider reports whether the wrapper's permissions log
// already records a decision for a permission prompt.
//
// ⚠️ It is consulted ONLY after the wrapper probe answered OK and held no park
// for this ask. A probe that is unreachable or failed learns nothing, and a
// card is never dropped on it: the wrapper may still be about to park the
// prompt, or a queued prompt may still be waiting behind another park.
type EventIngestPermissionDecider interface {
	// Decided reports whether a permission prompt was already decided by the
	// wrapper (policy, manager, store, timeout or standing grant) at or after
	// its ask and, when notBefore is non-zero, at or after that instant (the
	// close of the previous identical prompt, so a stale row from that earlier
	// ask cannot suppress this one).
	Decided(ctx context.Context, record EventIngestRecord, notBefore time.Time) bool
}

// PermissionLogEnv names the wrapper's permissions log, the same variable the
// supervisor writes under (`claude-supervisor` `pkg/permissions_log.go`).
const PermissionLogEnv = "SUPERVISOR_PERMISSION_LOG"

// permissionDecisionTailBytes is how much of the permissions log is read on
// first use. The log grows to hundreds of megabytes over a day, and the only
// rows that can matter are recent ones (an ask is at most gateAskLag old while
// its bind is retried), so the reader tails instead of loading the file.
const permissionDecisionTailBytes = 8 << 20

// permissionDecisionRetention bounds how long a parsed decision row is kept in
// memory. A row older than this cannot belong to a prompt whose card is still
// being created: the bind only waits for asks younger than gateAskLag.
const permissionDecisionRetention = time.Hour

// permissionDecisionAskSkew is how far BEFORE the recorded ask a decision row
// may sit and still belong to that ask.
//
// ⚠️ It is the hook-write lag, not gateAskSkew: the wrapper's permission tool
// decides before the PermissionRequest hook process writes its event line, so
// the recorded ask ts trails the decision. Measured over 262 policy-decided
// rows (2026-12-23..25): worst -0.987 s, median -0.065 s. gateAskSkew (5 s)
// was the park-registration window and let a stale row from an earlier
// identical ask suppress a live prompt.
const permissionDecisionAskSkew = 2 * time.Second

// permissionDecisionRow is one line of `permissions.jsonl`, narrowed to the
// fields the join reads. The log is written by claude-supervisor; the key set is
// its `PermissionRecord` (see `pkg/permissions_log.go`).
type permissionDecisionRow struct {
	TS       string  `json:"ts"`
	Agent    string  `json:"agent"`
	Tool     string  `json:"tool"`
	Key      string  `json:"key"`
	Decision *string `json:"decision"`
}

// NewPermissionDecisionLog creates a reader over the wrapper's permissions log.
//
// An empty path resolves SUPERVISOR_PERMISSION_LOG, then the supervisor's
// default path under the user state directory (`XDG_STATE_HOME`, else
// `.local/state`) — `claude-supervisor/permissions.jsonl`. A missing or
// unreadable file answers "not decided" — the fail-closed direction that keeps
// the card rather than dropping a real decision.
func NewPermissionDecisionLog(
	path string,
	clock libtime.CurrentDateTimeGetter,
) EventIngestPermissionDecider {
	if path == "" {
		path = permissionLogPathFromEnv()
	}
	if clock == nil {
		clock = libtime.NewCurrentDateTime()
	}
	return &permissionDecisionLog{path: path, clock: clock}
}

// permissionLogPathFromEnv resolves the supervisor's default permissions log.
func permissionLogPathFromEnv() string {
	if path := strings.TrimSpace(os.Getenv(PermissionLogEnv)); path != "" {
		return expandHomePath(path)
	}
	stateDir := os.Getenv("XDG_STATE_HOME")
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		stateDir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(stateDir, "claude-supervisor", "permissions.jsonl")
}

// expandHomePath expands a leading `~` in a configured path.
func expandHomePath(path string) string {
	if !strings.HasPrefix(path, "~") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if len(path) == 1 {
		return home
	}
	return filepath.Join(home, path[1:])
}

// permissionDecisionLog tails the permissions JSONL file and answers whether a
// decision row matches a permission event.
type permissionDecisionLog struct {
	path  string
	clock libtime.CurrentDateTimeGetter

	mu      sync.Mutex
	seeded  bool
	offset  int64
	rows    []permissionDecisionRow
	lastErr string
}

// Decided reports whether the permissions log already records a decision for
// this permission event. notBefore, when non-zero, is the close of the previous
// identical prompt: a row older than it belongs to that earlier ask and never
// matches.
func (l *permissionDecisionLog) Decided(
	ctx context.Context,
	record EventIngestRecord,
	notBefore time.Time,
) bool {
	if l.path == "" || record.Kind != "permission" || record.SessionID == "" ||
		record.TS == nil || record.ItemID == "" {
		return false
	}
	if err := l.refresh(); err != nil {
		// Best effort: an unreadable log must never drop a card. Log once per
		// distinct error so a missing file on a non-supervisor host stays quiet.
		l.mu.Lock()
		message := err.Error()
		quiet := message == l.lastErr
		l.lastErr = message
		l.mu.Unlock()
		if !quiet {
			glog.V(2).Infof(
				"job=attention-watcher action=permission_log_read path=%s error=%v",
				l.path,
				err,
			)
		}
		return false
	}
	ask := time.Unix(0, int64(*record.TS*float64(time.Second)))
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.rows {
		if permissionDecisionMatches(l.rows[i], record, ask, notBefore) {
			return true
		}
	}
	return false
}

// refresh reads the bytes appended since the last read and parses complete
// lines. On first use it starts from the tail of the file.
func (l *permissionDecisionLog) refresh() error {
	file, err := os.Open(l.path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.seeded {
		l.seeded = true
		l.offset = size - permissionDecisionTailBytes
		if l.offset < 0 {
			l.offset = 0
		}
	}
	if size < l.offset {
		// The log was truncated or replaced; start over from the tail, never
		// from byte zero of a file that can be hundreds of megabytes.
		l.offset = size - permissionDecisionTailBytes
		if l.offset < 0 {
			l.offset = 0
		}
		l.rows = nil
	}
	if size == l.offset {
		return nil
	}
	if _, err := file.Seek(l.offset, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(file, size-l.offset))
	if err != nil {
		return err
	}
	lastNewline := bytes.LastIndexByte(data, '\n')
	if lastNewline < 0 {
		// Only a partial line so far; keep the offset and retry next call.
		return nil
	}
	chunk := data[:lastNewline+1]
	l.offset += int64(len(chunk))
	for _, line := range bytes.Split(chunk, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var row permissionDecisionRow
		if err := json.Unmarshal(line, &row); err != nil {
			continue
		}
		l.rows = append(l.rows, row)
	}
	l.prune()
	return nil
}

// prune drops rows that cannot match a prompt whose card is still being
// created, keeping the in-memory set bounded.
func (l *permissionDecisionLog) prune() {
	cutoff := l.clock.Now().Time().Add(-permissionDecisionRetention)
	kept := l.rows[:0]
	for _, row := range l.rows {
		ts, err := time.Parse(time.RFC3339Nano, row.TS)
		if err != nil || ts.Before(cutoff) {
			continue
		}
		kept = append(kept, row)
	}
	l.rows = kept
}

// permissionDecisionMatches reports whether one permissions-log row is the
// decision of this permission event.
//
// ⚠️ The join is an EXACT identity, never a prefix: the raw detail is rebuilt
// from the row's tool and key and proven against the event's own item id, which
// is the sha256 of the WHOLE scrubbed detail (so a cut command, and a command
// masked differently, still prove). A row whose decision is null is an
// escalation, not a decision, and never matches.
func permissionDecisionMatches(
	row permissionDecisionRow,
	record EventIngestRecord,
	ask time.Time,
	notBefore time.Time,
) bool {
	if row.Decision == nil || *row.Decision == "" {
		return false
	}
	if row.Agent != record.SessionID || row.Tool == "" {
		return false
	}
	ts, err := time.Parse(time.RFC3339Nano, row.TS)
	if err != nil {
		return false
	}
	if ts.Before(ask.Add(-permissionDecisionAskSkew)) {
		return false
	}
	// ⚠️ A row recorded before the previous identical prompt closed belongs to
	// that earlier ask, not this one — never suppress on it.
	if !notBefore.IsZero() && ts.Before(notBefore) {
		return false
	}
	rawDetail := row.Tool + ": " + row.Key
	_, ok := attnlog.FullDetailForItem(record.ItemID, record.SessionID, "permission", rawDetail)
	return ok
}
