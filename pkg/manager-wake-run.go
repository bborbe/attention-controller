// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// This file is the wake job's loop: the tick and change-signal cadence and the
// per-pass error boundary. It sits beside `manager-wake-job.go` because that
// file is at the repository's 2000-line ceiling and this is a coherent unit.

// managerWakeMinPassInterval is the minimum gap between two change-triggered
// wake passes. The attention store is written many times a second by the
// ingest and answer paths, and every write signals the notifier; measured
// 2026-12-20 over 300 passes, 132 gaps between passes were under one second
// and most re-read the same unchanged state. A signal arriving inside the floor
// schedules one deferred pass at the floor's edge rather than running at once.
const managerWakeMinPassInterval = time.Second

// Run runs a pass on every change signal and every tick until cancellation.
func (j *managerWakeJob) Run(ctx context.Context) error {
	if j.interval <= 0 {
		return errors.Errorf(ctx, "manager wake interval must be positive")
	}
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	changes, unsubscribe := j.notifier.Subscribe()
	defer unsubscribe()
	var lastPass time.Time
	var deferredC <-chan time.Time
	deferred := time.NewTimer(time.Hour)
	if !deferred.Stop() {
		<-deferred.C
	}
	defer deferred.Stop()
	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("manager wake job stopped")
			return nil
		case <-ticker.C:
			j.runPass(ctx)
			lastPass = j.currentDateTimeGetter.Now().Time()
			if deferredC != nil {
				deferred.Stop()
				deferredC = nil
			}
		case <-changes:
			// A store write is the news; the tick is only the backstop for a
			// signal that was coalesced or lost.
			now := j.currentDateTimeGetter.Now().Time()
			if lastPass.IsZero() || now.Sub(lastPass) >= managerWakeMinPassInterval {
				j.runPass(ctx)
				lastPass = j.currentDateTimeGetter.Now().Time()
			} else if deferredC == nil {
				deferred.Reset(managerWakeMinPassInterval - now.Sub(lastPass))
				deferredC = deferred.C
			}
		case <-deferredC:
			deferredC = nil
			j.runPass(ctx)
			lastPass = j.currentDateTimeGetter.Now().Time()
		}
	}
}

// runPass runs one pass, logging rather than returning: a failed pass costs one
// interval, and taking the job down for it would leave every manager unwoken.
func (j *managerWakeJob) runPass(ctx context.Context) {
	if err := j.WakeOnce(ctx); err != nil {
		glog.Warningf("job=manager-wake action=cycle_error error=%v", err)
	}
}
