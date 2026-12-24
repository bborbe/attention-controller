// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the ANSWER-CONSUMPTION protocol: a producer claims the
// item's current answer generation and receives a lease, then consumes it and
// the store atomically records a durable consumption receipt and settles the
// card. One answer generation has at most one consumption receipt, whichever
// path — a claim/consume or a pane delivery — records it first.
//
// See [[A Board Answer Is Consumed Once Whether the Session Polls It or Has It
// Pushed]] (SC2–SC4) and the design's §7 consumption protocol.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	stderrors "errors"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// answerClaimBucketName holds one answer claim lease per item. The key is the
// item id, so a claim on an item is replaced in place when its lease expired.
var answerClaimBucketName = libkv.NewBucketName("attention-answer-claims")

// answerConsumptionBucketName holds one consumption receipt per item — the
// current answer generation's receipt.
var answerConsumptionBucketName = libkv.NewBucketName("attention-answer-consumptions")

// AnswerClaimLeaseTTL is how long an answer claim lease stays live without a
// consume. An expired lease may be re-claimed; a stale token cannot consume
// after it.
const AnswerClaimLeaseTTL = 2 * time.Minute

// AnswerConsumptionCarrier names the path that recorded a consumption receipt.
type AnswerConsumptionCarrier string

const (
	// AnswerConsumedByClaim is a consume through the claim/consume endpoints.
	AnswerConsumedByClaim AnswerConsumptionCarrier = "claim-consume"
	// AnswerConsumedByDelivery is a pane delivery settled by the watcher arm.
	AnswerConsumedByDelivery AnswerConsumptionCarrier = "pane-delivery"
)

// AnswerConsumptionCarriers is a collection of AnswerConsumptionCarrier.
type AnswerConsumptionCarriers []AnswerConsumptionCarrier

// AvailableAnswerConsumptionCarriers holds every legal carrier.
var AvailableAnswerConsumptionCarriers = AnswerConsumptionCarriers{
	AnswerConsumedByClaim,
	AnswerConsumedByDelivery,
}

// String returns the carrier as a string.
func (c AnswerConsumptionCarrier) String() string {
	return string(c)
}

// Validate returns an error when the carrier is not one of the legal values.
// An empty value validates: it is absent rather than unknown.
func (c AnswerConsumptionCarrier) Validate(ctx context.Context) error {
	if c == "" {
		return nil
	}
	if !AvailableAnswerConsumptionCarriers.Contains(c) {
		return errors.Wrapf(ctx, validation.Error, "unknown answer consumption carrier '%s'", c)
	}
	return nil
}

// Contains reports whether the collection holds the given carrier.
func (c AnswerConsumptionCarriers) Contains(carrier AnswerConsumptionCarrier) bool {
	for _, item := range c {
		if item == carrier {
			return true
		}
	}
	return false
}

// ErrAnswerNotFound refuses a claim or consume on an item that carries no
// answer.
var ErrAnswerNotFound = stderrors.New("item has no answer")

// ErrAnswerClaimHeld refuses a second claim on an item whose live lease is
// held by another session or another answer generation.
var ErrAnswerClaimHeld = stderrors.New("answer already claimed")

// ErrAnswerClaimMissing refuses a consume with no claim on the item.
var ErrAnswerClaimMissing = stderrors.New("no claim for this answer")

// ErrAnswerClaimMismatch refuses a consume whose claim token does not match
// the live claim.
var ErrAnswerClaimMismatch = stderrors.New("claim token does not match the live claim")

// ErrAnswerClaimExpired refuses a consume whose claim lease has expired.
var ErrAnswerClaimExpired = stderrors.New("answer claim lease expired")

// ErrAnswerClaimSession refuses a claim from a session other than the
// answer's target session.
var ErrAnswerClaimSession = stderrors.New("claim session does not match the answer target")

// AnswerClaim is a lease on one answer generation: the producer session that
// claimed it may consume it with ClaimToken before LeaseExpiresAt.
type AnswerClaim struct {
	// ItemID is the item whose answer was claimed. The record's key.
	ItemID ItemID `json:"item_id"`
	// AnswerID is the immutable answer generation this lease is for.
	AnswerID AnswerID `json:"answer_id"`
	// SessionID is the producer session the lease was granted to.
	SessionID string `json:"session_id"`
	// ClaimToken is the lease token a consume must present.
	ClaimToken string `json:"claim_token"`
	// ClaimedAt is when the lease was granted.
	ClaimedAt libtime.DateTime `json:"claimed_at"`
	// LeaseExpiresAt is when the lease stops being live.
	LeaseExpiresAt libtime.DateTime `json:"lease_expires_at"`
}

// Validate returns an error when the claim is malformed.
func (c AnswerClaim) Validate(ctx context.Context) error {
	return validation.All{
		validation.Name("ItemID", validation.NotEmptyString(c.ItemID)),
		validation.Name("AnswerID", c.AnswerID),
		validation.Name("SessionID", SessionID(c.SessionID)),
		validation.Name("ClaimToken", validation.NotEmptyString(c.ClaimToken)),
	}.Validate(ctx)
}

// Live reports whether the lease has not yet expired at now.
func (c AnswerClaim) Live(now libtime.DateTime) bool {
	return c.LeaseExpiresAt.Time().After(now.Time())
}

// AnswerClaimGrant is one claim result: the lease and the answer content it
// covers, both read in the SAME store transaction.
//
// ⚠️ It exists so the lease and the answer text can never describe different
// answer generations: a handler that claimed the lease and then read the item
// in a second transaction could pair a lease for generation G with the content
// of a revision G+1 committed in between.
type AnswerClaimGrant struct {
	Claim      AnswerClaim       `json:"claim"`
	Answer     *Answer           `json:"answer,omitempty"`
	Answers    Answers           `json:"answers,omitempty"`
	Decision   Decision          `json:"decision,omitempty"`
	AnsweredAt *libtime.DateTime `json:"answered_at,omitempty"`
}

// AnswerConsumption is the durable receipt that one answer generation was
// consumed — by a claim/consume or by a pane delivery, whichever recorded it
// first. It is the authoritative record for the answer-generation id.
type AnswerConsumption struct {
	// ItemID is the item whose answer was consumed. The record's key.
	ItemID ItemID `json:"item_id"`
	// AnswerID is the answer generation this receipt names.
	AnswerID AnswerID `json:"answer_id"`
	// SessionID is the producer session that consumed it, when known.
	SessionID string `json:"session_id,omitempty"`
	// ClaimToken is the lease token the consume presented, when it was a
	// claim/consume.
	ClaimToken string `json:"claim_token,omitempty"`
	// Carrier names the path that recorded the receipt.
	Carrier AnswerConsumptionCarrier `json:"carrier,omitempty"`
	// ConsumedAt is when the receipt was recorded.
	ConsumedAt libtime.DateTime `json:"consumed_at"`
}

// Validate returns an error when the receipt is malformed.
func (c AnswerConsumption) Validate(ctx context.Context) error {
	return validation.All{
		validation.Name("ItemID", validation.NotEmptyString(c.ItemID)),
		validation.Name("AnswerID", c.AnswerID),
		validation.Name("Carrier", c.Carrier),
	}.Validate(ctx)
}

// newClaimToken returns a random 128-bit claim token, hex encoded.
func newClaimToken(ctx context.Context) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", errors.Wrap(ctx, err, "read random bytes failed")
	}
	return hex.EncodeToString(buf), nil
}
