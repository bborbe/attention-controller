// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"time"

	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg"
)

// addAttentionWatcherDeliveryJob registers the answer-delivery arm: the one job
// that carries an answered card toward its session.
//
// ⚠️ It is a function rather than an inline call because addAttentionWatcherJobs
// sits at the linter's length bound, and the registration's argument list is the
// part that grows.
//
// ⚠️ `interval` is a parameter, not `AttentionWatcherDeliveryInterval` inline, so
// a probe can tick faster than the fleet's 2 s: the e2e specs wait on a 1 s
// Eventually, and a 2 s arm would settle after every one of them gave up.
func addAttentionWatcherDeliveryJob(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	carrier pkg.PaneCarrier,
	headless pkg.HeadlessAnswerDeliverer,
	signaller pkg.AnsweredSignaller,
	claims pkg.ClaimStore,
	transcripts pkg.TranscriptReader,
	interval time.Duration,
	notifier pkg.AttentionChangeNotifier,
	waker *pkg.AttentionDeliveryWaker,
) {
	job := pkg.NewAttentionWatcherJob(
		store,
		carrier,
		headless,
		interval,
		libtime.NewCurrentDateTime(),
		pkg.WithAttentionWatcherSignaller(signaller),
		pkg.WithAttentionWatcherClaims(claims),
		pkg.WithAttentionWatcherTranscripts(transcripts),
		pkg.WithAttentionWatcherNotifier(notifier),
	)
	if waker != nil {
		if wakeable, ok := job.(interface{ Wake() }); ok {
			waker.Set(wakeable.Wake)
		}
	}
	// The carrier re-reads the card through the job's guard directly before every
	// Enter, so an answer taken by the Stop-hook pointer poll, withdrawn, or
	// superseded mid-attempt is never pressed into the session.
	if guard, ok := job.(pkg.DeliveryAnswerGuard); ok {
		if setter, ok := carrier.(interface{ SetAnswerGuard(pkg.DeliveryAnswerGuard) }); ok {
			setter.SetAnswerGuard(guard)
		}
	}
	runner.Add(ctx, job.Run)
}

// addAnswerDeliveryArms builds the ONE signaller and headless deliverer shared by
// the delivery arm and the menu arm, registers the delivery job, and returns both
// so the caller wires the same instances into the menu arm.
//
// ⚠️ It exists to keep addAttentionWatcherJobs inside the linter's funlen bound;
// the block it replaces was inline there.
//
// ⚠️ The ANSWERED line goes to the process's own stdout because that is where the
// Python watcher's `ANSWERED <id>` line came from. ONE signaller serves all four
// arms, so the vocabulary and the in-process dedupe map are shared.
//
// ⚠️ The headless delivery arm carries an answer into a session with no pane,
// which is the normal shape for every `sdk-cli` worker. Its task comes from the
// item's own provenance, resolved through the SAME resolver the board renders
// from, so the turn cannot name a task the board does not show. Its resume cwd
// and mode come from the spawn ledger (the wrapper removes a dead session's
// record at adoption), read only when the wrapper must actually resume. The
// transcript's last entrypoint is not a resume veto: a session spawned headless
// and later opened as a tab is resumed after the tab ends.
func addAnswerDeliveryArms(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	wrapper pkg.ClaudeWrapperClient,
	provenance pkg.ProvenanceResolver,
	carrier pkg.PaneCarrier,
	claims pkg.ClaimStore,
	transcripts pkg.TranscriptReader,
	ledger pkg.SessionLedgerStore,
	notifier pkg.AttentionChangeNotifier,
	waker *pkg.AttentionDeliveryWaker,
) (pkg.AnsweredSignaller, pkg.HeadlessAnswerDeliverer) {
	signaller := pkg.NewAnsweredSignaller(pkg.NewAnsweredSignalRecorder(os.Stdout))
	headless := pkg.NewHeadlessAnswerDelivery(
		store,
		wrapper,
		pkg.NewProvenanceAnswerContext(provenance),
		libtime.NewCurrentDateTime(),
		pkg.WithHeadlessAnswerSignaller(signaller),
		pkg.WithHeadlessAnswerLedger(ledger),
	)
	addAttentionWatcherDeliveryJob(
		ctx, runner, store, carrier, headless, signaller, claims, transcripts,
		pkg.AttentionWatcherDeliveryInterval, notifier, waker,
	)
	return signaller, headless
}
