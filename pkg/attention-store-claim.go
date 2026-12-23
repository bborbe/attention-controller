// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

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
//  1. No live claim — TODAY'S BEHAVIOUR, admitted unchanged, EXCEPT for an
//     invocation-prefixed resolver: that names a hook which has stopped waiting,
//     so it is refused rather than recorded. A permission card with no hook
//     waiting (a headless worker's prompt) has no claim to check against, and
//     refusing its session-supplied resolver would break that release path.
//     This is a KNOWN RESIDUAL, closed only when a stored worker mode lets the
//     store tell a headless card from a tab card.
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
			return a.claimlessResolver(ctx, item, resolvedBy)
		}
		return "", errors.Wrap(ctx, err, "read claim failed")
	}
	if claim == nil || !now.Time().Before(claim.ExpiresAt.Time()) {
		return a.claimlessResolver(ctx, item, resolvedBy)
	}
	// ⚠️ The claim names the card by its payload digest, and this is where that
	// becomes a guard: a dedup re-push reuses the item id, so a claim registered
	// for one prompt would otherwise still be live for its replacement. Compared
	// here, in the answer's own transaction, so it cannot be overtaken.
	if claim.ExpectDigest != "" && PayloadDigest(item.Payload) != claim.ExpectDigest {
		return "", errors.Wrapf(
			ctx,
			ErrClaimMismatch,
			"item %s payload changed since invocation %s claimed it",
			item.ItemID,
			claim.InvocationID,
		)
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

// claimlessResolver decides an answer for a permission card with no live claim.
//
// ⚠️ An invocation-prefixed resolver names a hook that is no longer waiting.
// Admitting it would record a verdict for a prompt whose hook has already given
// up, and a replacement prompt could inherit it — exactly the delayed-click race
// this guard exists to close.
//
// A board-shaped answer (no resolver at all) is refused when the card's producer
// has a pane and no claim is live: there is no invocation to release it and the
// pane is the only channel, so recording it would manufacture an answer the
// operator is told landed — the defect measured on card 049c338e (2026-12-03).
// Headless and legacy cards keep the claimless path: the wrapper owns their stdin,
// and a legacy card must not be stranded at deploy time. The board row renders
// `can_release` from the same rule (Item.AnswerDeliverableByBoard), narrowed for a
// legacy card with a resolved pane — so a control the page shows is always a
// decision the store will take, and a stale board tab or a script cannot record
// one the page would refuse to offer. Any other resolver (a session id, a manager
// relay) is an arm answer and keeps the older, looser rule.
func (a *attentionStore) claimlessResolver(
	ctx context.Context,
	item *Item,
	resolvedBy string,
) (string, error) {
	if strings.HasPrefix(resolvedBy, InvocationResolverPrefix) {
		return "", errors.Wrapf(
			ctx,
			ErrClaimMismatch,
			"item %s has no live invocation for %s",
			item.ItemID,
			resolvedBy,
		)
	}
	if resolvedBy == "" && item.State == OpenState && item.AnsweredAt == nil &&
		!item.AdmitsClaimlessAnswer() {
		return "", errors.Wrapf(
			ctx,
			ErrNoLiveClaim,
			"item %s has no live invocation: answer in the pane",
			item.ItemID,
		)
	}
	// ⚠️ A HELD permission card is refused for EVERY board-shaped answer, not
	// only hidden: its gate has not registered, so no answer can be bound to it.
	// Recording one would hand the operator a verdict that can only be refused
	// later, which is the loss this hold removes.
	if resolvedBy == "" && item.GateWaiting() {
		return "", errors.Wrapf(
			ctx,
			ErrGateHeld,
			"item %s is waiting behind another permission prompt of its session — not answerable yet",
			item.ItemID,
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
