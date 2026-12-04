// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// resolveTarget computes the two fields the controller owns and no producer
// may set: the tier that must answer the item, and the instant it climbs one
// tier.
//
// ⚠️ `operator_only` is the producer's ONE lever over routing, and it wins over
// everything: an operator-only card targets the operator with no `escalate_at`,
// because there is no tier above the operator to climb to. It is a boolean, not
// a free-form target, so a producer can say "this is yours" and never "this
// goes to that manager".
//
// ⚠️ "No session" is not "no producer": a cron job, a dark-factory run and a k8s
// agent all have a producer and no session, and the resolver sends them to the
// fleet. The operator is reserved for a card that resolves to nothing at all —
// no resolver attached, no producer named, or a resolver error — which is the
// fail-open direction: an unresolvable card is the operator's, never nobody's.
//
// ⚠️ It is called BEFORE the write transaction, never inside it: `ownerTier`
// reads the spawn ledger, which is this same Bolt DB, so a resolution taken
// under `db.Update` nests a `db.View` under the write lock and fails. See Push.
func (a *attentionStore) resolveTarget(
	ctx context.Context,
	request PushRequest,
	now libtime.DateTime,
) (Target, *libtime.DateTime) {
	if request.OperatorOnly || a.ownerTier == nil {
		return OperatorTarget, nil
	}
	if request.ProducerID == "" && request.ProducerKind == "" {
		return OperatorTarget, nil
	}
	// Operator-tier forms target the operator even when a manager owns the session.
	if requestIsOperatorTier(request) {
		return OperatorTarget, nil
	}
	target, ok := a.ownerTier.OwnerTier(ctx, ownerTierSessionID(request))
	if !ok || target.IsOperator() {
		return UndeterminedTarget, nil
	}
	// ⚠️ The lift keys on the PRODUCER session, not the liveness subject: the
	// wake pass drops a self-produced card by `item.ProducerID`, so a manager
	// that raises a card under a worker's liveness ref would otherwise still
	// land on its own tier. Ownership resolution above stays liveness-based.
	if lifter, lifts := a.ownerTier.(interface {
		NextTier(context.Context, string, Target) (Target, bool)
	}); lifts {
		if next, lifted := lifter.NextTier(ctx, producerSessionID(request), target); lifted {
			target = next
		}
	}
	after, escalates := target.EscalateAfter()
	if !escalates {
		return target, nil
	}
	escalateAt := now.Add(after)
	return target, &escalateAt
}

// newItem builds a fresh item in the open state. The store owns ItemID, State,
// CreatedAt and the answer fields; the producer owns everything else.
//
// ⚠️ `createdAt`, `target` and `escalateAt` are resolved by the caller, BEFORE
// the write transaction: `resolveTarget` reads the spawn ledger, which is this
// same Bolt DB, and a nested read under the write lock fails silently. See Push.
func (a *attentionStore) newItem(
	ctx context.Context,
	request PushRequest,
	createdAt libtime.DateTime,
	target Target,
	escalateAt *libtime.DateTime,
) (*Item, error) {
	itemID, err := a.itemIDGenerator.Generate(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "generate item id failed")
	}
	expiresAt, defaulted := expiresAtOrDefault(request.ExpiresAt, createdAt)
	item := &Item{
		ItemID:            itemID,
		ProducerID:        request.ProducerID,
		ProducerKind:      request.ProducerKind,
		ProvenanceClass:   request.ProvenanceClass,
		LivenessRef:       request.LivenessRef,
		DedupKey:          request.DedupKey,
		InterruptClass:    request.InterruptClass,
		Risk:              request.Risk,
		Payload:           request.Payload,
		Context:           request.Context,
		AnswerMechanism:   request.AnswerMechanism,
		Options:           request.Options,
		AnswerCardinality: request.AnswerCardinality,
		Questions:         request.Questions,
		RequestID:         request.RequestID,
		WorkerMode:        request.WorkerMode,
		State:             OpenState,
		CreatedAt:         createdAt,
		AskedAt:           askedAtOrNil(request.AskedAt),
		ExpiresAt:         expiresAt,
		Target:            target,
		EscalateAt:        escalateAt,
		// Recorded so the renewal pass can tell this deadline from a producer's
		// own TTL. See Item.ExpiresAtDefaulted.
		ExpiresAtDefaulted: defaulted,
	}
	if err := item.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate item failed")
	}
	return item, nil
}
