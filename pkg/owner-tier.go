// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"
)

// OwnerTier answers "who structurally owns this session's work", as the target
// an attention item carries.
//
// ⚠️ It is the STRUCTURAL half of the ownership rules and nothing else. It
// reads the spawn ledger, the vault's task/goal/topic pages and the fleet
// registration list — never liveness, and never a live manager. The question
// "can this manager act on the card NOW" belongs to the wake job's exclusions;
// this answers only "whose is it". Conflating the two would route a card raised
// while its goal manager was down one tier too high, permanently, because a
// target never silently re-resolves: absence is escalation's job, not
// ownership's.
//
// The chain is session → spawner → the task's goal → the goal's declaring topic
// → fleet → operator.
//
// ⚠️ "No session" is not "no producer". A cron job, a dark-factory run and a
// k8s agent all have a producer and no session, so they are UNOWNED work and
// belong with the fleet — the tier that handles it. Only a card that resolves to
// nothing at all (no vault to read) falls through to the operator, which is the
// fail-open direction: an unresolvable card is the operator's, never nobody's.
type OwnerTier interface {
	// OwnerTier resolves sessionID to its structural owner. ok is false only
	// when no structural fact can be read at all (no vault); the target is then
	// the operator's.
	OwnerTier(ctx context.Context, sessionID string) (Target, bool)
}

// ownerTierMaxDepth bounds the spawn-ancestor walk. A cycle or a corrupt ledger
// must not turn one resolution into an unbounded loop; eight rungs is far more
// than any real spawn chain (operator → fleet → topic → goal → worker).
const ownerTierMaxDepth = 8

// NewOwnerTier returns an OwnerTier backed by the process's session ledger and
// the vault's goal scope.
//
// ⚠️ It reads the ledger per call rather than holding a snapshot. The store
// calls it once per push, which is exactly when the freshest spawn edge
// matters; a cached copy would resolve a card against the ledger as it stood
// when the process booted.
func NewOwnerTier(
	ledger SessionLedgerStore,
	scope GoalScope,
	fleets ...FleetManagerRegistry,
) OwnerTier {
	var fleet FleetManagerRegistry
	if len(fleets) > 0 {
		fleet = fleets[0]
	}
	return &ownerTier{ledger: ledger, scope: scope, fleet: fleet}
}

// TierManager answers whether a session is ITSELF the manager of a target tier,
// as opposed to a worker whose work belongs to that tier.
//
// ⚠️ It is a separate, optional interface rather than a GoalScope method: the
// question is "is this session the manager", which only the vault's page stamps
// can answer, and adding it to GoalScope would break every existing fake for a
// method most of them never need.
type TierManager interface {
	// IsManagerOf reports whether session is the manager of target's tier.
	//
	// ⚠️ `known` is false when the tier's page cannot be read. That is NOT the
	// same answer as "not the manager", and collapsing the two is a live defect:
	// the producer's own subject resolves from the in-memory task index, while
	// the manager identity is read from the page, so a page the process is denied
	// (macOS `operation not permitted` on the vault) made a goal manager's own
	// card look like a worker's and left it on a tier nobody could answer.
	// `NextTier` lifts on unknown.
	IsManagerOf(session string, target Target) (isManager bool, known bool)
}

type ownerTier struct {
	ledger SessionLedgerStore
	scope  GoalScope
	fleet  FleetManagerRegistry
}

// NextTier returns the rung above target when sessionID is itself the manager
// of target, and false otherwise.
//
// ⚠️ This is the own-tier guard's input. The store's structural resolution
// returns the producer's OWN subject (a goal manager resolves to its own goal),
// which is correct for a worker but leaves a manager's card on a tier nobody can
// answer. `ownerTierOf` must not change — the wake job's `ownsTier` reads it —
// so the lift happens here, on the push path only.
//
// ⚠️ An UNREADABLE tier page lifts too. "The page could not be read" cannot
// prove the producer is a worker of that tier, and the two error directions are
// not symmetric: a card lifted one rung too high is still answerable, while a
// card on its producer's own tier has no answerer — the wake pass drops it
// (`wakePass.keeps`) and it sits out the whole escalation window. Measured
// 2026-12-06T23:29:12Z: the goal page read failed with `operation not permitted`
// and a goal manager's re-registered park card was stored on `goal:<its own>`.
func (o *ownerTier) NextTier(ctx context.Context, sessionID string, target Target) (Target, bool) {
	if sessionID == "" || target.IsOperator() {
		return "", false
	}
	if target == FleetTarget {
		if !o.isFleetManager(ctx, sessionID) {
			return "", false
		}
		return nextTarget(target, o.scope)
	}
	manager, ok := o.scope.(TierManager)
	if !ok {
		return "", false
	}
	isManager, known := manager.IsManagerOf(sessionID, target)
	if !known {
		return nextTarget(target, o.scope)
	}
	if !isManager {
		return "", false
	}
	return nextTarget(target, o.scope)
}

