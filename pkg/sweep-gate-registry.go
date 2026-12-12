// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// SweepGateRegistryRecord is one live session as claude-wrapper reports it in
// `~/.claude/sessions/<pid>.json`.
type SweepGateRegistryRecord struct {
	PID    int
	Status string
	Name   string
	// Alive is whether the recorded pid still exists. The registry is pruned on
	// exit, so a live pid is a positive signal — but a MISSING record proves
	// nothing, because a headless worker has none.
	Alive bool
}

// SweepGateRegistry is the session registry keyed by session id.
type SweepGateRegistry map[string]SweepGateRegistryRecord

// SweepGateRegistryDir is where claude-wrapper writes its session records.
func SweepGateRegistryDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "sessions")
}

// SweepGateReadRegistry reads every session record in dir.
//
// ⚠️ An unreadable file is skipped, never fatal: one torn record must not blind
// the whole pass. An unreadable DIRECTORY yields an empty registry, which the
// liveness rule then treats as "no registry signal" — the headless case, not an
// error.
func SweepGateReadRegistry(dir string) SweepGateRegistry {
	out := SweepGateRegistry{}
	if dir == "" {
		return out
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var record struct {
			SessionID string `json:"sessionId"`
			PID       int    `json:"pid"`
			Status    string `json:"status"`
			Name      string `json:"name"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			continue
		}
		if record.SessionID == "" {
			continue
		}
		out[record.SessionID] = SweepGateRegistryRecord{
			PID:    record.PID,
			Status: record.Status,
			Name:   record.Name,
			Alive:  sweepGatePIDAlive(record.PID),
		}
	}
	return out
}

// sweepGatePIDAlive reports whether pid exists.
//
// ⚠️ `EPERM` means the process exists but is not ours — that is ALIVE, not dead.
// Reading it as dead would report a live worker as gone, which is the direction
// that invites a second writer onto the task.
func sweepGatePIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return err == syscall.EPERM
}

// SweepGateHeartbeatTTLSeconds is how fresh a heartbeat stamp must be to count as
// live.
const SweepGateHeartbeatTTLSeconds = 60

// SweepGateHeartbeatDir is where the supervisor writes per-session heartbeat
// stamps, honouring the same two environment variables the script reads.
func SweepGateHeartbeatDir() string {
	if dir := os.Getenv("SUPERVISOR_HEARTBEAT_DIR"); dir != "" {
		return dir
	}
	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		stateHome = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(stateHome, "claude-supervisor", "live")
}

// SweepGateHeartbeatLive reports whether one session's heartbeat stamp is fresh,
// and whether the stamp could be read at all.
//
// ⚠️ The verdict is the stamp's AGE against the TTL, never the file's existence.
// A server killed with `kill -9` never clears its stamps, so a file that exists
// but has stopped being refreshed is a DEAD worker — reading existence would
// report a live worker for exactly the case the store exists to catch.
//
// The two results are returned separately because "could not read" is not "not
// live": folding an I/O error into a confident negative turns a transient failure
// into a verdict. The classifier's liveness rule treats both as not-live, so no
// caller in this package depends on the distinction today — but collapsing it
// here would make the second caller that does depend on it impossible to write.
func SweepGateHeartbeatLive(dir string, sid string, now time.Time) (live bool, readable bool) {
	if dir == "" || sid == "" {
		return false, false
	}
	info, err := os.Stat(filepath.Join(dir, sid+".json"))
	if err != nil {
		if os.IsNotExist(err) {
			return false, true
		}
		return false, false
	}
	return now.Sub(info.ModTime()) < SweepGateHeartbeatTTLSeconds*time.Second, true
}
