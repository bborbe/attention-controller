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
	"strings"
	"time"

	libtime "github.com/bborbe/time"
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

// submitIntentUnprovenPrefix opens the visible reason recorded when the
// composer cannot prove the line landed or did not land.
//
// ⚠️ It is the reconcile's own WAIT marker, not a resolved outcome: a report
// carrying it keeps the reconciliation running so the answer is decided as
// soon as the session state changes (transcript holds the line → delivered;
// composer empty and live → not delivered, resend; own line still in the
// composer → Enter only). It is recorded ONCE per unproven episode — the first
// reason sticks and is not rewritten while the state stays unproven.
const submitIntentUnprovenPrefix = "submit intent reconciled: neither delivered nor not delivered proven"

// isSubmitIntentUnproven reports whether the report is the reconcile's own
// visible wait reason rather than a resolved outcome.
func isSubmitIntentUnproven(report *DeliveryReport) bool {
	return report != nil && strings.HasPrefix(report.Reason, submitIntentUnprovenPrefix)
}

// hasRecordedOutcome reports whether the delivery report already carries an
// outcome FOR THIS ANSWER. never_attempted and pre_trail_unknown are derived
// absences, not outcomes.
//
// ⚠️ A record written BEFORE the current answer generation describes an earlier
// answer (or a pre-answer attempt): it is not an outcome for this answer and
// must not suppress its reconciliation.
//
// ⚠️ The reconcile's own unproven wait reason is NOT a resolved outcome: the
// reconciliation keeps running while the intent is stored, so a session that
// leaves its turn is decided as soon as the composer or transcript proves it.
func hasRecordedOutcome(report *DeliveryReport, item Item) bool {
	if report == nil || report.Status == "" ||
		report.Status == NeverAttemptedStatus || report.Status == PreTrailUnknownStatus {
		return false
	}
	if item.AnsweredAt != nil &&
		(report.AttemptedAt == nil || report.AttemptedAt.Time().Before(item.AnsweredAt.Time())) {
		return false
	}
	if isSubmitIntentUnproven(report) {
		return false
	}
	return true
}

// submitIntentWaitBound is how long a persisted submit intent with no recorded
// outcome may WAIT inside the transcript-lag window before the arm resolves it
// from the session's own composer. An idle session writes no transcript, so the
// lag window never closes on its own: without a bound the answer would wait for
// ever without a trace. It is the delivery bound — past it an unresolved intent
// must be decided.
const submitIntentWaitBound = AttentionDeliveryBound

