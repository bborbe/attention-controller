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

// WithConsumeSettleWriteHook installs a test seam that fails the settlement
// step of a consume inside the consume transaction. Nil in production.
func WithConsumeSettleWriteHook(hook func() error) AttentionStoreOption {
	return consumeSettleWriteHookOption{hook: hook}
}

type consumeSettleWriteHookOption struct {
	hook func() error
}

func (o consumeSettleWriteHookOption) applyAttentionStoreOption(store *attentionStore) {
	store.consumeSettleWriteHook = o.hook
}

// ClaimAnswer grants sessionID a lease on the item's current answer
// generation identified by answerID.
//
// The check, the write and the answer content read run in ONE transaction, so
// two concurrent claims yield exactly one lease (the loser gets
// ErrAnswerClaimHeld) and the returned grant always pairs the lease with the
// answer text of the same answer generation. A claim repeated by the same
// session for the same answer generation returns the live lease rather than a
// second one. A claim whose answer id is not the item's current generation is
// refused (ErrAnswerSuperseded) — a revised answer has a new id.
func (a *attentionStore) ClaimAnswer(
	ctx context.Context,
	itemID ItemID,
	answerID AnswerID,
	sessionID string,
) (*AnswerClaimGrant, error) {
	var result *AnswerClaimGrant
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.answerForConsumption(ctx, tx, itemID, answerID)
		if err != nil {
			return err
		}
		if err := requireClaimSession(ctx, item, itemID, sessionID); err != nil {
			return err
		}
		now := a.currentDateTimeGetter.Now()
		existing, live, err := a.liveAnswerClaim(ctx, tx, itemID, answerID, now)
		if err != nil {
			return err
		}
		if live {
			if existing.SessionID == sessionID {
				result = answerClaimGrant(item, *existing)
				return nil
			}
			return errors.Wrapf(
				ctx,
				ErrAnswerClaimHeld,
				"item %s answer is already claimed",
				itemID,
			)
		}
		claim, err := newAnswerClaim(ctx, itemID, answerID, sessionID, now)
		if err != nil {
			return err
		}
		if err := a.answerClaims.Add(ctx, tx, itemID.String(), claim); err != nil {
			return errors.Wrap(ctx, err, "add answer claim failed")
		}
		result = answerClaimGrant(item, claim)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// answerClaimGrant pairs the lease with the answer content read in the same
// transaction, so the two can never describe different generations.
func answerClaimGrant(item *Item, claim AnswerClaim) *AnswerClaimGrant {
	return &AnswerClaimGrant{
		Claim:      claim,
		Answer:     item.Answer,
		Answers:    item.Answers,
		Decision:   item.Decision,
		AnsweredAt: item.AnsweredAt,
	}
}

// ConsumeAnswer records the consumption receipt for the claimed answer and
// settles the card in ONE store transaction: the receipt, the item's
// open→answered transition and the pending-delivery entry's delivered state
// commit together, so consumption and settlement can never diverge.
//
// Repeating a successful consume returns the previous receipt. A stale claim
// token, an expired lease, a missing claim or an answer id that is not the
// item's current generation is refused — an old receipt cannot settle a
// subsequently revised answer.
func (a *attentionStore) ConsumeAnswer(
	ctx context.Context,
	itemID ItemID,
	answerID AnswerID,
	claimToken string,
) (*AnswerConsumption, error) {
	defer a.historyPage.invalidate()
	var result *AnswerConsumption
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.answerForConsumption(ctx, tx, itemID, answerID)
		if err != nil {
			return err
		}
		now := a.currentDateTimeGetter.Now()
		existing, found, err := a.existingConsumption(ctx, tx, itemID, answerID)
		if err != nil {
			return err
		}
		if found {
			// A successful consume is idempotent: a repeat returns the previous
			// receipt and changes nothing.
			result = existing
			return nil
		}
		claim, err := a.liveConsumeClaim(ctx, tx, itemID, answerID, claimToken, now)
		if err != nil {
			return err
		}
		receipt := AnswerConsumption{
			ItemID:     itemID,
			AnswerID:   answerID,
			SessionID:  claim.SessionID,
			ClaimToken: claim.ClaimToken,
			Carrier:    AnswerConsumedByClaim,
			ConsumedAt: now,
		}
		if err := a.writeConsumption(ctx, tx, receipt); err != nil {
			return err
		}
		if err := a.answerClaims.Remove(ctx, tx, itemID.String()); err != nil {
			return errors.Wrap(ctx, err, "remove answer claim failed")
		}
		if err := a.settleConsumedItem(ctx, tx, item, now); err != nil {
			return err
		}
		result = &receipt
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// AnswerConsumptionFor returns the item's consumption receipt, or nil when the
// item has none.
func (a *attentionStore) AnswerConsumptionFor(
	ctx context.Context,
	itemID ItemID,
) (*AnswerConsumption, error) {
	var result *AnswerConsumption
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		receipt, err := a.answerConsumptions.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "get answer consumption failed")
		}
		result = receipt
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// AnswerClaimFor returns the item's stored answer claim, or nil when none is
// stored. The caller decides liveness against its own clock (see
// AnswerClaim.Live) and whether the claim belongs to the item's current answer
// generation.
//
// ⚠️ It is the read the delivery arm needs: an answer a session has already
// claimed through the Stop-hook pointer route must not be typed into the pane
// as well (at most once across routes).
func (a *attentionStore) AnswerClaimFor(
	ctx context.Context,
	itemID ItemID,
) (*AnswerClaim, error) {
	var result *AnswerClaim
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		claim, err := a.answerClaims.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "get answer claim failed")
		}
		result = claim
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// answerForConsumption reads the item and validates the claim/consume premise:
// the item exists, carries an answer, and that answer is the generation the
// caller names.
func (a *attentionStore) answerForConsumption(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	answerID AnswerID,
) (*Item, error) {
	item, err := a.store.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil, errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
		}
		return nil, errors.Wrap(ctx, err, "get item failed")
	}
	if item.AnsweredAt == nil || item.AnswerID == "" {
		return nil, errors.Wrapf(ctx, ErrAnswerNotFound, "item %s has no answer", itemID)
	}
	if item.AnswerID != answerID {
		return nil, errors.Wrapf(
			ctx,
			ErrAnswerSuperseded,
			"item %s answer is %s, not %s",
			itemID,
			item.AnswerID,
			answerID,
		)
	}
	return item, nil
}

