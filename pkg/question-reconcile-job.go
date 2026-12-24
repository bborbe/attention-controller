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
	return job.run
}

type questionReconcileJob struct {
	store         QuestionReconcileStore
	records       SessionRecordStore
	projector     SessionRecordProjector
	questionEnded QuestionEndedChecker
	clock         libtime.CurrentDateTime
	interval      libtime.Duration
	grace         libtime.Duration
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
		if item.State == OpenState && j.questionEnded != nil {
			if candidate, didClose := j.reconcileTranscriptEnded(ctx, item); candidate {
				checked++
				if didClose {
					closed++
				}
				continue
			}
		}
		candidate, didClose := j.reconcile(ctx, item)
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
	if read.Question != nil && read.Question.IsOpen() &&
		read.Question.ID == item.QuestionID {
		return true, false
	}
	reason := NotOpenQuestionCloseReason
	if read.Closed != nil && read.Closed.QuestionID == item.QuestionID {
		// The record names this question as the last one that closed, so the card
		// is retired with the more precise reason.
		reason = QuestionClosedCloseReason
	}
	if heldCard(item) {
		return j.closeHeldUndelivered(ctx, item, reason)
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
