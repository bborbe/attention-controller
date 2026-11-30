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
		if item.State != OpenState || item.Target != from {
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
		moved = true
		return nil
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "advance target failed")
	}
	return moved, nil
}
