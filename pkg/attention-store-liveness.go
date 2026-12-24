// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds isProducerLive, moved out of attention-store-impl.go so that
// file stays under the 2000-line limit.

import (
	"context"

	"github.com/bborbe/errors"
)

// isProducerLive resolves the item's declared liveness model against the
// checker. The producer knows which model it is, so the store never guesses.
//
// ⚠️ Its one caller is the renewal pass (`dueDefaultedKeys`). The read path no
// longer consults liveness at all — a dead subject removes nothing, and
// `expires_at` is the one clock that clears an item — and duplicate suppression
// stopped consulting it for the same reason: with a dead row no longer pruned,
// declining to collapse wrote a second open row for one ask. Liveness now only
// decides whether a defaulted deadline is pushed forward.
func (a *attentionStore) isProducerLive(ctx context.Context, item *Item) (bool, error) {
	model, value, err := item.LivenessRef.Parse(ctx)
	if err != nil {
		return false, errors.Wrap(ctx, err, "parse liveness ref failed")
	}
	switch model {
	case SessionLivenessModel:
		return a.sessionLivenessChecker.IsLive(ctx, value), nil
	case OwnerLivenessModel:
		// ⚠️ Always live, deliberately — a decision, not an oversight. The owner
		// is a subject whose ABSENCE CANNOT BE READ: the session registry deletes
		// an entry on exit, so a human owner who was never registered and an
		// owner that has exited produce the same signal. So this model probes
		// NOTHING, and a re-push always collapses onto the open row.
		return true, nil
	case HeartbeatLivenessModel:
		return a.isHeartbeatFresh(value), nil
	default:
		return false, errors.Wrapf(ctx, ErrInvalidLivenessRef, "unknown model '%s'", model)
	}
}
