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
	"github.com/bborbe/attention-controller/pkg/factory"
)

// managerWakeFleetOption builds the wake job's Fleet Manager registry option.
//
// ⚠️ The directory is `~/.claude/state/worker-manager`, a SIBLING of the
// attention state dir, never `<stateDir>/worker-manager`. `stateDir` is
// `~/.claude/state/attention`, so joining `worker-manager` onto it names a
// directory that does not exist — the registry is then always empty,
// `isFleetManager` is always false, and the unowned class is DROPPED for every
// goal-resolved manager instead of being routed. That is the opposite of the
// intent and completely silent, which is why the path is resolved from home here
// rather than from a caller's state dir.
//
// ⚠️ An unresolvable home returns the nil-resolver option, which keeps the
// pre-change behaviour: every manager keeps the unowned class.
// fleetManagerRegistryOrNil builds the Fleet Manager registry the ingest sink
// shares with the wake job. A plain-tab Fleet Manager writes no ledger row, so
// the registry is the only evidence the sink has for it; a nil registry simply
// drops that fallback and leaves the ledger as the sole source.
func fleetManagerRegistryOrNil() pkg.FleetManagerRegistry {
	home, err := os.UserHomeDir()
	if err != nil {
		glog.Warningf("resolve home dir for fleet registry failed: %v", err)
		return nil
	}
	return pkg.NewFleetManagerRegistry(
		pkg.DefaultWorkerManagerDir(home),
		libtime.NewCurrentDateTime(),
	)
}

// attentionWrapperClient builds the ONE wrapper client the settle arm, the
// delivery arms and the ingest sink share.
//
// ⚠️ Three consumers reach the same wrapper over the same base URL: the settle
// arm answers an open gate, the delivery arms carry a finished answer, and the
// ingest sink probes for a permission card's gate id. Two clients would be two
// timeout policies and two places for the URL to be read differently.
//
// It lives beside main.go rather than in it because main.go sits at the
// file-length limit (the revive file-length-limit of 2000), and this wiring
// decision belongs beside its own rationale.
func (a *application) attentionWrapperClient() pkg.ClaudeWrapperClient {
	return pkg.NewClaudeWrapperClient(a.AttentionWrapperURL)
}

// attentionSink builds the ingest sink both consumers share and registers the
// context-crossing job with the same producer-kind resolver. It lives here, not
// in main.go, so main.go's line budget (the revive file-length-limit of 2000)
// does not carry the resolver wiring.
func (a *application) attentionSink(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	sessionLedger pkg.SessionLedgerStore,
	liveness pkg.SessionLivenessChecker,
	stateDir string,
	contextDir string,
	wrapper pkg.ClaudeWrapperClient,
	sessionRecords pkg.SessionRecordStore,
	sessionRecordWindow libtime.Duration,
	transcripts pkg.TranscriptReader,
) pkg.EventIngestSink {
	fleet := fleetManagerRegistryOrNil()
	sink := factory.CreateEventIngestSink(
		store, sessionLedger, stateDir, fleet,
		pkg.WithEventIngestGateProber(wrapper),
		pkg.WithEventIngestSessionRecordReader(sessionRecords),
		// The same freshness window the reconciler reads: a live record that
		// still names the question open keeps a SupersededByNewItem close from
		// ending the card.
		pkg.WithEventIngestSessionRecordProjector(
			pkg.NewSessionRecordProjector(libtime.NewCurrentDateTime(), sessionRecordWindow),
		),
		pkg.WithEventIngestTranscriptLocator(transcripts),
		pkg.WithEventIngestPermissionDecider(
			pkg.NewPermissionDecisionLog("", libtime.NewCurrentDateTime()),
		),
	)
	a.addContextCrossingJob(
		ctx, runner, store, sessionLedger, fleet, liveness, stateDir, contextDir,
	)
	return sink
}

// managerWakeOptions is the wake job's whole option set, assembled here rather
// than in main.go so main.go stays under the repo's 2000-line revive limit.
//
// ⚠️ liveness is the SAME checker the store prunes through. With
// `session-liveness=off` it is the AlwaysLive checker, whose every verdict is
// live, so the orphaned-park reaper closes nothing there — the intended
// behaviour, not a gap.
func (a *application) managerWakeOptions(
	ctx context.Context,
	stateDir, transcriptRoot string,
	heartbeats pkg.SessionHeartbeatStore,
	sessionRecords pkg.SessionRecordStore,
	tasks pkg.TaskIndex,
	liveness pkg.SessionLivenessChecker,
) []pkg.ManagerWakeOption {
	return []pkg.ManagerWakeOption{
		a.managerWakeTranscriptOption(
			ctx, stateDir, transcriptRoot, heartbeats, sessionRecords,
		),
		// ⚠️ The denied handler rides along: master's helper builds this
		// GoalScope, and dropping the option here would leave the seam
		// present in name only on this call site.
		pkg.WithManagerWakeGoalScope(pkg.NewGoalScope(ctx, a.vaultPages(), tasks)),
		managerWakeFleetOption(),
		pkg.WithManagerWakeLiveness(liveness),
	}
}

