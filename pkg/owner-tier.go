// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/golang/glog"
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

// ProducerAwareOwnerTier is OwnerTier with the PRODUCING session named
// separately from the session ownership is resolved from.
//
// ⚠️ The two differ whenever a card carries a liveness ref. Ownership resolves
// from `ownerTierSessionID`, which prefers the liveness ref; the session that
// actually did the work is `producerSessionID`. When the liveness ref names a
// manager, the walk starts at the MANAGER's rung and the producing task is
// never consulted — which is how a worker's gate was targeted
// `topic:<Topic>` and auto-denied by a tier that cannot answer it (measured
// 2026-12-11, six cards, session `29eee251`).
//
// It is a SEPARATE, OPTIONAL interface rather than a signature change for the
// same reason `TierManager` is: most callers have no producer to name, and
// widening `OwnerTier` would break every fake for a fact they do not carry.
type ProducerAwareOwnerTier interface {
	// OwnerTierFor resolves sessionID to its structural owner, consulting
	// producerID's own subject when the walk settles on a topic tier.
	OwnerTierFor(ctx context.Context, sessionID, producerID string) (Target, bool)
}

// OwnershipReasoner is the OPTIONAL extension of ProducerAwareOwnerTier that
// also reports WHY the walk ended where it did.
//
// ⚠️ It exists because `(Target, bool)` cannot express the distinction the
// routing reason needs. `ok == false` covers BOTH a ledger read error and a nil
// vault scope, and an unresolved chain is `(FleetTarget, true)`; deriving the
// reason from the pair after the fact is exactly the replay Item.RoutingReason
// replaces. The store prefers this interface when the resolver implements it and
// records `ownership-unreported` when it does not — a stored fact, never a
// guess.
//
// It is a SEPARATE, OPTIONAL interface for the same reason
// ProducerAwareOwnerTier is: widening the existing signature would break every
// fake for a fact most of them do not carry.
type OwnershipReasoner interface {
	// OwnerTierReason resolves sessionID to its structural owner and reports
	// which arm produced that answer.
	OwnerTierReason(
		ctx context.Context,
		sessionID string,
		producerID string,
	) (Target, bool, RoutingReason)
}

// ownerTierMaxDepth bounds the spawn-ancestor walk. A cycle or a corrupt ledger
// must not turn one resolution into an unbounded loop; eight rungs is far more
// than any real spawn chain (operator → fleet → topic → goal → worker).
const ownerTierMaxDepth = 8

