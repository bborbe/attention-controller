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
	// operator's answer can still reach the worker before its prompt times out.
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
		book:          book,
		sink:          sink,
		liveness:      liveness,
		window:        window,
		interval:      interval,
		now:           now,
		pendingRetire: map[string]ManagerHold{},
	}
}

type releaseExpiredHoldsJob struct {
	book     ManagerHoldBook
	sink     EventIngestSink
	liveness SessionLivenessChecker
	window   time.Duration
	interval time.Duration
	now      libtime.CurrentDateTimeGetter
	// pendingRetire holds gates whose post landed but whose retire close failed.
	// It is the retry half of "the poster retires what it just posted": a
	// transient store fault must not leave a ghost card the manager answered.
	// It is touched only by ReleaseOnce, which Run drives from one goroutine.
	pendingRetire map[string]ManagerHold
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
//
// ⚠️ Each hold is CLAIMED before it is posted and FINISHED after, never listed
// by a snapshot. The claim removes it under the lock and the finish reports a
// Close that landed during the post, so neither failure mode survives:
//
//   - Lost card — a post that fails after the claim puts the hold back with
//     Restore, so the gate is retried rather than dropped.
//   - Ghost card — a Close that lands after the claim is recorded by MarkClosed;
//     the poster sees it with FinishClaim and retires the card it just posted.
func (j *releaseExpiredHoldsJob) ReleaseOnce(ctx context.Context) error {
	if j.window <= 0 {
		return errors.Errorf(ctx, "hold window must be positive")
	}
	j.drainRetires(ctx)
	now := j.now.Now().Time()
	opened, dropped, retired := 0, 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		hold, claimed, err := j.book.Claim(ctx, now, j.window)
		if err != nil {
			return err
		}
		if !claimed {
			break
		}
		outcome, err := j.releaseOne(ctx, hold)
		if err != nil {
			return err
		}
		switch outcome {
		case releasePosted:
			opened++
		case releaseDropped:
			dropped++
		case releaseRetired:
			retired++
		}
	}
	if opened+dropped+retired > 0 {
		glog.Infof(
			"job=attention-watcher action=release opened=%d dropped=%d retired=%d",
			opened,
			dropped,
			retired,
		)
	}
	return nil
}

// releaseOutcome is what one claimed hold's release did.
type releaseOutcome int

const (
	releasePosted releaseOutcome = iota
	releaseDropped
	releaseRetired
)

// releaseOne posts, drops or retires ONE claimed hold, returning what it did.
func (j *releaseExpiredHoldsJob) releaseOne(
	ctx context.Context,
	hold ManagerHold,
) (releaseOutcome, error) {
	if !j.liveness.IsLive(ctx, hold.Record.SessionID) {
		// The session exited before the hand-off expired: there is nobody left to
		// answer, so the hold is dropped rather than posted.
		if _, err := j.book.FinishClaim(ctx, hold.Record.ItemID); err != nil {
			return 0, err
		}
		glog.V(2).Infof(
			"job=attention-watcher action=unhold item=%s manager=%s reason=session-gone",
			hold.Record.ItemID,
			hold.Manager,
		)
		return releaseDropped, nil
	}
	if j.book.WasClosed(hold.Record.ItemID) {
		// A close landed between the claim and the post: the manager already
		// answered, so the gate is never shown.
		if _, err := j.book.FinishClaim(ctx, hold.Record.ItemID); err != nil {
			return 0, err
		}
		glog.V(2).Infof(
			"job=attention-watcher action=unhold item=%s manager=%s reason=closed-before-post",
			hold.Record.ItemID,
			hold.Manager,
		)
		return releaseRetired, nil
	}
	if err := j.sink.Open(ctx, hold.Record); err != nil {
		// The hold goes back in the book, so the next pass retries it rather than
		// losing the gate to a transient store failure.
		if restoreErr := j.book.Restore(ctx, hold); restoreErr != nil {
			glog.Warningf(
				"job=attention-watcher action=restore_error item=%s error=%v",
				hold.Record.ItemID,
				restoreErr,
			)
		}
		return 0, errors.Wrapf(ctx, err, "release %s failed", hold.Record.ItemID)
	}
	closed, err := j.book.FinishClaim(ctx, hold.Record.ItemID)
	if err != nil {
		return 0, err
	}
	if closed {
		// A close landed while the post was in flight: retire what was just
		// posted, so the operator does not keep a card the manager answered.
		j.retire(ctx, hold)
		return releaseRetired, nil
	}
	return releasePosted, nil
}

// retire closes a card the release arm just posted because its gate closed
// during the post. A failed close is queued and retried on the next pass: the
// post already landed, so leaving the card open is a ghost the manager answered.
func (j *releaseExpiredHoldsJob) retire(ctx context.Context, hold ManagerHold) {
	closeRecord := hold.Record
	closeRecord.Open = false
	if err := j.sink.Close(ctx, closeRecord); err != nil {
		j.pendingRetire[hold.Record.ItemID] = hold
		glog.Warningf(
			"job=attention-watcher action=retire_error item=%s error=%v",
			hold.Record.ItemID,
			err,
		)
		return
	}
	glog.V(2).Infof(
		"job=attention-watcher action=retire item=%s manager=%s",
		hold.Record.ItemID,
		hold.Manager,
	)
}

// drainRetires retries the retire closes that failed on an earlier pass.
func (j *releaseExpiredHoldsJob) drainRetires(ctx context.Context) {
	for itemID, hold := range j.pendingRetire {
		if err := ctx.Err(); err != nil {
			return
		}
		closeRecord := hold.Record
		closeRecord.Open = false
		if err := j.sink.Close(ctx, closeRecord); err != nil {
			glog.V(2).Infof(
				"job=attention-watcher action=retire_retry_error item=%s error=%v",
				itemID,
				err,
			)
			continue
		}
		delete(j.pendingRetire, itemID)
		glog.V(2).Infof("job=attention-watcher action=retire_retry item=%s", itemID)
	}
}

// Compile-time guard: the job must satisfy its own interface.
var _ ReleaseExpiredHoldsJob = (*releaseExpiredHoldsJob)(nil)
