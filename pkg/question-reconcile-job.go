// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// The question reconciler ties a card to the question its session record says
// is open, and closes it when the two disagree.
//
// ⚠️ It is the one mechanism behind two rules, not two mechanisms: "the card
// closes when the record shows the question closed" and "a card that is not its
// record's open question is closed". Both are the same fact read once per pass —
// the card names a question the record no longer holds — and splitting them
// would let the two disagree about a card, which is the class of defect this
// store keeps removing.

import (
	"context"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

const (
	// questionReconcileJobName is the `job=` value on every line this job logs.
	// A probe binds the job's effect to a line by grepping it, so it is a stable
	// identifier rather than a label that happens to read well.
	questionReconcileJobName = "question-reconcile"

	// QuestionReconcileDefaultInterval is how often the board is reconciled
	// against the records.
	//
	// ⚠️ It is a BACKSTOP, not the primary close path. A question that closes
	// through the hook event's own close line is retired there in the same pass
	// the event is ingested; this job only catches the causes that produce no
	// hook event — a policy release, a timeout deny, a forget, a pane answer, or
	// a second question opening over the first. Fifteen seconds keeps the worst
	// case short without reading the board more often than the managers already
	// do.
	QuestionReconcileDefaultInterval = libtime.Duration(15 * time.Second)

	// PointerDeliveryFallback is how long a pointer-ready held answer stays
	// deliverable without a claim or consumption receipt before the reconcile
	// closes it failed_closed with its one notice. It is above the longest
	// hook-continued chain measured in the fleet's transcripts (3,565.8 s ≈ 59.4
	// min; p95 142 s) and below the 24 h session-ended bound.
	PointerDeliveryFallback = 2 * time.Hour
)

// QuestionReconcileStore is the slice of the attention store this job reads and
// writes: the open cards, and the reason-carrying close.
//
// It is narrower than AttentionStore on purpose. The job must not be able to
// answer, push or sweep — a reconciler that could answer would be a second
// answer path, which is exactly what the record's own authority exists to
// prevent.
type QuestionReconcileStore interface {
	// ReadBoard returns the open items plus the dimmed answered ones.
	ReadBoard(ctx context.Context) (Items, error)
	// CloseWithReason closes an item, recording why.
	CloseWithReason(ctx context.Context, itemID ItemID, reason CloseReason) (*Item, error)
	// CloseUndeliveredQuestionEnded closes a held card whose question provably
	// ended before its answer could be delivered.
	CloseUndeliveredQuestionEnded(
		ctx context.Context,
		itemID ItemID,
		reason CloseReason,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)
	// CloseUndeliveredPointerFallback closes a pointer-ready held card after the
	// pointer fallback bound, refusing atomically when the pointer route holds a
	// live answer claim or a consumption receipt for its current answer.
	CloseUndeliveredPointerFallback(
		ctx context.Context,
		itemID ItemID,
		reason CloseReason,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)
	// ReconcileSessionEndedHeld applies the session-ended wait to a held card
	// whose session is gone: stores session_ended_at, raises the kept-answer
	// notice past HeldAnswerNoticeDelay, and closes the card at the final bound.
	ReconcileSessionEndedHeld(
		ctx context.Context,
		itemID ItemID,
		reason CloseReason,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)
	// ClearSessionEnded drops the session-ended time when the session is seen
	// alive again, so a later end starts a new wait.
	ClearSessionEnded(ctx context.Context, itemID ItemID) (*Item, error)
	// PrepareUndeliveredNotices runs the undelivered notice's one-time upgrade
	// step.
	PrepareUndeliveredNotices(ctx context.Context) (bool, error)
	// BindQuestionID stamps the question's stable id on an open card created
	// without one because the session record lagged at creation.
	BindQuestionID(ctx context.Context, itemID ItemID, questionID string) (*Item, error)
}

// NewQuestionReconcileJob builds the reconciler.
//
// records is the session-record store, and projector is what turns a stored
// record into the read view that says whether it is still live. ⚠️ Both are
// required: a job without them would close every card on the board, because an
// absent record reads as "not the open question".
//
// clock supplies "now" for the grace guard, and grace is how long a card is left
// alone after creation — see `reconcile`. ⚠️ The caller passes the record's own
// freshness window: the guard exists because the card and the record are written
// by two producers whose order is not guaranteed, so the right grace is exactly
// the time in which the record is still allowed to be catching up.
func NewQuestionReconcileJob(
	store QuestionReconcileStore,
	records SessionRecordStore,
	projector SessionRecordProjector,
	questionEnded QuestionEndedChecker,
	clock libtime.CurrentDateTime,
	interval libtime.Duration,
	grace libtime.Duration,
	options ...QuestionReconcileOption,
) run.Func {
	job := &questionReconcileJob{
		store:         store,
		records:       records,
		projector:     projector,
		questionEnded: questionEnded,
		clock:         clock,
		interval:      interval,
		grace:         grace,
	}
	for _, option := range options {
		if option != nil {
			option.applyQuestionReconcileOption(job)
		}
	}
	return job.run
}

// QuestionReconcileOption configures the reconciler without widening its
// positional arguments.
type QuestionReconcileOption interface {
	applyQuestionReconcileOption(job *questionReconcileJob)
}

// WithQuestionReconcileLiveness attaches the liveness checker the reconciler
// uses to notice a held card's session is back: a session seen alive again
// clears `session_ended_at`, so a later end starts a new wait.
func WithQuestionReconcileLiveness(liveness SessionLivenessChecker) QuestionReconcileOption {
	return questionReconcileLivenessOption{liveness: liveness}
}

type questionReconcileLivenessOption struct {
	liveness SessionLivenessChecker
}

func (o questionReconcileLivenessOption) applyQuestionReconcileOption(
	job *questionReconcileJob,
) {
	if o.liveness != nil {
		job.liveness = o.liveness
	}
}

// WithQuestionReconcileTranscripts attaches the transcript reader the ended
// wait uses to follow a continued session's chain (askingSessionGone).
func WithQuestionReconcileTranscripts(transcripts TranscriptReader) QuestionReconcileOption {
	return questionReconcileTranscriptsOption{transcripts: transcripts}
}

type questionReconcileTranscriptsOption struct {
	transcripts TranscriptReader
}

func (o questionReconcileTranscriptsOption) applyQuestionReconcileOption(
	job *questionReconcileJob,
) {
	if o.transcripts != nil {
		job.transcripts = o.transcripts
	}
}

// WithQuestionReconcileNotifier attaches the board stream's notifier. A session
// record's open question that the transcript proves over wakes the board so it
// re-reads and drops the record card — even when no store item exists to close
// (the card is rendered from the record alone). Notified once per question.
func WithQuestionReconcileNotifier(notifier AttentionChangeNotifier) QuestionReconcileOption {
	return questionReconcileNotifierOption{notifier: notifier}
}

type questionReconcileNotifierOption struct {
	notifier AttentionChangeNotifier
}

func (o questionReconcileNotifierOption) applyQuestionReconcileOption(
	job *questionReconcileJob,
) {
	if o.notifier != nil {
		job.notifier = o.notifier
	}
}

type questionReconcileJob struct {
	store         QuestionReconcileStore
	records       SessionRecordStore
	projector     SessionRecordProjector
	questionEnded QuestionEndedChecker
	clock         libtime.CurrentDateTime
	interval      libtime.Duration
	grace         libtime.Duration
	// liveness clears a held card's session_ended_at when its session is seen
	// alive again. Nil skips the clearing (the wait then only ends at the final
	// bound).
	liveness SessionLivenessChecker
	// transcripts follows a continued session's chain in the ended wait
	// (askingSessionGone). Nil keeps the single-session liveness answer.
	transcripts TranscriptReader
	// notifier wakes the board stream when a record question the transcript
	// proves over is still rendered. Nil skips the wake.
	notifier AttentionChangeNotifier
	// notifiedEnded records the record questions already notified, so a record
	// that keeps its question open (its writer never sees the cancel) wakes the
	// board once, not every cycle.
	notifiedEnded map[string]struct{}
}

// run is the loop shape every in-process job in this repo shares: a ticker and
// ctx.Done, with a failed cycle logged and continued rather than returned.
//
// A missed cycle costs one interval of latency on a card close and loses
// nothing, so it must never take the board down.
func (j *questionReconcileJob) run(ctx context.Context) error {
	if ctx.Err() == nil {
		j.cycle(ctx)
	}
	ticker := time.NewTicker(j.interval.Duration())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			j.cycle(ctx)
		}
	}
}

