// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/collection"
	"github.com/bborbe/errors"
	"github.com/bborbe/validation"
)

// RoutingReason names the branch of resolveTarget that decided an item's
// Target. It answers "why did this card go where it went" from the stored item,
// instead of by replaying the resolver against a source tree that may no longer
// exist.
//
// ⚠️ It is WRITTEN BY THE STORE and never accepted from a producer — the same
// rule Target and EscalateAt carry, for the same reason: a producer-settable
// reason would be the routing lever by another name. The resolver returns it
// with the target and newItem stamps it, so the reason and the target it
// explains are always written together.
//
// ⚠️ Absent on every item minted before the field existed. A reader renders
// that absence as absent and never guesses a value for it: a replayed reason is
// the artefact this field exists to replace.
type RoutingReason string

const (
	// RoutingReasonOperatorOnlyRequest — the producer declared `operator_only`,
	// the producer's one lever over routing.
	RoutingReasonOperatorOnlyRequest RoutingReason = "operator-only-request"
	// RoutingReasonNoResolverAttached — the store carries no ownership resolver,
	// so no structural fact could be read at all.
	RoutingReasonNoResolverAttached RoutingReason = "no-resolver-attached"
	// RoutingReasonNoProducerNamed — the request named neither a producer id nor
	// a producer kind.
	//
	// ⚠️ It is not "no session": a cron job, a dark-factory run and a k8s agent
	// all have a producer and no session, and those resolve to the fleet.
	RoutingReasonNoProducerNamed RoutingReason = "no-producer-named"
	// RoutingReasonApproveOperatorWord — the fenced command matches the
	// store-side operator-word rule (approveCommandIsOperatorOnly).
	RoutingReasonApproveOperatorWord RoutingReason = "approve-operator-word"
	// RoutingReasonApproveScriptFile — the fenced command runs a script file,
	// which the answer side refuses whatever the classifier says
	// (approveCommandRunsScriptFile).
	RoutingReasonApproveScriptFile RoutingReason = "approve-script-file"
	// RoutingReasonApproveNoCommand — the payload carries no fenced command for
	// the classifier to rate (ParseApprovePayload returned false).
	RoutingReasonApproveNoCommand RoutingReason = "approve-no-command"
	// RoutingReasonApproveClassifierUnavailable — no classifier is attached, or
	// the classifier call failed or timed out. The card keeps the operator, which
	// is the fail-open direction the rest of the resolver uses.
	RoutingReasonApproveClassifierUnavailable RoutingReason = "approve-classifier-unavailable"
	// RoutingReasonApproveClassifierOperator — the classifier rated the command
	// at the operator tier, or at a tier this store does not recognise.
	RoutingReasonApproveClassifierOperator RoutingReason = "approve-classifier-operator"
	// RoutingReasonOperatorTierForm — the push is an operator-tier form, which
	// targets the operator even when a manager owns the session.
	RoutingReasonOperatorTierForm RoutingReason = "operator-tier-form"
	// RoutingReasonPermissionTierNotManager — a `permission` card whose classifier
	// verdict was not manager or allowlist. An operator verdict, an unknown tier,
	// no classifier attached and a failed call all land here.
	//
	// ⚠️ The sub-causes are deliberately NOT split, unlike the approve path: the
	// question this field was added to answer is about ownership, and a second
	// axis on the permission path would widen the enum without a reader.
	RoutingReasonPermissionTierNotManager RoutingReason = "permission-tier-not-manager"
	// RoutingReasonOwnershipLedgerError — the ownership walk could not read the
	// spawn ledger, so it failed open to the operator.
	//
	// ⚠️ This is the value a card minted after this field existed carries when the
	// fail-open fired. It is separate from the two arms below precisely so "the
	// fail-open fired" is distinguishable from "the walk resolved to the
	// operator", which is what a replay against an unrecorded build could not
	// tell apart.
	RoutingReasonOwnershipLedgerError RoutingReason = "ownership-ledger-error"
	// RoutingReasonOwnershipNoScope — the ownership walk had no vault scope to
	// read, so no structural fact could be established. Also a fail-open, and
	// also its own value: it is a configuration state, not an unreadable ledger.
	RoutingReasonOwnershipNoScope RoutingReason = "ownership-no-scope"
	// RoutingReasonOwnershipResolvedOperator — the ownership resolver returned a
	// target that IS the operator.
	//
	// ⚠️ A defensive arm. Today's ownerTier resolves an unresolved chain to the
	// fleet, so this value appears only for a resolver that names the operator
	// explicitly — and recording it is how such a resolver becomes visible.
	RoutingReasonOwnershipResolvedOperator RoutingReason = "ownership-resolved-operator"
	// RoutingReasonOwnershipUnreported — the ownership resolver implements
	// neither interface that reports why it answered, so the store cannot say
	// which arm produced the target.
	//
	// ⚠️ It exists so the fallback is a stored FACT rather than a guess: a
	// non-reporting resolver is a distinguishable state, and writing
	// `ownership-no-scope` for it would be the fabrication this field forbids.
	RoutingReasonOwnershipUnreported RoutingReason = "ownership-unreported"
	// RoutingReasonResolved — ownership resolved to a goal, topic or fleet
	// target. The target itself is in Item.Target; this value says the card got
	// there by a successful walk, not by a fallback.
	RoutingReasonResolved RoutingReason = "resolved"
)

// RoutingReasons is a collection of RoutingReason.
type RoutingReasons []RoutingReason

// AvailableRoutingReasons holds every legal routing reason.
var AvailableRoutingReasons = RoutingReasons{
	RoutingReasonOperatorOnlyRequest,
	RoutingReasonNoResolverAttached,
	RoutingReasonNoProducerNamed,
	RoutingReasonApproveOperatorWord,
	RoutingReasonApproveScriptFile,
	RoutingReasonApproveNoCommand,
	RoutingReasonApproveClassifierUnavailable,
	RoutingReasonApproveClassifierOperator,
	RoutingReasonOperatorTierForm,
	RoutingReasonPermissionTierNotManager,
	RoutingReasonOwnershipLedgerError,
	RoutingReasonOwnershipNoScope,
	RoutingReasonOwnershipResolvedOperator,
	RoutingReasonOwnershipUnreported,
	RoutingReasonResolved,
}

// String returns the routing reason as a string.
func (r RoutingReason) String() string {
	return string(r)
}

// Validate returns an error when the reason is set but not one of
// AvailableRoutingReasons. An empty reason is legal: it is the absent value on
// every item minted before the field existed.
func (r RoutingReason) Validate(ctx context.Context) error {
	if r == "" {
		return nil
	}
	if !AvailableRoutingReasons.Contains(r) {
		return errors.Wrapf(ctx, validation.Error, "unknown routing reason '%s'", r)
	}
	return nil
}

// Contains reports whether the collection holds the given reason.
func (rs RoutingReasons) Contains(reason RoutingReason) bool {
	return collection.Contains(rs, reason)
}
