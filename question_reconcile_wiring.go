// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"

	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg"
)

// addQuestionReconcile registers the job that closes a card whose question id
// is not its session record's open question.
//
// ⚠️ Probe mode skips it: the job's whole input is the host's session-record
// store, and an isolated probe must read nothing outside its own datadir. Its
// record store is empty there, so every card would be left alone anyway — the
// skip keeps a pointless board read out of the probe's loop.
func (a *application) addQuestionReconcile(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	records pkg.SessionRecordService,
	liveness pkg.SessionLivenessChecker,
) error {
	if a.ProbeMode {
		return nil
	}
	window, err := parseSessionHeartbeatWindow(ctx, a.SessionHeartbeatWindow)
	if err != nil {
		return err
	}
	var questionEnded pkg.QuestionEndedChecker
	transcriptRoot, err := defaultTranscriptRoot(ctx)
	if err != nil {
		return err
	}
	transcriptReader := pkg.NewTranscriptReaderWithStatCache(
		transcriptRoot, libtime.NewCurrentDateTime(),
	)
	questionEnded = pkg.NewQuestionTranscriptChecker(transcriptReader, liveness)
	runner.Add(ctx, pkg.NewQuestionReconcileJob(
		store,
		records,
		pkg.NewSessionRecordProjector(libtime.NewCurrentDateTime(), window),
		questionEnded,
		libtime.NewCurrentDateTime(),
		pkg.QuestionReconcileDefaultInterval,
		// ⚠️ The grace is the record's own freshness window, not a separate
		// number: the card and the record are written by two producers, and a card
		// younger than the time a record is allowed to be catching up must not be
		// closed on a record that has simply not spoken yet.
		window,
		// A held card's session seen alive again clears `session_ended_at`, so a
		// second end starts a new wait for the session to come back.
		pkg.WithQuestionReconcileLiveness(liveness),
		pkg.WithQuestionReconcileTranscripts(transcriptReader),
	))
	return nil
}
