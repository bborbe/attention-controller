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

// StageDeltaBackfillRetryInterval is how long the backfill job waits after a
// failed run before it tries again.
const StageDeltaBackfillRetryInterval = time.Minute

//counterfeiter:generate -o ../mocks/stage-delta-backfiller.go --fake-name StageDeltaBackfiller . StageDeltaBackfiller

// StageDeltaBackfiller is the one store method the backfill job needs.
type StageDeltaBackfiller interface {
	BackfillStageDeltaObservations(
		ctx context.Context,
		onBatch func(StageDeltaBackfillResult) error,
	) (StageDeltaBackfillResult, error)
}

// NewStageDeltaBackfillJob builds the boot job that fills the stage-delta
// records once per store.
//
// ⚠️ It exists so the fill never runs on a read path. It used to run inside the
// first Prometheus scrape as one write transaction, which held the store's only
// write lock for 22 minutes on the live board (2026-12-06). The job runs the
// batched fill at boot; the collector reports nothing until the marker is set.
func NewStageDeltaBackfillJob(
	store StageDeltaBackfiller,
	currentDateTime libtime.CurrentDateTimeGetter,
	retryInterval time.Duration,
) StageDeltaBackfillJob {
	return &stageDeltaBackfillJob{
		store:           store,
		currentDateTime: currentDateTime,
		retryInterval:   retryInterval,
	}
}

//counterfeiter:generate -o ../mocks/stage-delta-backfill-job.go --fake-name StageDeltaBackfillJob . StageDeltaBackfillJob

// StageDeltaBackfillJob runs the stage-delta backfill until it completes.
type StageDeltaBackfillJob interface {
	// Run fills the records and returns nil once the marker is set or the
	// context ends.
	//
	// ⚠️ A failed run is logged and RETRIED, never returned: the job shares the
	// process's concurrent runner, which cancels every sibling on the first
	// error, and a derived metric must not take the board down with it.
	Run(ctx context.Context) error
}

type stageDeltaBackfillJob struct {
	store           StageDeltaBackfiller
	currentDateTime libtime.CurrentDateTimeGetter
	retryInterval   time.Duration
}

func (j *stageDeltaBackfillJob) Run(ctx context.Context) error {
	if j.retryInterval <= 0 {
		return errors.Errorf(ctx, "stage-delta backfill retry interval must be positive")
	}
	for {
		started := j.currentDateTime.Now()
		result, err := j.store.BackfillStageDeltaObservations(ctx, nil)
		if err == nil {
			j.logDone(result, started)
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
		glog.Warningf(
			"job=stage-delta-backfill action=retry rows=%d batches=%d error=%v",
			result.Rows, result.Batches, err,
		)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(j.retryInterval):
		}
	}
}

// logDone reports the finished run once; an already-built store logs a skip.
func (j *stageDeltaBackfillJob) logDone(
	result StageDeltaBackfillResult,
	started libtime.DateTime,
) {
	if result.AlreadyBuilt {
		glog.V(2).Infof("job=stage-delta-backfill action=skip reason=already-built")
		return
	}
	glog.V(2).Infof(
		"job=stage-delta-backfill action=done rows=%d batches=%d duration=%s",
		result.Rows, result.Batches,
		j.currentDateTime.Now().Time().Sub(started.Time()),
	)
}
