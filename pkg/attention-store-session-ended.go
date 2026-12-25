// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the SESSION-ENDED wait for a HELD card: the answer an
// operator gave stays deliverable while the session that asked is gone, so a
// session restart does not destroy it. The wait starts when the session ends
// (`session_ended_at` on the item; attention-store-ended-wait.go decides where it
// starts), the operator is told at HeldAnswerNoticeDelay that the answer is still
// kept, and the card closes `failed_closed` at the final bound. It lives beside
// attention-store-hold.go rather than inside it because that file is near the
// repository's line ceiling.

import (
	"context"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// HeldAnswerNoticeDelay is how long a held answer waits for its ended session
// to come back before the operator is told it is still kept.
//
// ⚠️ Thirty minutes is two goal-manager ticks (the manager loop ticks every
// 15 min), so a restart/resume that arrives on a manager tick still lands
// before the notice; the measured real case resumed 2 min after SessionEnd.
const HeldAnswerNoticeDelay = 30 * time.Minute

// HeldAnswerSessionReturnBound is how long a held answer stays deliverable
// after its session ended. The final bound is the LATER of this and the card's
// own expiry (see sessionEndedFinalBound), so an answer always gets the full
// wait from the end of the session and the kept notice always comes first.
const HeldAnswerSessionReturnBound = 24 * time.Hour

// HeldAnswerReturnGrace is how long a held card is protected from the
// question-ended close after its ended session is seen alive again.
//
// ⚠️ The SessionStart drain runs synchronously at session start, so the answer
// is taken within seconds of the session coming back; five minutes covers a
// slow session boot and the reconciler's 15 s pass with headroom. After it the
// normal question-ended rule applies — a session that never came back (or came
// back and did not take the answer) must not keep its held card open silently.
const HeldAnswerReturnGrace = 5 * time.Minute

// MarkSessionEnded records that the asking session ended while this card held
// an answer, starting the wait for the session to come back.
//
// First-write-wins: a second sighting of the same end (the reconciler's next
// pass) keeps the first time, so the SessionEnd record's own time survives. A
// card that is not held is returned unchanged. The field is cleared when the
// session is seen alive again (ClearSessionEnded), so a second end after a
// return starts a new wait.
func (a *attentionStore) MarkSessionEnded(
	ctx context.Context,
	itemID ItemID,
	at *libtime.DateTime,
) (*Item, error) {
	defer a.historyPage.invalidate()
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		result = item
		if !heldCard(*item) {
			return nil
		}
		// ⚠️ A replayed or late SessionEnd record whose own time is NOT LATER
		// than the last known return is ignored: the session came back after
		// that end, so arming the wait from the old instant would drop the
		// return grace and run the 24 h bound from the old time. A nil `at`
		// keeps the clock fallback below.
		if at != nil && item.SessionReturnedAt != nil &&
			!at.Time().After(item.SessionReturnedAt.Time()) {
			glog.V(2).Infof(
				"job=attention-store action=session_ended_ignored item=%s at=%s returned=%s",
				item.ItemID,
				at.Time().UTC().Format(time.RFC3339),
				item.SessionReturnedAt.Time().UTC().Format(time.RFC3339),
			)
			return nil
		}
		if item.SessionEndedAt != nil {
			return nil
		}
		now := a.currentDateTimeGetter.Now()
		if at == nil {
			at = &now
		}
		item.SessionEndedAt = at
		item.KeptAnswerNoticeAt = nil
		// ⚠️ SessionReturnedAt is KEPT: it is the comparison instant that makes
		// a replayed old end harmless for as long as the card is held.
		if err := a.putItem(ctx, tx, *item); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		result = item
		glog.V(2).Infof(
			"job=attention-store action=session_ended item=%s at=%s",
			item.ItemID,
			at.Time().UTC().Format(time.RFC3339),
		)
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "mark session ended failed")
	}
	return result, nil
}

// ClearSessionEnded drops the session-ended time when the session is seen alive
// again, so the next end starts a new wait. A card with no session-ended time
// is returned unchanged.
func (a *attentionStore) ClearSessionEnded(
	ctx context.Context,
	itemID ItemID,
) (*Item, error) {
	defer a.historyPage.invalidate()
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		result = item
		if item.SessionEndedAt == nil && item.KeptAnswerNoticeAt == nil {
			return nil
		}
		// The kept-answer notice time is cleared WITH the wait start, so a
		// second end after a return may raise a new kept-answer notice.
		now := a.currentDateTimeGetter.Now()
		item.SessionEndedAt = nil
		item.KeptAnswerNoticeAt = nil
		item.SessionReturnedAt = &now
		if err := a.putItem(ctx, tx, *item); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		result = item
		glog.V(2).Infof(
			"job=attention-store action=session_returned item=%s",
			item.ItemID,
		)
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "clear session ended failed")
	}
	return result, nil
}