// isFleetManager reports whether sessionID is registered as a Fleet Manager.
//
// ⚠️ Any registration counts, not only the newest live one: this is the
// STRUCTURAL half (the store never reads liveness), and the wake job's
// newest-live selection is a routing concern.
func (o *ownerTier) isFleetManager(ctx context.Context, sessionID string) bool {
	if o.fleet == nil || sessionID == "" {
		return false
	}
	for _, registration := range o.fleet.Registrations(ctx) {
		if registration.SessionID == sessionID {
			return true
		}
	}
	return false
}

// OwnerTier implements OwnerTier.
//
// A ledger read failure resolves to the operator — the fail-open direction. An
// unreadable ledger is not evidence of an unowned card, and the operator is the
// tier that never hides one.
func (o *ownerTier) OwnerTier(ctx context.Context, sessionID string) (Target, bool) {
	if o.ledger == nil {
		return ownerTierOf(sessionID, nil, o.scope)
	}
	entries, err := o.ledger.List(ctx)
	if err != nil {
		return OperatorTarget, false
	}
	return ownerTierOf(sessionID, ledgerBySession(entries), o.scope)
}

// ownerTierOf is the one implementation of the chain, shared by the store's
// resolver and the wake job's per-pass snapshot so the two cannot drift.
//
// owners is the spawn ledger indexed by session id. scope is the vault's
// answer; a nil scope leaves only the operator rung, because without a vault
// there is no structural fact to stand on.
func ownerTierOf(
	sessionID string,
	owners map[string]SessionLedgerEntry,
	scope GoalScope,
) (Target, bool) {
	if scope == nil {
		// No vault: no structural fact to stand on.
		return OperatorTarget, false
	}
	if sessionID == "" {
		// A producer with no session — a cron job, a dark-factory run, a k8s
		// agent — is unowned work, and the fleet is the tier that handles it.
		return FleetTarget, true
	}
	seen := make(map[string]struct{}, ownerTierMaxDepth)
	current := sessionID
	for depth := 0; current != "" && depth < ownerTierMaxDepth; depth++ {
		if _, loop := seen[current]; loop {
			break
		}
		seen[current] = struct{}{}
		if goal, topic, ok := scope.Subject(current); ok {
			if goal != "" {
				return Target(GoalTargetPrefix + goal), true
			}
			if topic != "" {
				return Target(TopicTargetPrefix + topic), true
			}
		}
		next := owners[current].SpawnerSessionID
		if next == "" || next == current {
			break
		}
		// ⚠️ The spawn edge confers ownership only WITHIN one vault. A spawner
		// registered in vault A that spawned a worker in vault B is not that
		// worker's owner: the vault cannot see the manager, and following the
		// edge would hand it every card its cross-vault worker raises (measured
		// 2026-11-25: `2410e53c` in seibert-brogrammers spawned `76e9af4b` in
		// private-personal).
		if !sameVaultDir(owners[current].Cwd, owners[next].Cwd) {
			break
		}
		current = next
	}
	// Nothing named a manager subject: the fleet owns it, which is where the
	// unowned class and the task-with-no-goal class already went.
	return FleetTarget, true
}

// ownerTierSessionID is the session id a push request names: the liveness ref
// when it carries one, else the producer id. It mirrors sessionIDFromItem so a
// push and the item it mints resolve the same session.
func ownerTierSessionID(request PushRequest) string {
	if id := sessionIDFromRef(string(request.LivenessRef)); id != "" {
		return id
	}
	return producerSessionID(request)
}

// producerSessionID is the session the request names as its PRODUCER, without
// the `session:` prefix.
//
// ⚠️ It is NOT `ownerTierSessionID`: a liveness ref may name a different
// session than the producer (a scanner card is produced by the scanner and
// carries the finding's session as its liveness). The wake pass's
// self-produced exclusion compares the item's `ProducerID` against the manager,
// so the own-tier lift must use the same identity or a manager could raise a
// card under a worker's liveness ref and still land on its own tier.
func producerSessionID(request PushRequest) string {
	return strings.TrimPrefix(string(request.ProducerID), sessionProducerPrefix)
}