// cycle runs one pass: read the open cards, and reconcile each against its
// session's record.
func (j *questionReconcileJob) cycle(ctx context.Context) {
	if _, err := j.store.PrepareUndeliveredNotices(ctx); err != nil {
		glog.Errorf("job=%s action=prepare_notices_error error=%v", questionReconcileJobName, err)
	}
	items, err := j.store.ReadBoard(ctx)
	if err != nil {
		glog.Errorf("job=%s action=read_board_error error=%v", questionReconcileJobName, err)
		return
	}
	checked, closed := 0, 0
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		candidate, didClose := j.reconcileItem(ctx, item)
		if candidate {
			checked++
		}
		if didClose {
			closed++
		}
	}
	// ⚠️ The cycle line is logged even when nothing changed: a quiet cycle is a
	// fact an absent line would hide, and a probe could not then tell "no
	// mismatch" from "the loop is dead".
	glog.V(2).Infof(
		"job=%s action=scan checked=%d closed=%d",
		questionReconcileJobName,
		checked,
		closed,
	)
	j.notifyEndedRecordQuestions(ctx)
}

// reconcileItem runs every reconciler step for ONE item, in order:
//
//  1. clear a returned session's wait start (positively live only);
//  2. leave a held answer of a session that CAME BACK to the drain for its grace;
//  3. advance the session-ended wait (every held card with session_ended_at,
//     independent of the ask tool — the transcript checker only speaks for
//     AskUserQuestion cards, so a closer, park or approval card answered by
//     message would otherwise never get its notice or its bound close);
//  4. close on transcript evidence;
//  5. reconcile against the session record (the moved-on close lives here);
//  6. the 2 h pointer fallback, only for a card the record did not close.
//
// It reports whether the item was a candidate and whether it was closed.
func (j *questionReconcileJob) reconcileItem(ctx context.Context, item Item) (bool, bool) {
	item, skip := j.clearSessionEndedIfBack(ctx, item)
	if skip {
		return false, false
	}
	// ⚠️ A held card whose session is LIVE is left to the delivery arms: the
	// SessionStart drain, the headless message arm and the pane/socket arm
	// can still deliver its answer, so neither the transcript evidence (a
	// resumed session carries a synthetic interrupted tool_result for the
	// menu that was open when it was killed) nor the session record (whose
	// question may read closed after the restart) may close it.
	if j.heldAnswerOwnedByLiveSession(ctx, item) {
		return false, false
	}
	if candidate, didClose := j.reconcileEndedWait(ctx, item); candidate {
		return candidate, didClose
	}
	if item.State == OpenState && j.questionEnded != nil {
		if candidate, didClose := j.reconcileTranscriptEnded(ctx, item); candidate {
			return candidate, didClose
		}
	}
	// ⚠️ The 2 h pointer fallback is NOT run here: a held card whose question is
	// still the record's open question is a live question, not a lost pointer
	// answer. reconcile() runs it only for a pointer-ready card whose question
	// ended (and reconcileTranscriptEnded for a transcript-ended one).
	return j.reconcile(ctx, item)
}

