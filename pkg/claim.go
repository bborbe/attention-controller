// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// claimBucketName holds one claim per item — the live hook invocation that is
// waiting on that card.
var claimBucketName = libkv.NewBucketName("attention-claims")

// ErrClaimHeld refuses a second claim on an item that already has a live one.
//
// ⚠️ Two hooks waiting on one prompt is the ambiguity `selectItem` already
// refuses, one layer down: whichever hook lost would emit a verdict for a prompt
// it never selected.
var ErrClaimHeld = stderrors.New("claim already held for this item")

// ErrNoLiveClaim refuses an answer that has no live invocation to deliver it to.
var ErrNoLiveClaim = stderrors.New("no live invocation for this item")

// ErrClaimMismatch refuses an answer whose resolver names a different
// invocation than the one holding the item.
//
// ⚠️ This is what stops a held verdict being rebound: a second caller cannot
// attach its own resolver to a decision recorded for another invocation.
var ErrClaimMismatch = stderrors.New("answer resolver does not match the live claim")

// Claim is one live permission-answer invocation.
//
// ⚠️ The identity is the INVOCATION, never the session, the pane or the tool
// call's text: a replacement prompt in the same session or pane shares all three,
// so any of them would let a stale answer reach a new prompt. See
// docs/permission-answer-path.md.
type Claim struct {
	// ItemID is the one card the invocation selected. The claim binds the
	// invocation to that card and to no other.
	ItemID ItemID `json:"item_id"`
	// InvocationID is a UUID the hook mints at start. It is the claim's key half.
	InvocationID string `json:"invocation_id"`
	// ProducerID is the session the prompt was raised in.
	ProducerID ProducerID `json:"producer_id"`
	// ExpectDigest is a digest of the payload prefix the invocation matched, so a
	// card re-pushed with different content cannot inherit this claim.
	ExpectDigest string `json:"expect_digest,omitempty"`
	// StartedAt is when the invocation began; an answer dated before it belongs
	// to an earlier gate.
	StartedAt libtime.DateTime `json:"started_at"`
	// ExpiresAt is when the claim stops being live if the hook never releases it.
	ExpiresAt libtime.DateTime `json:"expires_at"`
}

// InvocationResolverPrefix marks a resolved_by value that names a hook
// invocation rather than an arm.
//
// ⚠️ It is the discriminator the store and the hook both use: an
// invocation-prefixed resolver must match a live claim, while any other
// resolver (a session id, a manager relay) keeps the older, looser rule. See
// docs/permission-answer-path.md.
const InvocationResolverPrefix = "invocation:"

// Resolver is the resolved_by value an answer admitted for this claim carries.
// The store derives it; a caller never supplies it.
func (c Claim) Resolver() string {
	return InvocationResolverPrefix + c.InvocationID
}

// ClaimStore tracks which permission-answer invocations are live.
type ClaimStore interface {
	// Claim registers one invocation against an item. It returns ErrClaimHeld
	// when a live claim already exists for that item.
	Claim(ctx context.Context, claim Claim) (*Claim, error)

	// LiveClaim returns the item's live claim, or nil when there is none or the
	// stored one has expired. An expired claim is removed as a side effect.
	LiveClaim(ctx context.Context, itemID ItemID) (*Claim, error)

	// Release removes the claim when it belongs to invocationID. Releasing an
	// expired or already-released claim is not an error.
	Release(ctx context.Context, itemID ItemID, invocationID string) error
}

type claimStore struct {
	store libkv.StoreTx[string, Claim]
	db    libkv.DB
	clock libtime.CurrentDateTimeGetter
}

// NewClaimStore creates a ClaimStore backed by a libkv database.
func NewClaimStore(db libkv.DB, clock libtime.CurrentDateTimeGetter) ClaimStore {
	return &claimStore{
		store: libkv.NewStoreTx[string, Claim](claimBucketName),
		db:    db,
		clock: clock,
	}
}

// Claim implements ClaimStore.
func (c *claimStore) Claim(ctx context.Context, claim Claim) (*Claim, error) {
	err := c.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		existing, err := c.store.Get(ctx, tx, claim.ItemID.String())
		if err == nil && existing != nil && !c.expired(existing) {
			return errors.Wrapf(ctx, ErrClaimHeld, "item %s already has a live claim", claim.ItemID)
		}
		if err != nil && !isNotFound(err) {
			return errors.Wrap(ctx, err, "read existing claim failed")
		}
		return c.store.Add(ctx, tx, claim.ItemID.String(), claim)
	})
	if err != nil {
		return nil, err
	}
	return &claim, nil
}

// LiveClaim implements ClaimStore.
func (c *claimStore) LiveClaim(ctx context.Context, itemID ItemID) (*Claim, error) {
	var live *Claim
	err := c.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		claim, err := c.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "read claim failed")
		}
		if claim == nil || c.expired(claim) {
			if claim != nil {
				if err := c.store.Remove(ctx, tx, itemID.String()); err != nil {
					return errors.Wrap(ctx, err, "remove expired claim failed")
				}
			}
			return nil
		}
		live = claim
		return nil
	})
	if err != nil {
		return nil, err
	}
	return live, nil
}

// Release implements ClaimStore.
func (c *claimStore) Release(ctx context.Context, itemID ItemID, invocationID string) error {
	return c.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		claim, err := c.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "read claim failed")
		}
		if claim == nil || claim.InvocationID != invocationID {
			// Another invocation owns the claim (or there is none): releasing it
			// would end a wait this caller never registered.
			return nil
		}
		if err := c.store.Remove(ctx, tx, itemID.String()); err != nil {
			return errors.Wrap(ctx, err, "remove claim failed")
		}
		return nil
	})
}

func (c *claimStore) expired(claim *Claim) bool {
	return !c.clock.Now().Time().Before(claim.ExpiresAt.Time())
}
