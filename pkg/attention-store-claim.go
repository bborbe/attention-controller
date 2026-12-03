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

// permissionClaimResolver binds a `permission` answer to the live invocation
// holding the item, inside the answer's OWN transaction.
//
// ⚠️ It runs here, not in the HTTP handler, because a check in a separate
// transaction can be overtaken by a release or an expiry between the check and
// the write. This is the same transaction as the compare-and-set, so an answer
// is either bound to a claim that was live at the instant of the write or it is
// refused.
//
// Three cases, in order:
//
//  1. No live claim — TODAY'S BEHAVIOUR, admitted unchanged. A permission card
//     with no hook waiting (a headless worker's prompt) has no claim to check
//     against, and refusing it would break that release path. This is a KNOWN
//     RESIDUAL, closed only when a stored worker mode lets the store tell a
//     headless card from a tab card; see the task's # Progress.
//  2. Live claim and no resolver supplied (the board's shape) — the store
//     derives `invocation:<id>` itself. A page never supplies one.
//  3. Live claim and a resolver supplied — it must EQUAL that claim. A mismatch
//     is refused rather than overwritten, so a held verdict is never rebound to
//     a different invocation.
func (a *attentionStore) permissionClaimResolver(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	resolvedBy string,
	now libtime.DateTime,
) (string, error) {
	if item.AnswerMechanism != PermissionAnswerMechanism {
		return resolvedBy, nil
	}
	claim, err := a.claims.Get(ctx, tx, item.ItemID.String())
	if err != nil {
		if isNotFound(err) {
			return resolvedBy, nil
		}
		return "", errors.Wrap(ctx, err, "read claim failed")
	}
	if claim == nil || !now.Time().Before(claim.ExpiresAt.Time()) {
		return resolvedBy, nil
	}
	if resolvedBy == "" {
		return claim.Resolver(), nil
	}
	if resolvedBy != claim.Resolver() {
		return "", errors.Wrapf(
			ctx,
			ErrClaimMismatch,
			"item %s is held by %s, not %s",
			item.ItemID,
			claim.Resolver(),
			resolvedBy,
		)
	}
	return resolvedBy, nil
}

// answerTarget loads the item an answer is written to, stamps the store's clock
// and binds a `permission` answer to the item's live claim — all inside the
// caller's transaction.
//
// resolvedBy is a pointer so the guard can rewrite it in place: the resolver the
// store records is derived from the claim, never from the caller, when a claim
// holds the item.
func (a *attentionStore) answerTarget(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	resolvedBy *string,
) (*Item, libtime.DateTime, error) {
	item, err := a.store.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil, libtime.DateTime{}, errors.Wrapf(
				ctx, ErrItemNotFound, "item %s not found", itemID,
			)
		}
		return nil, libtime.DateTime{}, errors.Wrap(ctx, err, "get item failed")
	}
	now := a.currentDateTimeGetter.Now()
	bound, err := a.permissionClaimResolver(ctx, tx, item, *resolvedBy, now)
	if err != nil {
		return nil, libtime.DateTime{}, err
	}
	*resolvedBy = bound
	return item, now, nil
}
