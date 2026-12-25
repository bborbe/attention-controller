// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"

	"github.com/bborbe/errors"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// reportBacklogIfRequested runs the READ-ONLY failed-backlog report once at
// startup when -report-backlog is set: one `item=<id> disposition=<redeliver|skip>`
// line per failed backlog item on stdout, re-arming nothing and writing
// nothing to the store. It lives beside main.go (not in it) because main.go is
// held to a 2000-line revive limit.
func (a *application) reportBacklogIfRequested(
	ctx context.Context,
	store pkg.AttentionStore,
) error {
	if !a.ReportBacklog {
		return nil
	}
	reported, err := store.ReportBacklog(ctx, os.Stdout)
	if err != nil {
		return errors.Wrap(ctx, err, "report backlog failed")
	}
	glog.Infof("job=report-backlog action=done items=%d", reported)
	return nil
}

// runBacklogReporters runs the startup backlog steps in order: the reconcile
// pass (-reconcile-backlog), then the read-only report (-report-backlog). One
// call site keeps createStoreDeps under its funlen bound.
func (a *application) runBacklogReporters(
	ctx context.Context,
	store pkg.AttentionStore,
) error {
	if err := a.reconcileBacklogIfRequested(ctx, store); err != nil {
		return errors.Wrap(ctx, err, "run reconcile backlog failed")
	}
	if err := a.reportBacklogIfRequested(ctx, store); err != nil {
		return errors.Wrap(ctx, err, "run report backlog failed")
	}
	return nil
}
