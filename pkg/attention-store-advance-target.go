// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// AdvanceTarget moves one open item's target up a tier and rewrites its
// deadline. It reports whether it moved anything.
//
// ⚠️ It is CONDITIONAL on `from`, not an unconditional write. The escalation
// job reads a page and then writes each expired item in its own transaction, so
// an item answered or already moved between the two must not be clobbered: a
// mismatch is not an error, it means someone else decided first. This is the
// same compare-and-set shape `Escalate` uses against a caller identity.
//
// It is NOT the manual `Escalate(itemID, escalatedBy)`: that records who asked
// for an escalation and leaves the target alone. This one changes who is asked,
// which is the only thing that moves a card off a dead manager.
func (a *attentionStore) AdvanceTarget(
	ctx context.Context,
	itemID ItemID,
	from Target,
	to Target,
	escalateAt *libtime.DateTime,
) (bool, error) {
	// Every write drops the cached history page: the answer it would
	// otherwise serve predates this change.
	defer a.historyPage.invalidate()
	moved := false
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				// Pruned between the read and the write: nothing to move.
				return nil
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		// ⚠️ An ANSWERED item is not escalated even while it is HELD: a `permission`
		// card keeps `State == open` with `AnsweredAt` set until its answer is
		// delivered, and climbing it rewrites the `target` AFTER the answer was
		// recorded. Measured 2026-12-28: item 6090b897… was answered at
		// `topic:Echo Sky Run` by the `supervisor` arm (a manager-tier card placed
		// correctly), then the escalation job moved it `topic:Echo Sky Run → fleet`
		// (09:49:45Z) and `fleet → operator` (09:59:55Z) while it stayed held, so
		// the stored record read `target: operator` and the placement control
		// counted a legitimate manager answer as a lower-tier answer to an
		// operator item. An answer settles the question; who else would be asked
		// is no longer a fact to rewrite.
		if item.State != OpenState || item.Target != from || item.AnsweredAt != nil {
			return nil
		}
		// ⚠️ **A TARGET NEVER DESCENDS, and the guard lives here rather than only in
		// the escalation job's arithmetic.** The job climbs by construction, but this
		// is an exported primitive and the schema's guarantee must not depend on every
		// future caller computing `to` correctly. A refused move is not an error: the
		// item stays exactly where it was, which is the fail-safe answer.
		if targetRank(to) < targetRank(from) {
			return nil
		}
		item.Target = to
		item.EscalateAt = escalateAt
		if err := a.putItem(ctx, tx, *item); err != nil {
			return err
		}
		// ⚠️ The old target's queued wake dies WITH the target change, in this same
		// transaction. A pending row names its manager in its key, so moving the
		// card left the old manager's row behind; the drain then re-reads the live
		// item — open and unheld, both still true — and hands the card to a manager
		// the routing had already moved it off, with budget to spare or once the old
		// reservation aged out. Invalidating here is what makes the escalation
		// observable to the drain rather than only to the next typed pass.
		if err := a.clearItemPendingWakes(ctx, tx, itemID); err != nil {
			return err
		}
		moved = true
		return nil
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "advance target failed")
	}
	return moved, nil
}