// sessionLivenessProver is the optional POSITIVE form of the liveness checker:
// true only when the registry proves the session live (readable listing holding
// the id). ⚠️ IsLive is fail-open — an unreadable registry reads as live — so
// callers that ACT on a live answer (clearing a held card's session-ended wait,
// starting the return grace) must ask this instead; an unknown answer leaves
// everything as it is. A checker that does not implement it is trusted as
// IsLive (the test fakes).
type sessionLivenessProver interface {
	PositivelyLive(ctx context.Context, sessionID string) bool
}

// itemSessionID resolves the asking session of an item, or "".
func itemSessionIDOf(item Item) string {
	if sessionID := sessionIDFromRef(string(item.LivenessRef)); sessionID != "" {
		return sessionID
	}
	return string(item.ProducerID)
}

// positivelyLive reports whether the registry PROVES the item's asking session
// live. Unknown (unreadable registry, no session id, nil checker) is false.
func (j *questionReconcileJob) positivelyLive(ctx context.Context, item Item) bool {
	if j.liveness == nil {
		return false
	}
	sessionID := itemSessionIDOf(item)
	if sessionID == "" {
		return false
	}
	if prover, ok := j.liveness.(sessionLivenessProver); ok {
		return prover.PositivelyLive(ctx, sessionID)
	}
	return j.liveness.IsLive(ctx, sessionID)
}

