// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// The two constants ManagerHoldWindow is derived from, kept separate so the
// derivation is re-readable rather than a bare number.
const (
	// ManagerRoundMedianSeconds is the measured median manager round-to-round gap
	// — the SC2 producer's value. Source: scripts/manager-liveness.py over 126
	// subjects with ≥4 arms on 2026-11-30: median 1029 s, p25 959 s, p75 1895 s.
	ManagerRoundMedianSeconds = 1029
	// ParkWindowSeconds is how long a parked worker prompt waits for an answer.
	// Source: claude-supervisor hooks/hooks.json ("timeout": 590) — the Go
	// permission-answer hook. ⚠️ NOT permission-answer-poll.py (DEFAULT_TIMEOUT =
	// 540): that script was deleted 2026-11-20 in f93a1784 and is absent from
	// origin/master, so citing it would be a measurement of a file that no longer
	// runs.
	ParkWindowSeconds = 590
	// ParkWindowMarginSeconds is the headroom kept below the park window so the
	// operator's answer can still reach the worker before its prompt times out —
	// the same 60 s the harness keeps between 540 and its 600 s hook default.
	ParkWindowMarginSeconds = 60
)

// ManagerHoldWindow is how long a manager-tier gate is held before it is posted
// anyway.
//
// ⚠️ It is a delay, never a filter. A gate whose manager never answers is
// posted at the end of the window; the alternative — dropping it — would trade
// a slow card for a lost one.
//
// ⚠️ It is min(measured median round, park window − margin), NOT the median
// alone. A card held 1029 s while its worker's prompt died at 590 s can never be
// answered — that is a delay that turns a live question into a lost one. 530 s
// here is the park-window term; the 1029 s median is the upper bound it is
// min'd against.
var ManagerHoldWindow = minHoldWindow(
	ManagerRoundMedianSeconds*time.Second,
	(ParkWindowSeconds-ParkWindowMarginSeconds)*time.Second,
)

// minHoldWindow returns the smaller of two durations — the explicit min the
// ManagerHoldWindow derivation names.
func minHoldWindow(a, b time.Duration) time.Duration {
	if b < a {
		return b
	}
	return a
}

// ManagerHoldReleaseInterval is how often the release arm checks the book.
const ManagerHoldReleaseInterval = 10 * time.Second

// ReleaseExpiredHoldsJob posts held gates whose window ran out and drops the
// ones whose session is gone.
//
// It is the in-process replacement for the Python watcher's
// `release_expired_holds` arm. The book it drains is filled by the ingest: a
// gate that belongs to a manager is held instead of pushed, so the manager's
// own prompt can be answered before the board shows a second copy of it.
type ReleaseExpiredHoldsJob interface {
	// Run releases until the context is cancelled.
	Run(ctx context.Context) error

	// ReleaseOnce runs one pass. It is a seam so a spec can drive a pass
	// deterministically instead of racing a ticker.
	ReleaseOnce(ctx context.Context) error
}

// NewReleaseExpiredHoldsJob creates the release arm.
func NewReleaseExpiredHoldsJob(
	book ManagerHoldBook,
	sink EventIngestSink,
	liveness SessionLivenessChecker,
	window time.Duration,
	interval time.Duration,
	now libtime.CurrentDateTimeGetter,
) ReleaseExpiredHoldsJob {
	return &releaseExpiredHoldsJob{
		book:     book,
		sink:     sink,
		liveness: liveness,
		window:   window,
		interval: interval,
		now:      now,
	}
}

type releaseExpiredHoldsJob struct {
	book     ManagerHoldBook
	sink     EventIngestSink
	liveness SessionLivenessChecker
	window   time.Duration
	interval time.Duration
	now      libtime.CurrentDateTimeGetter
}

// Run releases until the context is cancelled.
func (j *releaseExpiredHoldsJob) Run(ctx context.Context) error {
	if j.interval <= 0 {
		return errors.Errorf(ctx, "hold release interval must be positive")
	}
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("hold release stopped")
			return nil
		case <-ticker.C:
			if err := j.ReleaseOnce(ctx); err != nil {
				glog.Warningf("job=attention-watcher action=release_error error=%v", err)
			}
		}
	}
}

// ReleaseOnce posts every hold whose window expired and whose session is live.
func (j *releaseExpiredHoldsJob) ReleaseOnce(ctx context.Context) error {
	if j.window <= 0 {
		return errors.Errorf(ctx, "hold window must be positive")
	}
	now := j.now.Now().Time()
	expired := j.book.Expired(now, j.window)
	opened, dropped := 0, 0
	for _, hold := range expired {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if !j.liveness.IsLive(ctx, hold.Record.SessionID) {
			// The session exited before the hand-off expired: there is nobody
			// left to answer, so the hold is dropped rather than posted.
			j.book.Take(hold.Record.ItemID)
			glog.V(2).Infof(
				"job=attention-watcher action=unhold item=%s manager=%s reason=session-gone",
				hold.Record.ItemID,
				hold.Manager,
			)
			dropped++
			continue
		}
		if err := j.sink.Open(ctx, hold.Record); err != nil {
			// The hold stays in the book, so the next pass retries it rather
			// than losing the gate to a transient store failure.
			return errors.Wrapf(ctx, err, "release %s failed", hold.Record.ItemID)
		}
		j.book.Take(hold.Record.ItemID)
		glog.V(2).Infof(
			"job=attention-watcher action=release item=%s manager=%s",
			hold.Record.ItemID,
			hold.Manager,
		)
		opened++
	}
	if len(expired) > 0 {
		glog.Infof(
			"job=attention-watcher action=release files=%d opened=%d dropped=%d",
			len(expired),
			opened,
			dropped,
		)
	}
	return nil
}

// Compile-time guard: the job must satisfy its own interface.
var _ ReleaseExpiredHoldsJob = (*releaseExpiredHoldsJob)(nil)