// requireClaimSession refuses a claim from a session other than the answer's
// target session.
func requireClaimSession(ctx context.Context, item *Item, itemID ItemID, sessionID string) error {
	target, ok := itemSessionID(ctx, *item)
	if !ok || target != sessionID {
		return errors.Wrapf(
			ctx,
			ErrAnswerClaimSession,
			"item %s targets %q, not %q",
			itemID,
			target,
			sessionID,
		)
	}
	return nil
}

// liveAnswerClaim returns the item's live claim when it belongs to answerID.
//
// ⚠️ A lease belongs to its answer generation: a live claim on a DIFFERENT
// answer id is superseded by a revised answer and is not returned, so the
// revised answer can be claimed with a fresh lease.
func (a *attentionStore) liveAnswerClaim(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	answerID AnswerID,
	now libtime.DateTime,
) (*AnswerClaim, bool, error) {
	existing, err := a.answerClaims.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil, false, nil
		}
		return nil, false, errors.Wrap(ctx, err, "get answer claim failed")
	}
	if existing == nil || !existing.Live(now) || existing.AnswerID != answerID {
		return nil, false, nil
	}
	return existing, true, nil
}

// newAnswerClaim builds and validates a fresh lease.
func newAnswerClaim(
	ctx context.Context,
	itemID ItemID,
	answerID AnswerID,
	sessionID string,
	now libtime.DateTime,
) (AnswerClaim, error) {
	token, err := newClaimToken(ctx)
	if err != nil {
		return AnswerClaim{}, errors.Wrap(ctx, err, "new claim token failed")
	}
	claim := AnswerClaim{
		ItemID:         itemID,
		AnswerID:       answerID,
		SessionID:      sessionID,
		ClaimToken:     token,
		ClaimedAt:      now,
		LeaseExpiresAt: now.Add(libtime.Duration(AnswerClaimLeaseTTL)),
	}
	if err := claim.Validate(ctx); err != nil {
		return AnswerClaim{}, errors.Wrap(ctx, err, "validate answer claim failed")
	}
	return claim, nil
}

// existingConsumption returns the item's receipt when it belongs to answerID.
func (a *attentionStore) existingConsumption(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	answerID AnswerID,
) (*AnswerConsumption, bool, error) {
	existing, err := a.answerConsumptions.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil, false, nil
		}
		return nil, false, errors.Wrap(ctx, err, "get answer consumption failed")
	}
	if existing == nil || existing.AnswerID != answerID {
		return nil, false, nil
	}
	return existing, true, nil
}

