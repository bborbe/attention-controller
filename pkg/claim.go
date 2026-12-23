// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stderrors "errors"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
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

// ErrGateHeld refuses an answer to a HELD permission card — a prompt queued
// behind another permission prompt of its session whose park has not registered
// yet. No answer can be bound to a gate that does not exist, so the answer is
// refused before it is recorded rather than delivered into a refusal later.
var ErrGateHeld = stderrors.New("permission card is waiting for its gate to register")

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
	// ExpectDigest is PayloadDigest of the card the invocation claimed. The answer
	// guard compares it with the item's CURRENT payload, so a card re-pushed with
	// different content cannot inherit this claim: the digest differs and the
	// answer is refused. Empty is treated as "not recorded" and skips the check,
	// which is what a caller that does not compute one gets.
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
// ⚠️ It is the discriminator the store and the hook both use, and the two rules
// differ by whether a claim is LIVE — not by which arm is answering:
//
//   - live claim: a supplied resolver must EQUAL that claim's, whoever sends it.
//     A manager's own session id is refused, which is why an answering arm must
//     send the item's `invocation_id` (the single-item read exposes it beside
//     `can_release`) rather than its own session.
//   - no live claim: an invocation-prefixed resolver is refused — its hook has
//     stopped waiting — and any other resolver is admitted unchanged.
//
// The earlier wording here ("any other resolver … keeps the older, looser
// rule") described only the second case and read as though it covered both. It
// did not: 102 of 110 woken tier-manager gates posted a session resolver against
// a live claim and were refused 409. See docs/permission-answer-path.md.
const InvocationResolverPrefix = "invocation:"

// PayloadDigest is the digest a claim records for the card it was made on, and
// the value the answer guard compares against the item's CURRENT payload.
//
// ⚠️ It is what makes `ExpectDigest` a guard rather than a note: a dedup re-push
// reuses the item id, so without this comparison a claim registered for one
// prompt would still be live for its replacement. Both sides compute it through
// this one function — the hook when it claims, the store when it answers — so the
// two cannot drift.
func PayloadDigest(payload Payload) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// Resolver is the resolved_by value an answer admitted for this claim carries.
// The store derives it; a caller never supplies it.
func (c Claim) Resolver() string {
	return InvocationResolverPrefix + c.InvocationID
}

// ClaimStore tracks which permission-answer invocations are live.
//
//counterfeiter:generate -o ../mocks/claim-store.go --fake-name ClaimStore . ClaimStore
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

// ClaimStoreOption customises the claim store.
type ClaimStoreOption func(*claimStore)

// WithClaimNotifier makes every claim write signal the board's change notifier.
//
// ⚠️ Load-bearing, not cosmetic: a claim changes what the board serves for the
// row (`can_release` and the invocation id), and the hook claims AFTER the
// card's push has already woken the stream. Without this signal an open board
// keeps rendering "answer in the pane" for a prompt that has just become
// answerable, until an unrelated store write happens to wake it.
func WithClaimNotifier(notifier AttentionChangeNotifier) ClaimStoreOption {
	return func(c *claimStore) {
		c.notifier = notifier
	}
}

type claimStore struct {
	store    libkv.StoreTx[string, Claim]
	db       libkv.DB
	clock    libtime.CurrentDateTimeGetter
	notifier AttentionChangeNotifier
}

// NewClaimStore creates a ClaimStore backed by a libkv database.
func NewClaimStore(
	db libkv.DB,
	clock libtime.CurrentDateTimeGetter,
	options ...ClaimStoreOption,
) ClaimStore {
	c := &claimStore{
		store: libkv.NewStoreTx[string, Claim](claimBucketName),
		db:    db,
		clock: clock,
	}
	for _, option := range options {
		option(c)
	}
	return c
}

// notify signals the board after a write that changed what it serves. A nil
// notifier is the historical behaviour and is what the unit specs use.
func (c *claimStore) notify() {
	if c.notifier != nil {
		c.notifier.Notify()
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
	c.notify()
	return &claim, nil
}

// LiveClaim implements ClaimStore.
//
// ⚠️ The read runs in a READ transaction: the board render calls this once per
// open permission card, and a write lock there would serialise every board read
// against every answer. The expired-claim cleanup is the only write, it is
// best-effort, and it is not required for correctness — Claim overwrites an
// expired claim and Release is idempotent, so a failed cleanup leaves the item
// exactly as it was.
func (c *claimStore) LiveClaim(ctx context.Context, itemID ItemID) (*Claim, error) {
	var live *Claim
	expired := false
	err := c.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		claim, err := c.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "read claim failed")
		}
		if claim == nil {
			return nil
		}
		if c.expired(claim) {
			expired = true
			return nil
		}
		live = claim
		return nil
	})
	if err != nil {
		return nil, err
	}
	if expired {
		c.removeExpired(ctx, itemID)
	}
	return live, nil
}

// removeExpired drops an expired claim, and swallows the failure: see LiveClaim.
func (c *claimStore) removeExpired(ctx context.Context, itemID ItemID) {
	err := c.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return c.store.Remove(ctx, tx, itemID.String())
	})
	if err != nil {
		glog.V(2).Infof("job=claim-store action=remove_expired item=%s error=%v", itemID, err)
		return
	}
	// The card's release control changes the moment the claim is gone.
	c.notify()
}

// Release implements ClaimStore.
func (c *claimStore) Release(ctx context.Context, itemID ItemID, invocationID string) error {
	removed := false
	err := c.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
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
		removed = true
		return nil
	})
	if err != nil {
		return err
	}
	if removed {
		// The row's release control is gone: the board must stop offering it.
		c.notify()
	}
	return nil
}

func (c *claimStore) expired(claim *Claim) bool {
	return !c.clock.Now().Time().Before(claim.ExpiresAt.Time())
}