// reconcileSubmitIntent resolves a persisted submit intent that carries NO
// recorded outcome — the trace a process leaves when it wrote the intent before
// a keystroke and died before any arm recorded what happened. The transcript is
// the evidence, and the outcome is recorded BEFORE any resend:
//
//   - the transcript holds the typed line → the delivery landed; record it
//     DELIVERED (and only when that write succeeds clear the intent, settle the
//     card and signal), no keystroke is typed;
//   - the transcript lacks the line and has NOT yet moved past the
//     transcript-lag window from the intent's byte mark → WAIT: the harness
//     appends asynchronously, so a line submitted just before the restart may
//     still be on its way; nothing is recorded and nothing is typed — but only
//     until submitIntentWaitBound, after which the composer decides (see
//     resolveSubmitIntentFromComposer);
//   - the transcript has moved past the lag window and lacks the line → record
//     it NOT DELIVERED (a failed attempt), clear the intent, mark the delivery
//     to ignore any stale intent and let the caller resend.
//
// It returns true when the caller must NOT deliver this cycle: the answer was
// proven delivered, the wait is still inside its bound, or the intent could not
// be read or recorded (fail closed — never resend without the record). It
// returns false when the caller may proceed to deliver.
func (j *attentionWatcherJob) reconcileSubmitIntent(
	ctx context.Context,
	item Item,
	sessionID string,
	report *DeliveryReport,
	delivery *PaneDelivery,
) bool {
	if j.transcripts == nil || hasRecordedOutcome(report, item) {
		return false
	}
	intent, err := j.store.SubmitIntent(ctx, item.ItemID)
	if err != nil {
		glog.Warningf(
			"job=attention-watcher action=submit_intent_read_error item=%s error=%v",
			item.ItemID,
			err,
		)
		// ⚠️ Fail closed on the read — never resend while the intent cannot be
		// read — but the wait is bounded by the answer's age so a persistent read
		// error ends with a visible reason instead of a silent wait.
		if j.submitIntentWaitExpiredSince(item.AnsweredAt) {
			return j.recordSubmitIntentUnproven(
				ctx, item, sessionID, report, "the submit intent could not be read",
			)
		}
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
	if holdsLineAcrossContinuation(
		j.transcripts,
		sessionID,
		intent.Line,
		submitIntentSince(intent),
		intent.OffsetSessionID,
		itemNotBefore(item),
	) {
		// ⚠️ FAIL CLOSED: the delivered outcome is recorded FIRST. Clearing the
		// intent and settling before that write succeeded would let a failed write
		// leave no delivered record while the intent is gone — the next cycle
		// would then resend an answer that already landed.
		if _, err := j.store.RecordAttemptWithReason(
			ctx, item.ItemID, attentionWatcherCarrier, DeliveredOutcome,
			"submit intent reconciled: the transcript holds the typed line", sessionID,
		); err != nil {
			glog.Warningf(
				"job=attention-watcher action=submit_intent_record_error item=%s error=%v",
				item.ItemID,
				err,
			)
			return true
		}
		if err := j.clearSubmitIntent(ctx, item.ItemID); err != nil {
			// The outcome is recorded; the next cycle's carrier retries the clear.
			glog.V(2).Infof(
				"job=attention-watcher action=submit_intent_clear_deferred item=%s", item.ItemID,
			)
		}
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
	if !j.submitIntentTranscriptBehind(sessionID, intent) {
		if j.submitIntentMarkMoved(sessionID, intent) {
			// ⚠️ The session continued after the typed line and the wait bound
			// has elapsed without the line in the continued transcript: the
			// answer is UNCERTAIN, never typed again — the line may still land.
			return j.recordSubmitIntentUnproven(
				ctx,
				item,
				sessionID,
				report,
				"the session continued after the typed line — the continued transcript does not hold it yet",
			)
		}
		return j.recordSubmitIntentNotDelivered(
			ctx, item, sessionID, delivery,
			"submit intent reconciled: not delivered — the transcript does not hold the typed line",
		)
	}
	// ⚠️ An idle session writes no transcript, so the lag window never closes on
	// its own. Past the wait bound the composer is the second proof; without
	// this bound the answer would wait for ever without a trace.
	if !j.submitIntentWaitExpired(intent) {
		return true
	}
	return j.resolveSubmitIntentFromComposer(ctx, item, sessionID, intent, report, delivery)
}

// submitIntentTurnWaitBound bounds the running-turn wait: a session in a turn
// may wait past the composer bound, but not for ever without a visible reason.
const submitIntentTurnWaitBound = 2 * submitIntentWaitBound

// submitIntentTurnWaitExpired reports whether the running-turn wait has
// elapsed since the intent was recorded.
func (j *attentionWatcherJob) submitIntentTurnWaitExpired(intent *SubmitIntent) bool {
	deadline := intent.RecordedAt.Time().Add(submitIntentTurnWaitBound)
	return !j.currentDateTimeGetter.Now().Time().Before(deadline)
}

// submitIntentWaitExpired reports whether the intent has waited past
// submitIntentWaitBound since it was recorded.
func (j *attentionWatcherJob) submitIntentWaitExpired(intent *SubmitIntent) bool {
	deadline := intent.RecordedAt.Time().Add(submitIntentWaitBound)
	return !j.currentDateTimeGetter.Now().Time().Before(deadline)
}

// submitIntentWaitExpiredSince reports whether the wait past
// submitIntentWaitBound has elapsed since the answer was committed. It bounds
// the wait of an intent that cannot be read (its RecordedAt is unknown).
func (j *attentionWatcherJob) submitIntentWaitExpiredSince(answeredAt *libtime.DateTime) bool {
	if answeredAt == nil {
		return false
	}
	deadline := answeredAt.Time().Add(submitIntentWaitBound)
	return !j.currentDateTimeGetter.Now().Time().Before(deadline)
}

// resolveSubmitIntentFromComposer decides an intent whose transcript-lag wait
// has expired. The composer is the second proof:
//   - empty and live → the line did not land: record it NOT DELIVERED, clear
//     the intent and let the resend proceed;
//   - busy holding exactly the typed line → the line sits unsubmitted: leave the
//     intent and let the carrier submit it (Enter only, no retype);
//   - a known composer state not drawn at the bottom (`!obs.Live`) → a running
//     turn: wait (no record, no keystroke); past submitIntentTurnWaitBound
//     record the visible reason once, and the reconciliation keeps running so
//     the answer is decided as soon as the turn ends;
//   - ComposerUnknown, ComposerDialog or anything else → not a proven running
//     turn: record the visible reason once and keep reconciling, so a later
//     readable composer or a transcript proof still decides the answer.
func (j *attentionWatcherJob) resolveSubmitIntentFromComposer(
	ctx context.Context,
	item Item,
	sessionID string,
	intent *SubmitIntent,
	report *DeliveryReport,
	delivery *PaneDelivery,
) bool {
	observer, ok := j.carrier.(PaneComposerObserver)
	if !ok {
		return j.recordSubmitIntentUnproven(
			ctx, item, sessionID, report, "the carrier cannot observe the composer",
		)
	}
	obs, ok := observer.ObserveDeliveryComposer(ctx, delivery)
	if !ok {
		return j.recordSubmitIntentUnproven(
			ctx, item, sessionID, report, "the composer could not be read",
		)
	}
	// ⚠️ ORDER IS LOAD-BEARING: every state that is NOT a proven running turn
	// records a visible reason past the bound instead of waiting silently.
	//
	// ComposerUnknown is what the observation reports when NO prompt glyph is
	// near the bottom of the pane — an unreadable pane OR a running turn that
	// does not draw its composer. It is therefore NOT a proven running turn: it
	// records the visible reason, and because that reason is the reconcile's own
	// wait marker (not a resolved outcome) the reconciliation keeps running, so
	// a later readable composer or a transcript proof still decides the answer.
	switch obs.State {
	case ComposerUnknown:
		return j.recordSubmitIntentUnproven(
			ctx, item, sessionID, report, "the composer could not be read",
		)
	case ComposerDialog:
		return j.recordSubmitIntentUnproven(
			ctx, item, sessionID, report, "the composer shows a dialog",
		)
	}
	// ⚠️ `obs.Live` is the TURN signal for a KNOWN composer state (Empty/Busy):
	// the composer is drawn at the bottom of the pane only while the session
	// sits at its prompt, so `!obs.Live` means the session is BUSY — never type
	// into a busy session: nothing is typed, and the next cycle observes again.
	// The turn wait is bounded (submitIntentTurnWaitBound): past it the visible
	// reason is recorded once, and the reconciliation keeps running so the answer
	// is decided as soon as the turn ends (a turn can run 45 minutes and more).
	if !obs.Live {
		if j.submitIntentTurnWaitExpired(intent) {
			return j.recordSubmitIntentUnproven(
				ctx, item, sessionID, report, "the session is in a running turn",
			)
		}
		return true
	}
	// ⚠️ `ComposerBusy` (with Live) does NOT mean the session is in a turn: it
	// means only that the composer is not empty. When that text is exactly this
	// delivery's persisted line, the carrier submits it with Enter only (the line
	// is already there — no retype); any other text is someone else's draft and is
	// never typed over.
	switch obs.State {
	case ComposerEmpty:
		return j.recordSubmitIntentNotDelivered(
			ctx,
			item,
			sessionID,
			delivery,
			"submit intent reconciled: not delivered — the session is idle and its composer is empty",
		)
	case ComposerBusy:
		if composerHoldsLine(obs, intent.Line) {
			// The line sits in the composer unsubmitted. Return false so the
			// carrier submits it (Enter only — PendingLine is restored from the
			// intent, so it does not retype).
			return false
		}
		if reader, ok := j.carrier.(JoinedComposerReader); ok &&
			reader.ComposerHoldsJoinedLine(ctx, delivery, obs, intent.Line) {
			// The line sits in the composer joined with other carrier lines: the
			// carrier submits all of it with one Enter.
			return false
		}
		return j.recordSubmitIntentUnproven(
			ctx, item, sessionID, report, "the composer holds text this delivery did not type",
		)
	default:
		return j.recordSubmitIntentUnproven(
			ctx, item, sessionID, report, "the composer is "+string(obs.State),
		)
	}
}

// recordSubmitIntentNotDelivered records the not-delivered outcome, clears the
// intent, and returns false so the caller resends. A failed record write keeps
// the answer held (fail closed — never resend without the record).
//
// ⚠️ A failing clear must not strand the resend: the delivery is marked to
// ignore the stored intent, so the carrier does not restore it as a pending
// marker and type nothing. The delivered path retries the clear.
func (j *attentionWatcherJob) recordSubmitIntentNotDelivered(
	ctx context.Context,
	item Item,
	sessionID string,
	delivery *PaneDelivery,
	reason string,
) bool {
	if _, err := j.store.RecordAttemptWithReason(
		ctx, item.ItemID, attentionWatcherCarrier, FailedOutcome, reason, sessionID,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=submit_intent_record_error item=%s error=%v",
			item.ItemID,
			err,
		)
		return true
	}
	if err := j.clearSubmitIntent(ctx, item.ItemID); err != nil {
		glog.V(2).Infof(
			"job=attention-watcher action=submit_intent_clear_deferred item=%s", item.ItemID,
		)
	}
	delivery.IgnoreSubmitIntent = true
	return false
}

// recordSubmitIntentUnproven records a failed attempt naming why the composer
// could not prove the line landed or did not land, and stops the cycle without
// resending. The intent is kept and the record is the reconcile's own wait
// marker (submitIntentUnprovenPrefix), so the reconciliation keeps running and
// decides the answer as soon as the session state changes.
//
// ⚠️ The reason is recorded ONCE per unproven episode, not one failed attempt
// per cycle and not again when the reason text changes (unknown → dialog →
// unknown): a report already carrying any unproven reason writes nothing.
func (j *attentionWatcherJob) recordSubmitIntentUnproven(
	ctx context.Context,
	item Item,
	sessionID string,
	report *DeliveryReport,
	why string,
) bool {
	if isSubmitIntentUnproven(report) {
		return true
	}
	if _, err := j.store.RecordAttemptWithReason(
		ctx, item.ItemID, attentionWatcherCarrier, FailedOutcome,
		submitIntentUnprovenPrefix+" — "+why+" — not resending",
		sessionID,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=submit_intent_record_error item=%s error=%v",
			item.ItemID,
			err,
		)
	}
	return true
}