// clearSessionEndedIfBack clears a held card's `session_ended_at` when its
// session is PROVEN alive again, so a second end starts a new wait. An unknown
// liveness answer (an unreadable registry) leaves the wait exactly as it is.
// It returns the item the store now holds (unchanged when nothing was cleared)
// and skip=true when the clear FAILED — the pass must not go on to close the
// card, because the return grace was never stored and closing would lose the
// protection the returning session's drain still needs.
func (j *questionReconcileJob) clearSessionEndedIfBack(
	ctx context.Context,
	item Item,
) (Item, bool) {
	if j.liveness == nil || item.State != OpenState || item.SessionEndedAt == nil {
		return item, false
	}
	if !j.positivelyLive(ctx, item) {
		return item, false
	}
	cleared, err := j.store.ClearSessionEnded(ctx, item.ItemID)
	if err != nil {
		glog.Warningf(
			"job=%s action=clear_session_ended_error item=%s error=%v",
			questionReconcileJobName, item.ItemID, err,
		)
		return item, true
	}
	if cleared != nil {
		return *cleared, false
	}
	return item, false
}

// heldAnswerOwnedByLiveSession reports whether a held card's asking session is
// PROVEN live again AND came back, and whether the SessionStart drain still has
// its grace window to take the answer, so the reconciler must not close it on
// transcript or record evidence yet.
//
// ⚠️ It is deliberately narrow: only a session that came back (session_returned_at
// set by ClearSessionEnded) is protected, and only for HeldAnswerReturnGrace.
// A held card of a session that never ended — the normal #769 case, its
// question answered in the session or moved on — gets NO protection and closes
// failed_closed with its one notice as before. A nil liveness checker leaves the
// guard off.
func (j *questionReconcileJob) heldAnswerOwnedByLiveSession(
	ctx context.Context,
	item Item,
) bool {
	if !heldCard(item) || j.liveness == nil || item.SessionReturnedAt == nil {
		return false
	}
	if !j.clock.Now().Time().Before(
		item.SessionReturnedAt.Time().Add(HeldAnswerReturnGrace),
	) {
		return false
	}
	return j.positivelyLive(ctx, item)
}

// reconcileEndedWait runs the session-ended wait for a held card whose session
// is positively gone — for EVERY ask tool, not only AskUserQuestion cards, and
// whether or not a SessionEnd record already wrote `session_ended_at` (a hard
// kill writes no record, so the reconciler starts the wait itself). It reports
// whether the card was a candidate and whether the wait closed it.
func (j *questionReconcileJob) reconcileEndedWait(
	ctx context.Context,
	item Item,
) (bool, bool) {
	if !heldCard(item) || !askingSessionGone(ctx, j.liveness, j.transcripts, item) {
		// A live (or unknown, which reads live) session is not "gone": the wait
		// does not advance.
		return false, false
	}
	return j.reconcileSessionEndedHeld(ctx, item, QuestionSessionEndedCloseReason)
}