// ReconcileSessionEndedHeld applies the session-ended wait to ONE held card
// whose session is positively gone:
//
//   - a permission prompt closes `failed_closed` without a notice, and so does a
//     card the first start listed as upgrade backlog;
//   - the first sighting stores `session_ended_at` on the item and keeps the card
//     open;
//   - past HeldAnswerNoticeDelay the answer joins the grouped notice as kept and
//     the card stays open with the answer deliverable;
//   - past the final bound (the later of the card's expiry and
//     session_ended_at + HeldAnswerSessionReturnBound) the card closes
//     `failed_closed` and its entry on that notice moves to lost.
//
// A transcript that already holds the rendered answer line settles the card
// delivered instead of closing it undelivered: the answer did reach its
// session, so it is not a loss. Every other shape (closed, delivered, accepted,
// un-answered, ambiguous, stale answered_at) is returned unchanged.
func (a *attentionStore) ReconcileSessionEndedHeld(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	if err := validateReconcileCloseReason(ctx, reason); err != nil {
		return nil, err
	}
	// ⚠️ The cheap read-only precheck runs FIRST: the transcript read (file I/O)
	// and the write transaction are pointless when the card is not closeable
	// (same shape as CloseUndeliveredQuestionEnded).
	pre, closeable, err := a.questionEndedCandidateRead(ctx, itemID, expectedAnsweredAt)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "reconcile session ended held card failed")
	}
	if !closeable {
		return pre, nil
	}
	// ⚠️ The transcript read is file I/O and runs BEFORE the write transaction,
	// never under bbolt's single writer lock (same rule as
	// CloseUndeliveredQuestionEnded).
	reached := a.answerReachedTranscript(pre)
	// ⚠️ An IDLE wait opens no write transaction. bbolt commits the transaction
	// even when the closure writes nothing (meta page + fdatasync), and the
	// closure's idle branches (the notice is not due yet, the notice was
	// already raised, or the card is not notice-eligible) all write nothing
	// for a card that is not upgrade backlog:
	// measured on the v0.180.16 profile 2026-12-25, 53 held cards in the wait
	// each paid an empty commit on every 15 s tick — 12.35 s of 13.37 % of one
	// core. The closure re-checks everything it writes, so skipping the pass
	// here only defers a write the closure would not have made anyway.
	if a.sessionEndedWaitIdlePass(ctx, pre, reached) {
		return pre, nil
	}
	// ⚠️ Only a pass that OPENS the write transaction drops the cached history
	// page. An idle pass writes nothing, and invalidating on it made the page
	// cache miss on nearly every poll: measured on the v0.181.3 400 s profile
	// 2026-12-25, walkHistoryPage 1.40 s of 17.39 s samples (8.05 %) — a few
	// held cards in the wait were enough to invalidate the cache every 15 s
	// tick between the history pollers' 60 s reads.
	defer a.historyPage.invalidate()
	var result *Item
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, closeable, lastRefusal, err := a.questionEndedCandidate(
			ctx, tx, itemID, expectedAnsweredAt,
		)
		if err != nil {
			return err
		}
		result = item
		if !closeable {
			return nil
		}
		now := a.currentDateTimeGetter.Now()
		// ⚠️ The transcript check runs BEFORE the wait is started: a card whose
		// answer already reached its session is settled delivered on the first
		// sighting too, not only on the pass after the wait began.
		if reached {
			return a.settleReachedAnswer(ctx, tx, item, now)
		}
		cutoff, err := a.storedNoticeCutoff(ctx, tx)
		if err != nil {
			return err
		}
		return a.advanceEndedWait(ctx, tx, item, endedWait{
			reason:      reason,
			lastRefusal: lastRefusal,
			cutoff:      cutoff,
			now:         now,
		})
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "reconcile session ended held card failed")
	}
	return result, nil
}

// sessionEndedFinalBound is when a held answer's wait ends: the LATER of the
// card's own expiry and session_ended_at + HeldAnswerSessionReturnBound, so a
// card already near its expiry when the session ended still gets the full wait
// from the end of the session, and the kept notice always comes first.
func sessionEndedFinalBound(item Item) libtime.DateTime {
	expiry := effectiveExpiresAt(&item).Time()
	if item.SessionEndedAt == nil {
		return libtime.DateTime(expiry)
	}
	fromEnd := item.SessionEndedAt.Time().Add(HeldAnswerSessionReturnBound)
	if fromEnd.After(expiry) {
		return libtime.DateTime(fromEnd)
	}
	return libtime.DateTime(expiry)
}