// submitIntentTranscriptBehind reports whether the transcript is still within
// the lag window past the intent's byte mark, where the line's absence proves
// nothing. With no byte mark or no readable transcript size the absence cannot
// be proven either, so the caller waits (bounded by submitIntentWaitBound)
// rather than resending.
func (j *attentionWatcherJob) submitIntentTranscriptBehind(
	sessionID string,
	intent *SubmitIntent,
) bool {
	if !intent.HasOffset {
		return true
	}
	// ⚠️ A byte offset belongs to one file: the mark is compared only with the
	// file it was read from. A pre-change intent carries no session id — its
	// mark is the asker's own file. When the session continued since the mark,
	// the old offset is never applied to the new file: the transcript moved on.
	markSession := intent.OffsetSessionID
	if markSession == "" {
		markSession = sessionID
	}
	mark := transcriptMarkFor(j.transcripts, sessionID)
	if !mark.HasOffset {
		return true
	}
	if mark.SessionID != markSession {
		// ⚠️ The session continued since the mark: the old offset belongs to the
		// old file and is never applied to the new one. Absence in the new file
		// proves nothing until the wait bound has elapsed by time: behind while
		// the bound is still running; elapsed at the bound (the caller records
		// the answer uncertain and never resends).
		return !j.submitIntentWaitExpired(intent)
	}
	return mark.Offset-intent.Offset < transcriptLagBytes
}