// reconcile applies the rule to one item, reporting whether it was a candidate
// and whether it closed it.
func (j *questionReconcileJob) reconcile(ctx context.Context, item Item) (bool, bool) {
	// Only an OPEN card can be closed. An answered card is history. A HELD card
	// (open with answered_at set) is still reconciled: when the record proves
	// the question ended, the hold has no menu left to type the answer into, so
	// the card is closed as undeliverable rather than retried to the bound and
	// reopened (see CloseUndeliveredQuestionEnded).
	if item.State != OpenState {
		return false, false
	}
	// ⚠️ A HELD permission card (a prompt queued behind another of its session)
	// is not yet bound to its park, so the record's open question is the
	// EARLIER prompt — not evidence that this card's question ended. The
	// gate-bind job owns its bind and its bound; closing it here would retire
	// the card before its park can register.
	if item.GateWaiting() {
		return false, false
	}
	// ⚠️ An empty question id is NOT a mismatch. It means the producer could not
	// prove which question this card is about, and absence is not a
	// contradiction — the same rule the creation-time gate applies to a missing
	// `tool_use_id`. It is still bound once the session record names the
	// question: a park card can be created while the record writer lags. The
	// bind is not gated by the grace window below — it closes nothing, and its
	// own rules (same session, one open question, card not older than it) are
	// what keep it safe.
	if item.QuestionID == "" {
		return j.bindQuestionID(ctx, item), false
	}
	// ⚠️ A card younger than the grace window is NOT evidence yet. The card and
	// the record are written by two producers whose order is not guaranteed: the
	// hook event that creates the card can reach the store before the session's
	// writer has posted the record naming that question, so for a freshly created
	// card an idle or differently-named record is LAG, not a contradiction — and
	// closing on it would retire a card whose session is still parked on it. The
	// grace is the record's own freshness window (two writer ticks), so a card that
	// outlives it has had a full window in which its writer could speak.
	if j.grace > 0 && j.clock.Now().Time().Before(item.CreatedAt.Time().Add(j.grace.Duration())) {
		return false, false
	}
	// ⚠️ A job wired without the session-record store or projector (a test job
	// for the transcript arm) has no record to read: leave the card alone.
	if j.records == nil || j.projector == nil {
		return false, false
	}
	record, ok, err := j.records.Get(ctx, string(item.ProducerID))
	if err != nil {
		glog.Errorf(
			"job=%s action=read_record_error item=%s session=%s error=%v",
			questionReconcileJobName, item.ItemID, item.ProducerID, err,
		)
		return false, false
	}
	if !ok {
		// No record: a session that never wrote one (every tab until its writer
		// ships) or a producer that is not a session at all. The record cannot
		// speak for it, so the card is left alone rather than guessed at.
		return false, false
	}
	read := j.projector.Project(record)
	if !read.Live {
		// ⚠️ A STALE record is not evidence that the question closed. The writer
		// has stopped posting, so the last record is a snapshot, not a statement
		// about now — and closing on it would retire a card whose session may
		// still be parked. Only a live record may close a card.
		return false, false
	}
	// ⚠️ A REPLACED question is not an ended park. The wrapper holds ONE Question
	// per session, so a second park (a helper's prompt, a second tool call)
	// replaces the first in the record with `closed.by: replaced` — while the
	// replaced park is still waiting in the wrapper's pending registry and its
	// child-side hook still waits on this card. Closing the card here removes the
	// only answer route the replaced park has: `answer_permission` refuses a
	// request id that is not the session's current Question, so the operator
	// cannot answer it and it auto-denies. Leave the card open — the park's own
	// expiry or an answer retires it.
	if cardQuestionLive(item, read) {
		return true, false
	}
	reason := closeReasonForRecord(item, read)
	if heldCard(item) {
		if heldReason, close := heldCardCloseAction(item, reason); close {
			return j.closeHeldUndelivered(ctx, item, heldReason)
		}
		// Pointer-ready held card whose question ended: kept open for the
		// Stop-hook pointer until the 2 h fallback closes it unclaimed.
		if candidate, closed := j.reconcilePointerFallback(ctx, item); closed {
			return candidate, closed
		}
		return true, false
	}
	if _, err := j.store.CloseWithReason(ctx, item.ItemID, reason); err != nil {
		// ⚠️ A tier-manager held card's close is DEFERRED until its answer grace
		// window elapses, so the grace-window answer retry can land while the
		// claim is live. Not an error: the next pass closes it if still
		// unanswered.
		if errors.Is(err, ErrManagerTierCloseDeferred) {
			glog.V(2).Infof(
				"job=%s action=close_deferred item=%s question=%s reason=%s",
				questionReconcileJobName, item.ItemID, item.QuestionID, reason,
			)
			return true, false
		}
		glog.Errorf(
			"job=%s action=close_error item=%s reason=%s error=%v",
			questionReconcileJobName, item.ItemID, reason, err,
		)
		return true, false
	}
	glog.V(2).Infof(
		"job=%s action=close item=%s question=%s reason=%s",
		questionReconcileJobName, item.ItemID, item.QuestionID, reason,
	)
	return true, true
}

