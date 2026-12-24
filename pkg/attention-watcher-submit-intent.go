// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the delivery arm's reconciliation of a persisted submit
// intent that carries no recorded outcome (SC6 of [[A Board Answer Is Consumed
// Once Whether the Session Polls It or Has It Pushed]]). It lives in its own
// file so deliver() stays readable and attention-watcher-job.go stays off its
// ceiling.

import (
	"context"

	"github.com/golang/glog"
)

// WithAttentionWatcherTranscripts gives the delivery arm the transcript reader
// it needs to reconcile a persisted submit intent that has no recorded outcome.
//
// ⚠️ Nil disables reconciliation: the arm then treats such an intent exactly as
// before (the carrier restores it and reports the delivery uncertain, no
// resend). Production always sets it.
func WithAttentionWatcherTranscripts(transcripts TranscriptReader) AttentionWatcherOption {
	return func(job *attentionWatcherJob) {
		job.transcripts = transcripts
	}
}

// hasRecordedOutcome reports whether the delivery report already carries an
// outcome for this answer. never_attempted and pre_trail_unknown are derived
// absences, not outcomes.
func hasRecordedOutcome(report *DeliveryReport) bool {
	return report != nil && report.Status != "" &&
		report.Status != NeverAttemptedStatus && report.Status != PreTrailUnknownStatus
}

// reconcileSubmitIntent resolves a persisted submit intent that carries NO
// recorded outcome — the trace a process leaves when it wrote the intent before
// a keystroke and died before any arm recorded what happened. The transcript is
// the evidence, and the outcome is recorded BEFORE any resend:
//
//   - the transcript holds the typed line → the delivery landed; record it
//     DELIVERED, settle the card and clear the intent; no keystroke is typed;
//   - the transcript lacks the line and has NOT yet moved past the
//     transcript-lag window from the intent's byte mark → WAIT: the harness
//     appends asynchronously, so a line submitted just before the restart may
//     still be on its way; nothing is recorded and nothing is typed;
//   - the transcript has moved past the lag window and lacks the line → record
//     it NOT DELIVERED (a failed attempt), clear the intent, and only then let
//     the caller resend.
//
// It returns true when the caller must NOT deliver this cycle: the answer was
// proven delivered, the transcript is still within its lag window, or the
// intent could not be read or recorded (fail closed — never resend without the
// record). It returns false when the caller may proceed to deliver.
func (j *attentionWatcherJob) reconcileSubmitIntent(
	ctx context.Context,
	item Item,
	sessionID string,
	report *DeliveryReport,
) bool {
	if j.transcripts == nil || hasRecordedOutcome(report) {
		return false
	}
	intent, err := j.store.SubmitIntent(ctx, item.ItemID)
	if err != nil {
		glog.Warningf(
			"job=attention-watcher action=submit_intent_read_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return true
	}
	if intent == nil || intent.Line == "" {
		return false
	}
	// ⚠️ A stale intent predates the current answer generation and proves
	// nothing about it: a revised answer has a new id and a new stamp, so its
	// line differs. The carrier clears the stale marker on its own path.
	if item.AnsweredAt != nil && intent.RecordedAt.Time().Before(item.AnsweredAt.Time()) {
		return false
	}
	if j.transcripts.HoldsLine(sessionID, intent.Line, submitIntentSince(intent)) {
		j.recordAttempt(
			ctx, item, DeliveredOutcome,
			"submit intent reconciled: the transcript holds the typed line", sessionID,
		)
		j.clearSubmitIntent(ctx, item.ItemID)
		j.settleAnswer(ctx, item)
		if j.signaller != nil {
			j.signaller.Signal(ctx, sessionID, item)
		}
		return true
	}
	// ⚠️ Absence of the line is proof only once the transcript has moved past
	// the transcript-lag window from the intent's byte mark. Inside that window
	// the harness may simply not have flushed the line yet: recording it failed
	// here would type a second copy of an answer that already landed.
	if j.submitIntentTranscriptBehind(sessionID, intent) {
		return true
	}
	if _, err := j.store.RecordAttemptWithReason(
		ctx, item.ItemID, attentionWatcherCarrier, FailedOutcome,
		"submit intent reconciled: not delivered — the transcript does not hold the typed line",
		sessionID,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=submit_intent_record_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return true
	}
	j.clearSubmitIntent(ctx, item.ItemID)
	return false
}

// submitIntentTranscriptBehind reports whether the transcript is still within
// the lag window past the intent's byte mark, where the line's absence proves
// nothing. With no byte mark or no readable transcript size the absence cannot
// be proven either, so the caller waits rather than resending.
func (j *attentionWatcherJob) submitIntentTranscriptBehind(
	sessionID string,
	intent *SubmitIntent,
) bool {
	if !intent.HasOffset {
		return true
	}
	nowAt, ok := j.transcripts.Offset(sessionID)
	if !ok {
		return true
	}
	return nowAt-intent.Offset < transcriptLagBytes
}

// submitIntentSince returns the byte mark the transcript check starts from.
func submitIntentSince(intent *SubmitIntent) *int64 {
	if !intent.HasOffset {
		return nil
	}
	offset := intent.Offset
	return &offset
}

// clearSubmitIntent drops the durable intent, logging rather than failing: the
// outcome is already recorded and a leftover intent is ignored once an outcome
// exists.
func (j *attentionWatcherJob) clearSubmitIntent(ctx context.Context, itemID ItemID) {
	if err := j.store.ClearSubmitIntent(ctx, itemID); err != nil {
		glog.Warningf(
			"job=attention-watcher action=submit_intent_clear_error item=%s error=%v",
			itemID,
			err,
		)
	}
}
