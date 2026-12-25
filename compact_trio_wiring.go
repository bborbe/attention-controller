// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"path/filepath"

	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg"
)

// newAutoCompactBook builds the ONE auto-compact book the crossing job and the
// compact trio job share.
//
// ⚠️ One instance, two consumers: the crossing job enqueues a session and clears
// it on re-arm, the compact trio job advances the pending ones. Two instances
// would be two maps over one file, each clobbering the other's entries.
func newAutoCompactBook(stateDir string) *pkg.AutoCompactBook {
	return pkg.NewAutoCompactBook(filepath.Join(stateDir, pkg.AutoCompactBookFileName))
}

// registerCompactTrio builds the shared auto-compact book, adds the compact
// trio job to the runner, and returns the book the crossing job also writes.
//
// ⚠️ It lives here rather than inline in `addAttentionWatcherJobs` for a
// mechanical reason with a real cost: that function sits at the linter's length
// bound and `main.go` at the file-length limit, so a registration added inline
// fails the build's own lint rather than the review. The rationale belongs
// beside the job in `pkg/compact-trio.go`; this file only wires it.
//
// It shares the delivery arm's carrier and writer, so a send inherits the same
// tty re-proof, composer gate and separate text/Enter.
func (a *application) registerCompactTrio(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	carrier pkg.PaneCarrierAndLocator,
	writer pkg.PaneTextWriter,
	transcriptRoot string,
	sessionRecords pkg.SessionRecordStore,
	sessionRecordWindow libtime.Duration,
	tasks pkg.TaskIndex,
	liveness pkg.SessionLivenessChecker,
	stateDir string,
) *pkg.AutoCompactBook {
	autoBook := newAutoCompactBook(stateDir)
	runner.Add(ctx, pkg.NewCompactTrioJob(
		store,
		carrier,
		writer,
		pkg.NewTranscriptReader(transcriptRoot),
		pkg.CompactTrioInterval,
		libtime.NewCurrentDateTime(),
		pkg.WithCompactTrioAutoBook(autoBook),
		pkg.WithCompactTrioSessionRecords(
			sessionRecords,
			pkg.NewSessionRecordProjector(libtime.NewCurrentDateTime(), sessionRecordWindow),
		),
		pkg.WithCompactTrioFailureNotifier(
			pkg.NewStoreAutoCompactFailureNotifier(
				store, pkg.NewGoalScope(ctx, a.vaultPages(), tasks), liveness,
			),
		),
	).Run)
	return autoBook
}