// cardQuestionLive reports whether a card's question is still live: the
// record's open question is this card's, or — for a permission card — the
// record closed it because a newer park replaced it (`closed.by: replaced`).
// A replaced park is still waiting in the wrapper's pending registry, and its
// card is the only answer route it has, so the card must stay open.
func cardQuestionLive(item Item, read SessionRecordRead) bool {
	if read.Question != nil && read.Question.IsOpen() && read.Question.ID == item.QuestionID {
		return true
	}
	return item.AnswerMechanism == PermissionAnswerMechanism &&
		read.Closed != nil && read.Closed.QuestionID == item.QuestionID &&
		read.Closed.By == "replaced"
}

// closeReasonForRecord names why a card's question is no longer the record's
// open question. A held card moved on by the operator's own newer prompt gets
// MovedOnCloseReason (SC3): the click had no effect on purpose.
func closeReasonForRecord(item Item, read SessionRecordRead) CloseReason {
	reason := NotOpenQuestionCloseReason
	if read.Closed != nil && read.Closed.QuestionID == item.QuestionID {
		// The record names this question as the last one that closed, so the card
		// is retired with the more precise reason.
		reason = QuestionClosedCloseReason
		if read.Closed.By == "moved-on" {
			reason = MovedOnCloseReason
		}
	}
	return reason
}

// recordSaysMovedOn reports whether the session record closes this card's
// question moved-on (the operator's own newer prompt). The transcript arm
// checks it so the moved_on close in reconcile() is never shadowed by the 2 h
// pointer fallback closing the card as question_closed first.
func (j *questionReconcileJob) recordSaysMovedOn(ctx context.Context, item Item) bool {
	if j.records == nil || j.projector == nil || item.QuestionID == "" {
		return false
	}
	record, ok, err := j.records.Get(ctx, string(item.ProducerID))
	if err != nil || !ok {
		return false
	}
	read := j.projector.Project(record)
	if !read.Live {
		return false
	}
	return read.Closed != nil && read.Closed.QuestionID == item.QuestionID &&
		read.Closed.By == "moved-on"
}

// heldCardCloseAction decides whether a held card closes on the record's
// verdict. A moved-on card closes with its reason; a pointer-ready held card
// stays OPEN — the Stop-hook pointer delivers it at the turn boundary, the turn
// that ended the question is exactly when the hook runs — and is bounded by
// reconcilePointerFallback (2 h).
func heldCardCloseAction(item Item, reason CloseReason) (CloseReason, bool) {
	if reason == MovedOnCloseReason {
		return reason, true
	}
	if PointerReady(item) {
		return "", false
	}
	return reason, true
}

