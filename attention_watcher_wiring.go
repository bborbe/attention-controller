// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"path/filepath"

	"github.com/bborbe/errors"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// addSessionRecordComparisonJob registers the record comparison.
//
// ⚠️ It is registered beside the attention-watcher jobs because the wrapper
// client is built there: a second `attentionWrapperClient()` call would be a
// fourth consumer with its own client, which is exactly what that one client
// exists to prevent. It reads all four stores and the wrapper, and writes
// nothing but its two metrics.
func (a *application) addSessionRecordComparisonJob(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	sessionRecords pkg.SessionRecordStore,
	heartbeats pkg.SessionHeartbeatStore,
	sessionLedger pkg.SessionLedgerStore,
	wrapper pkg.ClaudeWrapperClient,
	sessionRecordComparison pkg.SessionRecordComparisonMetrics,
	sessionRecordWindow libtime.Duration,
) {
	runner.Add(ctx, pkg.NewSessionRecordComparisonJob(
		sessionRecords,
		heartbeats,
		sessionLedger,
		store,
		wrapper,
		sessionRecordComparison,
		libtime.NewCurrentDateTime(),
		sessionRecordWindow,
		pkg.SessionRecordComparisonDefaultInterval,
	))
}

// addEventIngestAndPruneJobs registers the two jobs that keep the event files
// bounded: the pruner retires old files and the ingester forwards new ones.
func (a *application) addEventIngestAndPruneJobs(
	ctx context.Context,
	runner run.ConcurrentRunner,
	stateDir string,
	sink pkg.EventIngestSink,
) {
	runner.Add(ctx, pkg.NewEventPruneJob(
		stateDir,
		pkg.EventPruneRetain,
		pkg.EventPruneInterval,
		libtime.NewCurrentDateTime(),
	).Run)
	runner.Add(ctx, pkg.NewEventIngestJob(
		stateDir,
		sink,
		// The class-3 filter: a closer naming a task the vault already finished is
		// consumed instead of raising a card. It reads the same single vault root the
		// task index reads, and fails open — an unreadable vault suppresses nothing.
		pkg.NewFinishedTaskFilter(pkg.NewCompletedTaskSource(
			vaultapi.NewClient(a.VaultAPIURL, a.VaultAPISecret),
			vaultName(a.VaultDir, a.VaultName),
		)),
		pkg.EventIngestInterval,
	).Run)
}

// logAttentionWatcherRegistration records which arms this process registered.
//
// ⚠️ It answers ONLY "which arms are wired", never that one ran. A build proves
// the constructors compile, not that the runner starts them — and a registered
// arm still does nothing until something gives it work. The evidence that an
// arm ran is its own effect line, produced on the live service where there are
// items and panes.
func (a *application) logAttentionWatcherRegistration() {
	glog.V(2).Infof(
		"job=attention-watcher action=registered arms=prune,ingest,deliver,menu,headless,crossing,wake,compact-trio settle=%t",
		a.AttentionWrapperURL != "",
	)
}

// defaultAttentionContextDir resolves ~/.claude/state/context, the directory the
// statusline publishes one context-state file per session into.
func defaultAttentionContextDir(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve home dir failed")
	}
	return filepath.Join(home, ".claude", "state", "context"), nil
}

// defaultTranscriptRoot resolves ~/.claude/projects, the directory Claude Code
// writes session transcripts into.
func defaultTranscriptRoot(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(ctx, err, "resolve home dir failed")
	}
	return filepath.Join(home, ".claude", "projects"), nil
}
