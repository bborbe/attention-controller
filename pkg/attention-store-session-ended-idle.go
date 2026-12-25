// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// validateReconcileCloseReason refuses an empty or invalid close reason for
// ReconcileSessionEndedHeld. Extracted so the writer stays under the
// cognitive-complexity ceiling.
func validateReconcileCloseReason(ctx context.Context, reason CloseReason) error {
	if reason == "" {
		return errors.Wrapf(ctx, validation.Error, "close reason is required")
	}
	if err := reason.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate close reason failed")
	}
	return nil
}

// sessionEndedWaitIdlePass reports whether this pass has nothing to write for a
// closeable held card: the transcript check did not settle it, the wait is idle
// (see sessionEndedWaitIdle), and the card is not upgrade backlog.
//
// ⚠️ A backlog card already waits, so by its own fields it looks idle, but the
// next pass closes it. Only the stored first-start record tells them apart. When
// that record cannot be read the pass is not idle: the write transaction reads
// it again and reports the error.
func (a *attentionStore) sessionEndedWaitIdlePass(
	ctx context.Context,
	pre *Item,
	reached bool,
) bool {
	if reached || pre == nil || !sessionEndedWaitIdle(*pre, a.currentDateTimeGetter.Now()) {
		return false
	}
	backlog := true
	if err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		cutoff, err := a.storedNoticeCutoff(ctx, tx)
		if err != nil {
			return err
		}
		backlog = cutoff.backlog(*pre)
		return nil
	}); err != nil {
		return false
	}
	return !backlog
}

// sessionEndedWaitIdle reports whether the session-ended wait for item has
// nothing to write on this pass: the wait is running (`session_ended_at` set),
// the card is not a permission prompt, the final bound is not reached, and the
// notice stage is settled — the notice delay has not elapsed yet, the kept
// notice was already raised, or the card is not notice-eligible.
//
// ⚠️ It mirrors the branches of ReconcileSessionEndedHeld's write closure: a
// card in this state makes every branch of the closure a no-op, so opening the
// write transaction only pays bbolt's commit (meta page + fdatasync) for
// nothing. Any state that writes — a reached answer to settle, the first
// sighting to start the wait, the notice to raise, the bound close — returns
// false here and takes the write transaction as before.
func sessionEndedWaitIdle(item Item, now libtime.DateTime) bool {
	if item.SessionEndedAt == nil {
		// The first sighting starts the wait: a write.
		return false
	}
	// A permission prompt dies with the process that asked: it has no wait to
	// advance (its close path is the quiet one, never skipped here).
	if permissionPromptCard(item) {
		return false
	}
	if !now.Time().Before(sessionEndedFinalBound(item).Time()) {
		// The final bound is reached: the close is a write.
		return false
	}
	if now.Time().Before(item.SessionEndedAt.Time().Add(HeldAnswerNoticeDelay)) {
		// The notice delay has not elapsed: the wait is simply running.
		return true
	}
	// Past the notice delay the only write is raising the one kept notice,
	// which raiseKeptAnswerNotice skips when it was already raised or the card
	// is not notice-eligible.
	return item.KeptAnswerNoticeAt != nil || !undeliveredNoticeEligible(item)
}