// submitIntentMarkMoved reports whether the intent's byte mark was read from a
// different session's transcript than the asker's current one (the session
// continued since the mark).
func (j *attentionWatcherJob) submitIntentMarkMoved(
	sessionID string,
	intent *SubmitIntent,
) bool {
	if !intent.HasOffset {
		// An intent without a byte mark (recorded before the offset existed, or
		// with no mark taken) has no file the mark belongs to: nothing moved.
		return false
	}
	markSession := intent.OffsetSessionID
	if markSession == "" {
		markSession = sessionID
	}
	mark := transcriptMarkFor(j.transcripts, sessionID)
	if !mark.HasOffset {
		return false
	}
	return mark.SessionID != markSession
}

// itemNotBefore returns the answer time the transcript proof must never read
// before; zero when the item carries no answered-at.
func itemNotBefore(item Item) time.Time {
	if item.AnsweredAt == nil {
		return time.Time{}
	}
	return item.AnsweredAt.Time()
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
// exists (the delivered path retries the clear; a stale intent is cleared by
// the carrier when a later answer generation's line differs).
func (j *attentionWatcherJob) clearSubmitIntent(ctx context.Context, itemID ItemID) error {
	if err := j.store.ClearSubmitIntent(ctx, itemID); err != nil {
		glog.Warningf(
			"job=attention-watcher action=submit_intent_clear_error item=%s error=%v",
			itemID,
			err,
		)
		return err
	}
	return nil
}