func managerWakeFleetOption() pkg.ManagerWakeOption {
	home, err := os.UserHomeDir()
	if err != nil {
		glog.Warningf("resolve home dir for fleet registry failed: %v", err)
		return pkg.WithManagerWakeFleetRegistry(nil)
	}
	return pkg.WithManagerWakeFleetRegistry(
		pkg.NewFleetManagerRegistry(
			pkg.DefaultWorkerManagerDir(home),
			libtime.NewCurrentDateTime(),
		),
	)
}

// managerWakeTranscriptOption builds the wake job's transcript-and-registry
// option.
//
// ⚠️ The sessions directory is resolved the same way createSessionLivenessChecker
// resolves it. An unresolvable home directory returns the no-op option (a nil
// source disables the arm) rather than failing startup: a host with no registry
// has nothing for the second source to read, and the store arm still runs.
//
// ⚠️ It lives beside main.go rather than in it because main.go sits at the
// file-length limit, and the wiring decision belongs beside its own rationale.
func (a *application) managerWakeTranscriptOption(
	ctx context.Context,
	stateDir, transcriptRoot string,
	heartbeats pkg.SessionHeartbeatStore,
	sessionRecords pkg.SessionRecordStore,
) pkg.ManagerWakeOption {
	sessionsDir := a.SessionsDir
	if sessionsDir == "" {
		resolved, err := defaultSessionsDir(ctx)
		if err != nil {
			glog.Warningf("resolve sessions dir failed: %v", err)
			return pkg.WithManagerWakeTranscriptSource(nil, nil)
		}
		sessionsDir = resolved
	}
	return pkg.WithManagerWakeTranscriptSource(
		pkg.NewManagerTranscriptSource(
			sessionsDir,
			heartbeats,
			pkg.NewTranscriptReaderWithStatCache(transcriptRoot, libtime.NewCurrentDateTime()),
			libtime.NewCurrentDateTime(),
			pkg.WithManagerTranscriptSourceSessionRecords(sessionRecords),
		),
		pkg.NewManagerGateTracker(stateDir, libtime.NewCurrentDateTime()),
	)
}

// attentionWatcherDirs resolves the three directories the ported jobs read.
//
// ⚠️ Each falls back to its own default rather than sharing one: the event logs,
// the statusline context files and the transcripts have different owners and
// different lifetimes, so a bad setting must fail the job that reads it and not
// the other two.
func (a *application) attentionWatcherDirs(ctx context.Context) (string, string, string, error) {
	stateDir := a.AttentionStateDir
	if stateDir == "" {
		resolved, err := defaultAttentionStateDir(ctx)
		if err != nil {
			return "", "", "", errors.Wrap(ctx, err, "resolve attention state dir failed")
		}
		stateDir = resolved
	}
	contextDir := a.AttentionContextDir
	if contextDir == "" {
		resolved, err := defaultAttentionContextDir(ctx)
		if err != nil {
			return "", "", "", errors.Wrap(ctx, err, "resolve attention context dir failed")
		}
		contextDir = resolved
	}
	transcriptRoot, err := defaultTranscriptRoot(ctx)
	if err != nil {
		return "", "", "", errors.Wrap(ctx, err, "resolve transcript root failed")
	}
	return stateDir, contextDir, transcriptRoot, nil
}

// addContextCrossingJob registers the context-crossing detector.
//
// ⚠️ Its book lives under the attention state dir, not the context-state dir:
// the statusline owns the latter, and its files are the readings this job judges
// rather than a place this job writes.
func (a *application) addContextCrossingJob(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	sessionLedger pkg.SessionLedgerStore,
	fleet pkg.FleetManagerRegistry,
	liveness pkg.SessionLivenessChecker,
	stateDir string,
	contextDir string,
) {
	runner.Add(ctx, pkg.NewContextCrossingJob(
		contextDir,
		factory.CreateContextCrossingSink(store, sessionLedger, fleet),
		liveness,
		pkg.ContextCrossingTokens,
		pkg.ContextCrossingInterval,
		filepath.Join(stateDir, pkg.ContextCrossingBookFileName),
	).Run)
}
