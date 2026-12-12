// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "time"

// SweepGateGateFeed reports whether one session holds an unanswered gate.
//
// ⚠️ It is an interface rather than a file reader on purpose. The script merged
// three sources — the attention store, the per-session event log and the legacy
// needs snapshots — because it ran as a separate process and could not reach the
// store any other way. This package runs INSIDE the store, so the faithful
// equivalent is a query against the local items, not a re-read of the store's own
// files. Keeping it behind an interface makes that adapter a one-file concern and
// keeps the liveness rule testable without a store.
type SweepGateGateFeed interface {
	// HasOpenGate reports whether the session has a raised, unanswered gate.
	HasOpenGate(sessionID string) bool
}

// SweepGateLivenessOf is live / parked / none for one session id, from the
// registry PLUS the heartbeat.
//
// The registry answers for every session that holds a socket — every interactive
// one — and the heartbeat answers for the headless workers it structurally cannot
// see. Neither substitutes for the other.
func SweepGateLivenessOf(
	sid string,
	registry SweepGateRegistry,
	feed SweepGateGateFeed,
	heartbeatDir string,
	now time.Time,
) SweepGateLiveness {
	if sid == "" {
		return SweepGateLivenessNone
	}
	record, found := registry[sid]
	if !found || !record.Alive {
		// ⚠️ The headless case, and the reason this is not an immediate none. A
		// headless worker has no registry record at all, so "absent from the
		// registry" would answer "no session" for a worker that was mid-turn. A
		// fresh heartbeat is the only thing that can tell a live headless worker
		// from an absent session here.
		live, _ := SweepGateHeartbeatLive(heartbeatDir, sid, now)
		if !live {
			return SweepGateLivenessNone
		}
		if sweepGateHasGate(feed, sid) {
			return SweepGateLivenessParked
		}
		return SweepGateLivenessLive
	}
	if sweepGateHasGate(feed, sid) || record.Status == "waiting" {
		return SweepGateLivenessParked
	}
	return SweepGateLivenessLive
}

// SweepGateLivenessOfSet is the row's verdict over its WHOLE id set, not just the
// current owner.
//
// The reader probes every id the row records and takes live on ANY of them, so
// precedence is live > parked > none — a dead `claude_session_id` cannot mask a
// live `metrics_sessions` id.
func SweepGateLivenessOfSet(
	ids []string,
	registry SweepGateRegistry,
	feed SweepGateGateFeed,
	heartbeatDir string,
	now time.Time,
) SweepGateLiveness {
	live, parked := false, false
	for _, sid := range ids {
		switch SweepGateLivenessOf(sid, registry, feed, heartbeatDir, now) {
		case SweepGateLivenessLive:
			live = true
		case SweepGateLivenessParked:
			parked = true
		}
	}
	if live {
		return SweepGateLivenessLive
	}
	if parked {
		return SweepGateLivenessParked
	}
	return SweepGateLivenessNone
}

// SweepGateEnrichLiveness sets each row's Liveness from its whole id set.
func SweepGateEnrichLiveness(
	tracked []*SweepGateTask,
	registry SweepGateRegistry,
	feed SweepGateGateFeed,
	heartbeatDir string,
	now time.Time,
) {
	for _, task := range tracked {
		if task == nil {
			continue
		}
		task.Liveness = SweepGateLivenessOfSet(
			task.SessionIDs, registry, feed, heartbeatDir, now,
		)
	}
}

// sweepGateHasGate is the nil-safe feed probe: a nil feed holds no gates, which is
// the same answer an empty one gives.
func sweepGateHasGate(feed SweepGateGateFeed, sid string) bool {
	if feed == nil {
		return false
	}
	return feed.HasOpenGate(sid)
}