// settleReachedAnswer settles a held card whose answer is already in its
// session's transcript: the answer arrived by another route, so it is delivered
// and not a loss. The pending-delivery entry is marked delivered in the same
// transaction so no arm keeps trying, and any kept-answer notice is closed.
func (a *attentionStore) settleReachedAnswer(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	now libtime.DateTime,
) error {
	if err := a.settleAnswerItem(ctx, tx, item); err != nil {
		return err
	}
	if err := a.markPendingDelivered(ctx, tx, item.ItemID, now); err != nil {
		return err
	}
	glog.V(2).Infof(
		"job=attention-store action=answer_reached_transcript item=%s settled=delivered",
		item.ItemID,
	)
	return nil
}

// markPendingDelivered moves a waiting pending-delivery entry to delivered; a
// missing or already-terminal entry is a no-op.
func (a *attentionStore) markPendingDelivered(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	now libtime.DateTime,
) error {
	pending, err := a.pendingDeliveries.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return errors.Wrap(ctx, err, "get pending delivery failed")
	}
	if pending.Status != PendingWaiting {
		return nil
	}
	pending.Status = PendingDelivered
	pending.ReasonCode = ""
	pending.Reason = ""
	pending.UpdatedAt = &now
	if err := pending.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate pending delivery failed")
	}
	return a.pendingDeliveries.Add(ctx, tx, itemID.String(), *pending)
}

// keptAnswerNoticePayload renders the notice raised while the answer is still
// kept: it says the answer will be delivered when the session starts again, not
// that it must be given again. It never carries the answer text.
func keptAnswerNoticePayload(sessionID, question string) string {
	return "Answer kept — session " + shortID(sessionID) + ": " +
		shortNoticeQuestion(question) +
		" — the session ended before delivery; your answer is kept and will be delivered when the session starts again"
}

// keptAnswerNoticeContext explains the wait on the kept-answer notice: the
// asking session, the close reason, the last refusal and the REAL close bound
// (the later of the card's expiry and 24 h after the end, so a longer-lived
// card is not promised an earlier close than it gets). No answer text.
func keptAnswerNoticeContext(
	sessionID string,
	itemID ItemID,
	reason CloseReason,
	lastRefusal string,
	bound libtime.DateTime,
) string {
	text := "Session " + sessionID + " ended before your answer to item " +
		itemID.String() + " could be delivered (" + reason.String() + "). " +
		"The card stays open and your answer is kept — it will be delivered when " +
		"the session starts again. If the session does not come back, the card " +
		"closes and this notice is updated to say the answer did not arrive — at " +
		bound.Time().UTC().Format(time.RFC3339) + "."
	if refusal := strings.TrimSpace(lastRefusal); refusal != "" {
		text += " Last refusal: " + refusal + "."
	}
	return text
}

// closeKeptNoticeOnTerminalState takes a card that reached a CLOSED or ANSWERED
// (settled) state off the grouped notice, inside the same transaction as the
// write. A card whose answer was cleared (a reopen after a failed delivery) leaves
// it too: there is no answer left to report.
//
// ⚠️ It is called from putItem because that is the ONE place every transition to
// a closed or settled state passes through — the board's corner-X close, the
// duplicate close, the question-ended and final-bound closes, the expiry/sweep
// closes and every settle path alike — so a new close path cannot forget it.
//
// ⚠️ A question-ended close (answer_delivery failed_closed) is the ONE
// exception: its own transaction moves the entry to lost (see
// moveNoticeMemberToLost), so removing it here first would close the notice and
// open a second one.
func (a *attentionStore) closeKeptNoticeOnTerminalState(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	previous *Item,
) error {
	answerCleared := previous != nil && previous.AnsweredAt != nil && item.AnsweredAt == nil
	if item.State != ClosedState && item.State != AnsweredState && !answerCleared {
		return nil
	}
	if item.AnswerDelivery == FailedClosedAnswerDelivery {
		return nil
	}
	reason := CloseReason("")
	if item.AnswerDelivery == DeliveredAnswerDelivery {
		reason = AnswerDeliveredCloseReason
	}
	return a.removeNoticeMember(
		ctx, tx, item.ItemID, a.currentDateTimeGetter.Now(), reason,
	)
}
