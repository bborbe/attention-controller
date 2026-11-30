// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"

	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// managerHoldSink wraps sink so a manager-answerable gate is held off the board
// until its owner manager answers it or the hold window runs out, and returns
// the book the release arm drains.
//
// It is its own function rather than inline in addAttentionWatcherJobs so that
// function stays under the length limit, and this file keeps the wiring beside
// its own rationale instead of in the 2000-line main.go.
func (a *application) managerHoldSink(
	ctx context.Context,
	sink pkg.EventIngestSink,
	liveness pkg.SessionLivenessChecker,
	tasks pkg.TaskIndex,
) (pkg.EventIngestSink, pkg.ManagerHoldBook) {
	holdBook := pkg.NewManagerHoldBook()
	sessionsDir := a.SessionsDir
	if sessionsDir == "" {
		if resolved, err := defaultSessionsDir(ctx); err != nil {
			glog.Warningf("resolve sessions dir failed: %v", err)
		} else {
			sessionsDir = resolved
		}
	}
	// ⚠️ A nil classifier (no permission-tier script on this host) makes every
	// `permission` gate fail-open — never held — which is SC3's "never hold a
	// gate whose tier you cannot determine". A host with claude-supervisor
	// installed gets the real classifier.
	var permissionTier pkg.PermissionTierClassifier
	if path := pkg.ResolveRoutineBashClassifier(a.AttentionRoutineBashClassifier); path != "" {
		permissionTier = pkg.NewPermissionTierClassifier(
			pkg.RoutineBashClassifierInterpreter,
			[]string{"-I"},
			path,
			pkg.RoutineBashClassifierTimeout,
		)
	}
	return pkg.NewHoldEventSink(
		sink,
		holdBook,
		tasks,
		liveness,
		pkg.NewSessionNamesFunc(sessionsDir),
		permissionTier,
		libtime.NewCurrentDateTime(),
	), holdBook
}

// addReleaseExpiredHoldsJob registers the arm that drains the hold book: a gate
// still held when its window runs out is posted to the board, so a held card
// nobody answered is never lost.
func (a *application) addReleaseExpiredHoldsJob(
	ctx context.Context,
	runner run.ConcurrentRunner,
	book pkg.ManagerHoldBook,
	sink pkg.EventIngestSink,
	liveness pkg.SessionLivenessChecker,
) {
	runner.Add(ctx, pkg.NewReleaseExpiredHoldsJob(
		book,
		sink,
		liveness,
		pkg.ManagerHoldWindow,
		pkg.ManagerHoldReleaseInterval,
		libtime.NewCurrentDateTime(),
	).Run)
}