// liveConsumeClaim returns the live claim a consume must present: present,
// bound to this answer generation and token, and not expired.
func (a *attentionStore) liveConsumeClaim(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	answerID AnswerID,
	claimToken string,
	now libtime.DateTime,
) (*AnswerClaim, error) {
	claim, err := a.answerClaims.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil, errors.Wrapf(ctx, ErrAnswerClaimMissing, "item %s has no claim", itemID)
		}
		return nil, errors.Wrap(ctx, err, "get answer claim failed")
	}
	if claim.AnswerID != answerID || claim.ClaimToken != claimToken {
		return nil, errors.Wrapf(
			ctx,
			ErrAnswerClaimMismatch,
			"item %s claim does not match",
			itemID,
		)
	}
	if !claim.Live(now) {
		return nil, errors.Wrapf(ctx, ErrAnswerClaimExpired, "item %s claim expired", itemID)
	}
	return claim, nil
}

// writeConsumption validates and stores one receipt.
func (a *attentionStore) writeConsumption(
	ctx context.Context,
	tx libkv.Tx,
	receipt AnswerConsumption,
) error {
	if err := receipt.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate answer consumption failed")
	}
	if err := a.answerConsumptions.Add(ctx, tx, receipt.ItemID.String(), receipt); err != nil {
		return errors.Wrap(ctx, err, "add answer consumption failed")
	}
	return nil
}

// settleConsumedItem moves a held item to `answered`, records the delivered
// fate, and marks a waiting pending-delivery entry delivered — all inside the
// caller's transaction, so the receipt and the settlement commit together.
func (a *attentionStore) settleConsumedItem(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	now libtime.DateTime,
) error {
	// Test seam: abort the settlement inside the transaction so a spec can prove
	// the receipt written earlier in this same transaction rolls back with it.
	if a.consumeSettleWriteHook != nil {
		if err := a.consumeSettleWriteHook(); err != nil {
			return errors.Wrap(ctx, err, "consume settle write hook failed")
		}
	}
	if item.State == OpenState && item.AnsweredAt != nil {
		if err := a.settleConsumedOpenItem(ctx, tx, item); err != nil {
			return err
		}
	}
	// The kept-answer notice closes inside putItem on the settled state
	// (closeKeptNoticeOnTerminalState), gated on the consumption itself — a
	// command-approval card settles `answered` with no delivered fate.
	return a.markPendingDelivered(ctx, tx, item.ItemID, now)
}

// settleConsumedOpenItem moves a consumed held item to `answered` and records
// the delivered fate, inside the caller's transaction.
func (a *attentionStore) settleConsumedOpenItem(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
) error {
	if err := ValidateTransition(ctx, OpenState, AnsweredState); err != nil {
		return err
	}
	item.State = AnsweredState
	if !itemHasNoDeliverableSession(*item) && !IsCommandApprovalCard(*item) {
		item.AnswerDelivery = DeliveredAnswerDelivery
	}
	if err := a.putItem(ctx, tx, *item); err != nil {
		return errors.Wrap(ctx, err, "update item failed")
	}
	return nil
}

// recordDeliveryConsumption writes the consumption receipt for the item's
// current answer generation when none exists for it.
//
// ⚠️ It is what makes a pane delivery and a claim/consume converge on ONE
// receipt: whichever path writes first wins and the other leaves the existing
// receipt untouched, keyed on the answer id (a revised answer has a new id).
func (a *attentionStore) recordDeliveryConsumption(
	ctx context.Context,
	tx libkv.Tx,
	item Item,
	now libtime.DateTime,
) error {
	if item.AnsweredAt == nil || item.AnswerID == "" {
		return nil
	}
	existing, found, err := a.existingConsumption(ctx, tx, item.ItemID, item.AnswerID)
	if err != nil {
		return err
	}
	if found && existing != nil {
		return nil
	}
	sessionID, _ := itemSessionID(ctx, item)
	return a.writeConsumption(ctx, tx, AnswerConsumption{
		ItemID:     item.ItemID,
		AnswerID:   item.AnswerID,
		SessionID:  sessionID,
		Carrier:    AnswerConsumedByDelivery,
		ConsumedAt: now,
	})
}
