// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the answer-delivery fate and the record of a failed answer.
// It lives beside attention-item.go rather than inside it because that file sits
// at the repository's 2000-line ceiling.

import (
	"context"

	"github.com/bborbe/collection"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// AnswerDelivery is the fate of an item's answer at the delivery layer.
//
// ⚠️ It is NOT the attempt outcome (`delivered` / `failed` / `held` /
// `retried`). An attempt record says what one arm observed on one try; this
// field says what happened to the ANSWER once the delivery layer finished with
// it, and it is the value the board reads to decide whether to show a failure
// reason on the card. [[Attention Item Schema]] § Delivery attempts → The reopen
// contract defines the three values.
//
// Empty means the item has no answer, or an answer written before this field
// existed — never a fourth value. A reader must treat empty as "unknown", not
// as delivered.
type AnswerDelivery string

const (
	// DeliveredAnswerDelivery means the answer reached the asking session.
	DeliveredAnswerDelivery AnswerDelivery = "delivered"
	// FailedReturnedAnswerDelivery means the delivery ended undelivered while
	// the question was still open, and the card was reopened with the failure
	// reason on its row. See FailedAnswer for the answer it preserves.
	FailedReturnedAnswerDelivery AnswerDelivery = "failed_returned"
	// SentUnrecordedAnswerDelivery means the attempt typed (and may have
	// submitted) but no outcome was recorded — the answer may have arrived.
	// ⚠️ It is AMBIGUOUS, not failed: nothing may resend it before
	// reconciliation, and a surface must not flag it as a failure.
	SentUnrecordedAnswerDelivery AnswerDelivery = "sent_unrecorded"
	// FailedClosedAnswerDelivery means the question provably ENDED before the
	// answer could be delivered (the session record no longer holds it open, or
	// the hook's close event cleared its gate), so the card was closed with the
	// operator's answer preserved on it instead of being reopened. The answer
	// never reached the session and there is no menu left to carry it into.
	// ⚠️ Terminal, like the close that carries it: a closed card is never
	// reopened, and the board must not offer answer controls for it.
	FailedClosedAnswerDelivery AnswerDelivery = "failed_closed"
)

// AnswerDeliveries is a collection of AnswerDelivery.
type AnswerDeliveries []AnswerDelivery

// AvailableAnswerDeliveries holds every legal answer delivery.
var AvailableAnswerDeliveries = AnswerDeliveries{
	DeliveredAnswerDelivery,
	FailedReturnedAnswerDelivery,
	SentUnrecordedAnswerDelivery,
	FailedClosedAnswerDelivery,
}

// String returns the answer delivery as a string.
func (a AnswerDelivery) String() string {
	return string(a)
}

// Validate returns an error when the value is not a legal answer delivery.
//
// An empty value validates: it is absent rather than unknown, and every item
// answered before this field existed reads as it.
func (a AnswerDelivery) Validate(ctx context.Context) error {
	if a == "" {
		return nil
	}
	if !AvailableAnswerDeliveries.Contains(a) {
		return errors.Wrapf(ctx, validation.Error, "unknown answer delivery '%s'", a)
	}
	return nil
}

// Contains reports whether the collection holds the given answer delivery.
func (a AnswerDeliveries) Contains(delivery AnswerDelivery) bool {
	return collection.Contains(a, delivery)
}

// FailedAnswer preserves the answer a failed delivery could not carry, so a
// reopened card never loses what the operator said.
//
// ⚠️ It exists because the reopen CLEARS the live answer fields (answered_at,
// answered_by, decision, answer, answers) to make the card answerable again. The
// schema requires the returned card to keep the failed answer's value, answerer
// and time, and the id of the attempt that failed ([[Attention Item Schema]]
// § Delivery attempts → The reopen contract). Folding that into the live fields
// instead would leave the card looking answered.
type FailedAnswer struct {
	// Value is the answer's human-readable content — the decision for a
	// `permission` card, the text or option label otherwise.
	Value string `json:"value,omitempty"`
	// AnsweredBy is the arm that supplied the answer.
	AnsweredBy string `json:"answered_by,omitempty"`
	// AnsweredAt is when the answer arrived.
	AnsweredAt *libtime.DateTime `json:"answered_at,omitempty"`
	// AnswerID is the identity of the failed answer generation, so a receipt
	// naming it can still be matched after the live answer is cleared.
	AnswerID AnswerID `json:"answer_id,omitempty"`
	// AttemptID names the delivery attempt that failed. ⚠️ Empty when the
	// attempt id could not be determined; it is recorded, never invented.
	AttemptID string `json:"attempt_id,omitempty"`
	// Reason is why the delivery failed, as the carrier reported it.
	Reason string `json:"reason,omitempty"`
}