// NewOwnerTier returns an OwnerTier backed by the session record store.
//
// ⚠️ The session record is the authority for a session's role and owner. A
// record saying `owner: goal:X` wins over a ledger that says otherwise; a
// record missing `role` or `owner` routes the card to the operator and writes
// one log line naming the session id and the missing field.
func NewOwnerTier(
	ledger SessionLedgerStore,
	scope GoalScope,
	records SessionRecordStore,
	fleet ...FleetManagerRegistry,
) OwnerTier {
	tier := &ownerTier{ledger: ledger, scope: scope, records: records}
	if len(fleet) > 0 {
		tier.fleet = fleet[0]
	}
	return tier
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
	ledger  SessionLedgerStore
	scope   GoalScope
	records SessionRecordStore
	// fleet answers whether a session is a registered Fleet Manager, for the
	// absent-record fallback in NextTier. The record is the authority whenever
	// it exists.
	fleet FleetManagerRegistry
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
// ⚠️ The session record is the one authority for role and owner. A manager lifts
// a card only when its record's owner names the SAME tier the card is targeted
// at: a goal manager lifts its own goal's card one rung, while a manager raising
// a card about another tier does not inherit that tier's answerer.
func (o *ownerTier) NextTier(ctx context.Context, sessionID string, target Target) (Target, bool) {
	if sessionID == "" || target.IsOperator() || o.records == nil {
		return "", false
	}
	record, found, err := o.records.Get(ctx, sessionID)
	if err != nil {
		// An unreadable record is "unknown", not "not the manager": the two error
		// directions are not symmetric — a card lifted one rung too high is still
		// answerable, while a card on its producer's own tier has no answerer and
		// sits out the whole escalation window.
		glog.Warningf(
			"action=owner_tier_record_unreadable session=%q error=%v",
			sessionID,
			err,
		)
		return nextTarget(target, o.scope)
	}
	if !found {
		// No record yet (a session whose writer has not posted, or a pre-record
		// session): fall back to the pre-record manager check so a manager's own
		// card is still lifted off its own tier.
		return o.nextTierWithoutRecord(ctx, sessionID, target)
	}
	if record.Role != ManagerSessionRecordRole {
		return "", false
	}
	owned, ok := targetForSessionRecordOwner(record.Owner)
	if !ok || owned != target {
		return "", false
	}
	return nextTarget(target, o.scope)
}

// nextTierWithoutRecord is the pre-record own-tier check, used only when the
// session has no record. It is master's NextTier: the vault's TierManager
// answers whether the session is the tier's manager (unknown lifts), and the
// Fleet Manager registry answers the fleet rung.
func (o *ownerTier) nextTierWithoutRecord(
	ctx context.Context, sessionID string, target Target,
) (Target, bool) {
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
// A ledger read failure is resolved WITHOUT the ledger rather than straight to
// the operator: the vault is still readable, so the producer's own subject — and
// the fleet rung behind it — can still answer. Only a card that resolves to
// nothing at all (a nil vault) is the operator's, which keeps the fail-open
// direction narrowed rather than reversed.
func (o *ownerTier) OwnerTier(ctx context.Context, sessionID string) (Target, bool) {
	return o.OwnerTierFor(ctx, sessionID, "")
}

// OwnerTierFor implements ProducerAwareOwnerTier.
//
// ⚠️ A ledger read failure degrades to the ledger-less walk instead of the
// operator. The ledger supplies only the SPAWNER chain; the producer's own
// subject comes from the vault, which is still readable, so a transient Bolt
// read failure used to make an answerable card permanently terminal for no
// reason of its own. Measured 2026-12-12: the same `fleet-keeper` cron card —
// identical producer, kind, payload and dedup key — stored `fleet` on 2026-12-09
// and `operator` on 2026-12-10/11/12, and an identical cron probe stored `fleet`
// minutes after a real one stored `operator`. The operator stays reserved for a
// card that resolves to NOTHING (`ownerTierOf`'s nil-vault arm), so this narrows
// the fail-open trigger without moving its destination.
func (o *ownerTier) OwnerTierFor(ctx context.Context, sessionID, producerID string) (Target, bool) {
	target, ok, _ := o.OwnerTierReason(ctx, sessionID, producerID)
	return target, ok
}

// OwnerTierReason implements OwnershipReasoner.
//
// The two failure arms are reported separately because they are different facts:
// an unreadable ledger is a transient read failure, while a nil scope is a
// configuration state where no vault is wired at all. A nil scope fails open to
// the operator; an unreadable ledger degrades to the ledger-less walk and still
// records `ownership-ledger-error`, so a reader can tell which one fired.
func (o *ownerTier) OwnerTierReason(
	ctx context.Context,
	sessionID string,
	producerID string,
) (Target, bool, RoutingReason) {
	ledgerErr := false
	var entries SessionLedgerEntries
	if o.ledger != nil {
		list, err := o.ledger.List(ctx)
		if err != nil {
			glog.Warningf(
				"action=owner_tier_ledger_unreadable session=%q producer=%q error=%v",
				sessionID,
				producerID,
				err,
			)
			ledgerErr = true
		} else {
			entries = list
		}
	}
	if o.scope == nil {
		if ledgerErr {
			return OperatorTarget, false, RoutingReasonOwnershipLedgerError
		}
		return OperatorTarget, false, RoutingReasonOwnershipNoScope
	}
	if sessionID == "" {
		return FleetTarget, true, RoutingReasonResolved
	}
	target, decided := o.ownerFromRecord(ctx, sessionID, producerID)
	if !decided {
		// No record, no record store, or a record read error is "cannot tell",
		// not "unowned": fall back to the ledger-and-vault walk the pre-record
		// routing used, rather than sending every record-less session's card to
		// the terminal operator. An unreadable ledger still reports itself.
		walkTarget, ok, reason := ownerTierOf(
			sessionID, producerID, ledgerEntriesBySession(entries), o.scope,
		)
		if ledgerErr {
			return walkTarget, ok, RoutingReasonOwnershipLedgerError
		}
		return walkTarget, ok, reason
	}
	if ledgerErr {
		return target, true, RoutingReasonOwnershipLedgerError
	}
	return target, true, RoutingReasonResolved
}

// ownerFromRecord resolves the session's structural owner from its session
// record. decided is false when there is no record to read — no record store
// wired, the session has no record yet, or the store failed — so the caller
// degrades to the ledger-and-vault walk.
//
// ⚠️ A PRESENT record missing either field is a writer defect, not a silent
// misroute: the card goes to the operator and exactly one log line names the
// session and the missing field. A complete record writes no such line.
//
// ⚠️ The PRODUCING task outranks a topic the record names: ownership resolves
// from the liveness ref, which may name a topic manager, while the producer is
// the session that did the work. A topic manager cannot answer a card targeted
// at its own topic, so when the record names a topic and the producer's task
// declares a goal, the goal wins — the same rule the ledger walk applied.
func (o *ownerTier) ownerFromRecord(
	ctx context.Context,
	sessionID, producerID string,
) (Target, bool) {
	if o.records == nil {
		return OperatorTarget, false
	}
	record, found, err := o.records.Get(ctx, sessionID)
	if err != nil {
		glog.Warningf(
			"action=owner_tier_record_unreadable session=%q error=%v",
			sessionID,
			err,
		)
		return OperatorTarget, false
	}
	if !found {
		return OperatorTarget, false
	}
	var missing []string
	if record.Role == "" {
		missing = append(missing, "role")
	}
	if record.Owner == "" {
		missing = append(missing, "owner")
	}
	if len(missing) > 0 {
		logOwnerTierMissingFields(sessionID, missing)
		return OperatorTarget, true
	}
	target, ok := targetForSessionRecordOwner(record.Owner)
	if !ok {
		glog.Warningf(
			"action=owner_tier_record_invalid_owner session=%q owner=%q",
			sessionID,
			record.Owner,
		)
		return OperatorTarget, true
	}
	if strings.HasPrefix(string(target), TopicTargetPrefix) {
		if pGoal := producerGoal(o.scope, producerID, sessionID); pGoal != "" {
			return Target(GoalTargetPrefix + pGoal), true
		}
	}
	return target, true
}

// ledgerEntriesBySession indexes the ledger rows by session id for the walk.
func ledgerEntriesBySession(entries SessionLedgerEntries) map[string]SessionLedgerEntry {
	out := make(map[string]SessionLedgerEntry, len(entries))
	for _, entry := range entries {
		out[entry.SessionID] = entry
	}
	return out
}

// logOwnerTierMissingFields writes the one line a record missing role or owner
// produces.
func logOwnerTierMissingFields(sessionID string, fields []string) {
	glog.Warningf(
		"action=owner_tier_record_incomplete session=%q missing=%s",
		sessionID,
		strings.Join(fields, ","),
	)
}

// targetForSessionRecordOwner maps a record's owner onto the target tier.
func targetForSessionRecordOwner(owner string) (Target, bool) {
	switch owner {
	case "fleet":
		return FleetTarget, true
	case "operator":
		return OperatorTarget, true
	}
	if title, ok := strings.CutPrefix(owner, "goal:"); ok && title != "" {
		return Target(GoalTargetPrefix + title), true
	}
	if title, ok := strings.CutPrefix(owner, "topic:"); ok && title != "" {
		return Target(TopicTargetPrefix + title), true
	}
	return "", false
}

// ownerTierOf is the one implementation of the chain, shared by the store's
// resolver and the wake job's per-pass snapshot so the two cannot drift.
//
// owners is the spawn ledger indexed by session id. scope is the vault's
// answer; a nil scope leaves only the operator rung, because without a vault
// there is no structural fact to stand on.
func ownerTierOf(
	sessionID string,
	producerID string,
	owners map[string]SessionLedgerEntry,
	scope GoalScope,
) (Target, bool, RoutingReason) {
	if scope == nil {
		// No vault: no structural fact to stand on.
		return OperatorTarget, false, RoutingReasonOwnershipNoScope
	}
	if sessionID == "" {
		// A producer with no session — a cron job, a dark-factory run, a k8s
		// agent — is unowned work, and the fleet is the tier that handles it.
		return FleetTarget, true, RoutingReasonResolved
	}
	seen := make(map[string]struct{}, ownerTierMaxDepth)
	current := sessionID
	for depth := 0; current != "" && depth < ownerTierMaxDepth; depth++ {
		if _, loop := seen[current]; loop {
			break
		}
		seen[current] = struct{}{}
		if target, ok := subjectTarget(scope, current, producerID); ok {
			return target, true, RoutingReasonResolved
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
	return FleetTarget, true, RoutingReasonResolved
}

// subjectTarget returns the target one rung's own subject names, and whether it
// named one at all.
//
// ⚠️ The PRODUCING task outranks the subject the walk started from. Ownership
// resolves from the liveness ref, which may name a manager rather than the
// worker that raised the card; the producer is the session that did the work,
// and a task under a goal belongs to that goal's tier. A topic manager cannot
// answer a card targeted at its own topic, so the producer is consulted before
// a topic is settled on.
func subjectTarget(scope GoalScope, session, producerID string) (Target, bool) {
	goal, topic, ok := scope.Subject(session)
	if !ok {
		return "", false
	}
	if goal != "" {
		return Target(GoalTargetPrefix + goal), true
	}
	if topic == "" {
		return "", false
	}
	if pGoal := producerGoal(scope, producerID, session); pGoal != "" {
		return Target(GoalTargetPrefix + pGoal), true
	}
	return Target(TopicTargetPrefix + topic), true
}

// producerGoal returns the goal the PRODUCING session's task declares, or ""
// when it declares none.
//
// ⚠️ Structural only, exactly like the rest of the walk: it reads the same vault
// pages and never liveness, so a goal whose manager is down still resolves here.
// "Can the manager act now" is the wake job's question, not ownership's.
//
// ⚠️ It answers "" when the producer is the session the walk already asked
// (`current`): that rung's subject has already been read, and re-reading it
// could only repeat the answer.
func producerGoal(scope GoalScope, producerID, current string) string {
	if producerID == "" || producerID == current {
		return ""
	}
	goal, _, ok := scope.Subject(producerID)
	if !ok {
		return ""
	}
	return goal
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
