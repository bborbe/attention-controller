// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "time"

// SweepGateStuckSeconds is how long a task may sit unmoved before it is stuck.
const SweepGateStuckSeconds = 30 * 60

// SweepGateBusy is one row's busy clock, persisted across ticks under the task's
// name.
//
// ⚠️ The clock exists because the registry reports a session's CURRENT status but
// not how long it has held it. Busy-duration is therefore observed across ticks,
// and a Progress write resets it — which is what keeps a working worker off the
// ⚠️ row.
type SweepGateBusy struct {
	Since    time.Time
	Progress string
}

// SweepGateIdleStuck is the second branch of the stuck rule: idle past the
// threshold, in `execution`, holding an open box.
//
// Four gates, all required. The idle duration is the task page's own change
// instant, because a write to the page is precisely what makes it changed.
// When the task has a log file, the duration is the log file's change instant
// (LogChangedAt) instead — a worker that logs to its log file never writes the
// page, so the page's change instant would age the idle signal.
//
// ⚠️ The parked guard is the one WAITING carrier this function can see; it is here
// so this body matches the plugin's `manager-predispatch.py`, which carries the
// same guard. The other carriers are handled downstream.
func SweepGateIdleStuck(task *SweepGateTask, now time.Time) bool {
	if task == nil {
		return false
	}
	if task.Liveness == SweepGateLivenessParked {
		return false
	}
	if task.Phase != "execution" {
		return false
	}
	if SweepGateOpenBoxCount(task.Met) < 1 {
		return false
	}
	changedAt := task.UpdatedAt
	if task.HasLog {
		changedAt = task.LogChangedAt
	}
	if changedAt.IsZero() {
		// No readable change instant is no age to measure — never an ancient page.
		return false
	}
	return now.Sub(changedAt) >= SweepGateStuckSeconds*time.Second
}

// SweepGateApplyStuck sets each row's Stuck flag and returns the busy map to
// persist for the next tick.
//
// ⚠️ Both branches of the stuck rule, not just the busy one:
//
//	(a) busy > ~30 min — the session is continuously busy AND the task's
//	    `# Progress` section has not moved.
//	(b) idle > ~30 min in `phase: execution` with an open box — see
//	    SweepGateIdleStuck. It carries no persisted clock, because its duration is
//	    an absolute instant rather than a span to observe.
//
// The branches are disjoint — (b) is reached only when the session is not busy —
// so no row can be flagged by both.
func SweepGateApplyStuck(
	tracked []*SweepGateTask,
	registry SweepGateRegistry,
	prevBusy map[string]SweepGateBusy,
	now time.Time,
) map[string]SweepGateBusy {
	newBusy := make(map[string]SweepGateBusy, len(tracked))
	for _, task := range tracked {
		if task == nil {
			continue
		}
		record, found := registry[task.Session]
		busy := found && record.Alive && record.Status == "busy"
		if !busy {
			task.Stuck = SweepGateIdleStuck(task, now)
			continue
		}
		previous, hasPrevious := prevBusy[task.Name]
		if hasPrevious && previous.Progress == task.ProgressHash {
			since := previous.Since
			if since.IsZero() {
				since = now
			}
			task.Stuck = now.Sub(since) >= SweepGateStuckSeconds*time.Second
			newBusy[task.Name] = SweepGateBusy{Since: since, Progress: task.ProgressHash}
			continue
		}
		task.Stuck = false
		newBusy[task.Name] = SweepGateBusy{Since: now, Progress: task.ProgressHash}
	}
	return newBusy
}