// reconcilePointerFallback closes a pointer-ready held card no Stop hook has
// claimed or consumed within PointerDeliveryFallback (2 h). The claim and
// consumption-receipt guard runs inside the store's close transaction
// (CloseUndeliveredPointerFallback), so a claim landing between this check and
// the close cannot be closed failed_closed.
func (j *questionReconcileJob) reconcilePointerFallback(
	ctx context.Context,
	item Item,
) (bool, bool) {
	if !heldCard(item) || !PointerReady(item) || item.AnsweredAt == nil {
		return false, false
	}
	// ⚠️ The session-ended wait owns a card whose session is gone, and a session
	// that came back keeps its return grace: the 2 h pointer fallback applies
	// only to a live session past any return grace.
	if item.SessionEndedAt != nil {
		return false, false
	}
	if item.SessionReturnedAt != nil && j.clock.Now().Time().Before(
		item.SessionReturnedAt.Time().Add(HeldAnswerReturnGrace),
	) {
		return false, false
	}
	// ⚠️ IsLive is fail-open (an unreadable registry reads as live): the fallback
	// must close only a session PROVEN live. An unknown liveness leaves the card
	// to the session-ended wait (positivelyLive is false for unknown).
	if j.liveness != nil && !j.positivelyLive(ctx, item) {
		return false, false
	}
	if j.clock.Now().Time().Before(
		item.AnsweredAt.Time().Add(PointerDeliveryFallback),
	) {
		return false, false
	}
	closedItem, err := j.store.CloseUndeliveredPointerFallback(
		ctx, item.ItemID, QuestionClosedCloseReason, item.AnsweredAt,
	)
	if err != nil {
		glog.Errorf(
			"job=%s action=close_pointer_fallback_error item=%s error=%v",
			questionReconcileJobName, item.ItemID, err,
		)
		return false, false
	}
	if closedItem == nil || closedItem.State != ClosedState {
		glog.V(2).Infof(
			"job=%s action=close_pointer_fallback_skip item=%s",
			questionReconcileJobName, item.ItemID,
		)
		return false, false
	}
	glog.V(2).Infof(
		"job=%s action=close_pointer_fallback item=%s reason=%s",
		questionReconcileJobName, item.ItemID, QuestionClosedCloseReason,
	)
	return true, true
}

// closeHeldUndelivered closes a held card through the question-ended
// transition, reporting whether it was a candidate and whether it actually
// closed.
//
// ⚠️ The store returns the card UNCHANGED when it is not closeable (a delivered
// or accepted attempt, a stale answer snapshot). Reading the returned state is
// what keeps the log and the closed counter honest — logging `close_undelivered`
// on every tick for a card that never closes hid a stuck loop that re-ran the
// store's work every pass.
func (j *questionReconcileJob) closeHeldUndelivered(
	ctx context.Context,
	item Item,
	reason CloseReason,
) (bool, bool) {
	closedItem, err := j.store.CloseUndeliveredQuestionEnded(
		ctx, item.ItemID, reason, item.AnsweredAt,
	)
	if err != nil {
		glog.Errorf(
			"job=%s action=close_undelivered_error item=%s reason=%s error=%v",
			questionReconcileJobName, item.ItemID, reason, err,
		)
		return true, false
	}
	if closedItem == nil || closedItem.State != ClosedState {
		glog.V(2).Infof(
			"job=%s action=close_undelivered_skip item=%s question=%s reason=%s",
			questionReconcileJobName, item.ItemID, item.QuestionID, reason,
		)
		return true, false
	}
	glog.V(2).Infof(
		"job=%s action=close_undelivered item=%s question=%s reason=%s",
		questionReconcileJobName, item.ItemID, item.QuestionID, reason,
	)
	return true, true
}
