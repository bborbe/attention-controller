// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
)

// refuseResolverWithoutVerdict refuses an answer that names a resolver but
// carries no verdict.
//
// It is called from `Answer` after the transition gate and before anything is
// stamped, so a refused write leaves the item exactly as it was — it has NOT
// flipped to answered carrying nothing.
//
// The rule and its schema ground are stated on ErrResolverWithoutVerdict;
// resolverWithoutVerdictRefused below implements it and names the exemptions.
func refuseResolverWithoutVerdict(
	ctx context.Context,
	item *Item,
	answeredBy, resolvedBy string,
	decision Decision,
	answer *Answer,
	answers Answers,
) error {
	if !resolverWithoutVerdictRefused(item, answeredBy, resolvedBy, decision, answer, answers) {
		return nil
	}
	return errors.Wrapf(
		ctx,
		ErrResolverWithoutVerdict,
		"resolved_by %q carries no decision, answer or answers", resolvedBy,
	)
}

// resolverWithoutVerdictRefused reports whether an answer names a resolver but
// carries no verdict.
//
// Four exemptions, each inherited from the schema or from an existing contract
// rather than invented here:
//
//  1. The verdict may already be ON the record. An arm's second write on a
//     `permission` card attaches the resolver the release path reads, and the
//     verdict there is the operator's — `Answer`'s own Decision guard exists so
//     that write cannot overwrite it. The rule is that a resolver must accompany
//     a verdict, arriving now or already recorded; it is not that the verdict
//     must arrive in the same body.
//  2. An operator arm's bare settle is a real answer — the operator's own relay
//     carries no verdict to give — and refusing it would delete the operator's
//     own path. Silence 23's rule is the reason: "a gate the product's primary
//     flow cannot satisfy is not a fix; it is the feature deleted."
//  3. An `ack` answer mechanism asks nothing, so a verdict is not a thing it
//     can carry; it is out of reach by mechanism rather than by exception.
//  4. An empty `resolvedBy` claims no resolver, so the combination cannot arise.
//     This is also what leaves every pre-`resolved_by` record readable.
func resolverWithoutVerdictRefused(
	item *Item,
	answeredBy, resolvedBy string,
	decision Decision,
	answer *Answer,
	answers Answers,
) bool {
	if resolvedBy == "" {
		return false
	}
	if decision != "" || answer != nil || len(answers) > 0 {
		return false
	}
	if item.Decision != "" || item.Answer != nil || len(item.Answers) > 0 {
		return false
	}
	if item.AnswerMechanism == AckAnswerMechanism {
		return false
	}
	return !operatorArm(answeredBy)
}
