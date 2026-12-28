// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/attnlog"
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
//
// The third return is WHY this target was chosen: one value of
// AvailableRoutingReasons, stored on the item as RoutingReason. Every arm returns
// its own value, including the fail-open arms, so the reason is a record of the
// branch that ran rather than something re-derived from the target afterwards —
// the pair `(Target, bool)` cannot distinguish a ledger error from a nil scope,
// and that distinction is the whole point of the field.
func (a *attentionStore) resolveTarget(
	ctx context.Context,
	request PushRequest,
	now libtime.DateTime,
) (Target, *libtime.DateTime, RoutingReason) {
	if request.OperatorOnly {
		return OperatorTarget, nil, RoutingReasonOperatorOnlyRequest
	}
	if a.ownerTier == nil {
		return OperatorTarget, nil, RoutingReasonNoResolverAttached
	}
	if request.ProducerID == "" && request.ProducerKind == "" {
		return OperatorTarget, nil, RoutingReasonNoProducerNamed
	}
	if target, decided, reason := a.classifierTarget(ctx, request); decided {
		return target, nil, reason
	}
	return a.ownershipTarget(ctx, request, now)
}

// classifierTarget applies the two classifier-shaped rules and reports whether
// they settled the card's target. decided == false means the card falls through
// to the structural owner.
//
// ⚠️ An `approve` card is tiered by the command it CARRIES, exactly as a
// `permission` card is tiered by its payload — not by the interrupt class
// alone. The class used to be operator-tier unconditionally, so every card the
// approve-run helper posted for a routine command went to the operator even when
// a manager owned the session and was allowed to answer it.
//
// ⚠️ The `permission` mechanism is EXCLUDED from the approve rule, not an
// oversight: a permission gate is also `approve`-class and must keep its own
// tiering path (`permissionTierManagerVerdict`, which reads the `Tool: text`
// payload). Catching it there would rate a permission card by a fenced command
// it does not carry and send every held gate to the operator.
//
// ⚠️ A `permission` card is tiered by the classifier, never by ownership alone:
// an operator-tier form — a `Bash` command rated secret or destructive, or a
// `Write` outside the declared roots — targets the operator even when a manager
// owns the session. Only a manager- or allowlist-tier verdict falls through to
// the structural owner, so the classifier can reserve a card for the operator
// but can never widen a manager's reach. An absent verdict is the operator
// direction: no classifier (off, missing or unattached), a failed call, or an
// unknown tier all read as undetermined, which is the schema's fail-open
// default. It is also the off switch's meaning — the pre-classifier interim,
// restored without a second, silently-`manager` fallback.
func (a *attentionStore) classifierTarget(
	ctx context.Context,
	request PushRequest,
) (Target, bool, RoutingReason) {
	if request.InterruptClass == ApproveInterruptClass &&
		request.AnswerMechanism != PermissionAnswerMechanism {
		return a.approveCardTarget(ctx, request)
	}
	if requestIsOperatorTier(request) {
		// Operator-tier forms target the operator even when a manager owns the
		// session.
		return OperatorTarget, true, RoutingReasonOperatorTierForm
	}
	// ⚠️ A `permission` card is tiered by the classifier, never by ownership
	// alone: an operator-tier form — a `Bash` command rated secret or
	// destructive, or a `Write` outside the declared roots — targets the
	// operator even when a manager owns the session. Only a manager- or
	// allowlist-tier verdict falls through to the structural owner below, so
	// the classifier can reserve a card for the operator but can never widen a
	// manager's reach.
	//
	// An absent verdict is the operator direction: no classifier (off, missing
	// or unattached), a failed call, or an unknown tier all read as
	// undetermined, which is the schema's fail-open default. It is also the
	// off switch's meaning — the pre-classifier interim, restored without a
	// second, silently-`manager` fallback.
	//
	// ⚠️ A question card published as `permission` (an AskUserQuestion park the
	// wrapper holds) is routed by ownership like a pick card ONLY when it has
	// the question-card shape — `pick` class plus the AskUserQuestion tool name
	// — AND its question text carries no operator-only word. A permission card
	// that merely claims the tool name keeps the classifier path, and a question
	// text naming an operator-only word targets the operator, the same rule a
	// message-class pick gets (`operatorTier`).
	if request.AnswerMechanism == PermissionAnswerMechanism {
		if operator, reason := a.permissionCardTarget(ctx, request); operator {
			return OperatorTarget, true, reason
		}
	}
	return "", false, ""
}

// approveCardTarget applies the approve rules to the command an approve card
// carries, and reports whether they settled the target.
//
// The command read here is the one `ParseApprovePayload` extracts from the
// payload, and that payload is what the helper later executes, so the string
// tiered and the string run are the same string. A manager- or allowlist-tier
// verdict falls through to the structural owner; anything else — an operator
// verdict, no classifier, a failed call, or a payload carrying no command —
// keeps the card with the operator, which is the fail-open direction the rest of
// the resolver uses.
//
// ⚠️ The classifier's verdict is NOT sufficient on its own: it rates a Bash
// command's blast radius, and it does not recognise every form the answer side
// refuses. Two store-side rules therefore win over a manager verdict, and both
// run FIRST because each is a pure read of the fenced command while the
// classifier is a subprocess with a timeout:
//
// The first is the operator-word rule (`approveCommandIsOperatorOnly`): a prod
// deploy run through a `*-publish.sh` script rates `manager`, so trusting the
// verdict alone sent a prod-deploy card to the producer's goal manager, where it
// hopped goal → fleet → operator twelve minutes late (card 41528a34…,
// 2026-12-08).
//
// The second is the script-file rule (`approveCommandRunsScriptFile`): a routine
// `bash …/upgrade-sun.sh` also rates `manager`, but the answer side refuses it
// because the script's body is code no check there has read, so the card was
// routed to a tier forbidden to answer it and waited out the escalation window
// (card 15e69dd4…, 2026-12-08).
//
// The third is the risk-class rule: a card stored with `risk: risk` is refused
// to every manager by claude-supervisor's gate-answer-check whatever its target
// ("risk-class card — left for the operator, whatever the target"). The
// approve-run helper stamps every card it posts with `risk: risk`, so a
// manager-targeted one could never be answered and only reached the operator
// after the 17-minute climb.
func (a *attentionStore) approveCardTarget(
	ctx context.Context,
	request PushRequest,
) (Target, bool, RoutingReason) {
	if approveCommandIsOperatorOnly(request.Payload) {
		return OperatorTarget, true, RoutingReasonApproveOperatorWord
	}
	if approveCommandRunsScriptFile(request.Payload) {
		return OperatorTarget, true, RoutingReasonApproveScriptFile
	}
	if request.Risk == ElevatedRisk {
		return OperatorTarget, true, RoutingReasonApproveRiskClass
	}
	if manager, reason := a.approveCommandManagerVerdict(ctx, request.Payload); !manager {
		return OperatorTarget, true, reason
	}
	return "", false, ""
}

// permissionCardTarget applies the permission rule, and reports whether the card
// is the operator's before ownership is consulted, and the reason it was kept
// there.
//
// A question card (an AskUserQuestion park published as `permission`) skips the
// payload classifier — its payload is question text that names no tool — and is
// instead judged by the pick rule's operator-word check. Every other permission
// card keeps the classifier path.
func (a *attentionStore) permissionCardTarget(
	ctx context.Context,
	request PushRequest,
) (bool, RoutingReason) {
	if isQuestionCardRequest(request) {
		if questionCardIsOperatorTier(request) {
			return true, RoutingReasonPermissionQuestionOperatorTier
		}
		return false, ""
	}
	manager, reason := a.permissionTierManagerVerdict(ctx, request)
	return !manager, reason
}

// ownershipTarget resolves the structural owner and its escalation deadline, and
// names the arm that produced both.
func (a *attentionStore) ownershipTarget(
	ctx context.Context,
	request PushRequest,
	now libtime.DateTime,
) (Target, *libtime.DateTime, RoutingReason) {
	target, resolved, reason := a.resolveOwnerTier(ctx, request)
	if !resolved || target.IsOperator() {
		switch {
		case resolved:
			// The resolver answered and its answer IS the operator. Recorded as its
			// own arm so a resolver that names the operator becomes visible instead
			// of hiding behind a generic fail-open.
			reason = RoutingReasonOwnershipResolvedOperator
		case reason == "":
			// The resolver reports no reason at all: it implements neither optional
			// interface. A stored fact, never a guess.
			reason = RoutingReasonOwnershipUnreported
		}
		return UndeterminedTarget, nil, reason
	}
	if reason == "" {
		reason = RoutingReasonResolved
	}
	if next, lifted := a.liftTarget(ctx, request, target); lifted {
		target = next
	}
	if next := reserveFleetForOperator(target, request.InterruptClass); next != target {
		target = next
		if reason == RoutingReasonResolved {
			reason = RoutingReasonFleetReservedForOperator
		}
	}
	after, escalates := target.EscalateAfter()
	if !escalates {
		return target, nil, reason
	}
	escalateAt := now.Add(after)
	return target, &escalateAt, reason
}

// resolveOwnerTier asks the resolver for the structural owner, preferring the
// interface that also reports why.
//
// ⚠️ Ownership resolves from the LIVENESS subject, but the producer is named
// separately: a card's liveness ref may name a manager while the session that
// raised it is a worker, and a worker's task under a goal must not be routed to
// a topic tier that cannot answer it. Each form is used when the tier supports
// it, with the plain form last so a fake that implements only `OwnerTier` keeps
// working.
func (a *attentionStore) resolveOwnerTier(
	ctx context.Context,
	request PushRequest,
) (Target, bool, RoutingReason) {
	if reasoner, isReasoner := a.ownerTier.(OwnershipReasoner); isReasoner {
		return reasoner.OwnerTierReason(
			ctx,
			ownerTierSessionID(request),
			producerSessionID(request),
		)
	}
	if aware, isAware := a.ownerTier.(ProducerAwareOwnerTier); isAware {
		target, resolved := aware.OwnerTierFor(
			ctx,
			ownerTierSessionID(request),
			producerSessionID(request),
		)
		return target, resolved, ""
	}
	target, resolved := a.ownerTier.OwnerTier(ctx, ownerTierSessionID(request))
	return target, resolved, ""
}

// liftTarget asks the resolver to move a resolved target one rung, when it
// supports the lift.
//
// ⚠️ The lift keys on the PRODUCER session, not the liveness subject: the wake
// pass drops a self-produced card by `item.ProducerID`, so a manager that raises
// a card under a worker's liveness ref would otherwise still land on its own
// tier. Ownership resolution stays liveness-based.
func (a *attentionStore) liftTarget(
	ctx context.Context,
	request PushRequest,
	target Target,
) (Target, bool) {
	lifter, lifts := a.ownerTier.(interface {
		NextTier(context.Context, string, Target) (Target, bool)
	})
	if !lifts {
		return target, false
	}
	return lifter.NextTier(ctx, producerSessionID(request), target)
}

// reserveFleetForOperator returns the target to store, replacing a `fleet`
// resolution with the operator for every class a manager answers from the board
// — an approve, a pick or an ack.
//
// ⚠️ The fleet tier answers no answerable card. The answer side's scope test
// (`claude-supervisor` `scripts/gate-answer-check.py`, `manager_subjects()`)
// builds its subject set from `goal:`/`topic:` prefixes, so a card targeted
// `fleet` is refused by every manager with `target 'fleet' is not this
// manager's subject`. Such a card could then only reach an answerer by climbing
// goal 120 s + topic 300 s + fleet 600 s = 1020 s — exactly the headless
// worker's park budget, so it arrived as the worker gave up and the push it was
// holding never ran (card 01a5f8a0, worker 108d79cf, 2026-12-14).
//
// The operator is terminal, so the returned target carries no `escalate_at` and
// the climb is never entered. A `permission` card is included: it is
// `approve`-class, it reaches this point only after its own classifier path has
// already cleared it, and the fleet tier cannot answer it for the same reason.
//
// ⚠️ It is a function rather than an inline branch because `resolveTarget` sits
// at the `gocognit` limit — the decision belongs here, not as a second nesting
// level in the caller.
func reserveFleetForOperator(target Target, class InterruptClass) Target {
	if target != FleetTarget {
		return target
	}
	switch class {
	case ApproveInterruptClass, PickInterruptClass, AckInterruptClass:
		return OperatorTarget
	}
	return target
}

// questionCardIsOperatorTier reports whether a question card is operator-tier by
// the same rule a message-class pick gets (`operatorTier`): a manager-produced
// card is the operator's, and a session card whose text names an operator-only
// word is the operator's.
func questionCardIsOperatorTier(request PushRequest) bool {
	if request.ProducerKind == ManagerProducerKind {
		return true
	}
	return operatorOnlyWords.MatchString(string(request.Payload))
}

// permissionTierManagerVerdict reports whether the classifier placed this card
// at or below the manager tier, so ownership may decide it — and, when it did
// not, the reason the card kept the operator.
//
// False is the operator direction, for every way the tier can be unknown: no
// classifier attached (off, missing, or unwired), a failed or timed-out call, an
// operator verdict, and a tier this store does not recognise. ⚠️ The call is
// logged by failure class only — the error text carries neither the payload nor
// the classifier's output, and the payload is the operator's card text.
//
// ⚠️ Every non-manager arm returns the SAME value on purpose: the question this
// field answers is about ownership, and splitting the permission path's
// classifier sub-causes would widen the enum without a reader.
func (a *attentionStore) permissionTierManagerVerdict(
	ctx context.Context,
	request PushRequest,
) (bool, RoutingReason) {
	if a.permissionTier == nil {
		return false, RoutingReasonPermissionTierNotManager
	}
	payload, full, ok := permissionTierPayload(request)
	if !ok {
		glog.Warningf("action=permission_tier_unresolved error=classifier class=full_text_invalid")
		return false, RoutingReasonPermissionTierNotManager
	}
	var tier string
	var err error
	if full {
		fullTierer, supported := a.permissionTier.(fullPayloadPermissionTierer)
		if !supported {
			glog.Warningf(
				"action=permission_tier_unresolved error=classifier class=full_unsupported",
			)
			return false, RoutingReasonPermissionTierNotManager
		}
		tier, err = fullTierer.ClassifyFullPayload(ctx, payload.String())
	} else {
		tier, err = a.permissionTier.ClassifyPayload(ctx, payload.String())
	}
	if err != nil {
		glog.Warningf("action=permission_tier_unresolved error=%v", err)
		return false, RoutingReasonPermissionTierNotManager
	}
	if tier == RoutineBashTierManager || tier == RoutineBashTierAllowlist {
		return true, ""
	}
	return false, RoutingReasonPermissionTierNotManager
}

// permissionTierPayload picks the text the classifier rates and whether it is
// the uncut full text. ok=false means the full text is present but invalid — it
// is already cut at the producer's limit and not proven whole, or it does not
// start with the stored payload — so the card keeps the operator, the fail-closed direction.
//
// A payload the store did not cut keeps today's capped call, so a shorter
// payload is unchanged and an older classifier that does not know the full-text
// form is reached only for a cut payload, where it fails closed to the operator.
func permissionTierPayload(request PushRequest) (Payload, bool, bool) {
	if request.fullPayload == "" {
		return request.Payload, false, true
	}
	full := request.fullPayload
	if !request.fullPayloadProven && len([]rune(full)) >= attnlog.DetailLimit {
		return "", false, false
	}
	if !strings.HasPrefix(string(full), string(request.Payload)) {
		return "", false, false
	}
	if len([]rune(request.Payload)) < eventIngestPayloadLimit {
		return request.Payload, false, true
	}
	return full, true, true
}

// approveCommandManagerVerdict reports whether the classifier placed the command
// an approve card carries at or below the manager tier, so ownership may decide
// the card — and, when it did not, the reason the card kept the operator.
//
// False is the operator direction, for every way the tier can be unknown: no
// classifier attached, a payload carrying no fenced command, a failed or
// timed-out call, an operator verdict, and a tier this store does not recognise.
// That is the same fail-open direction `permissionTierManagerVerdict` uses, and
// it is what keeps a routine card with the operator when the classifier cannot
// answer.
//
// ⚠️ The command comes from `ParseApprovePayload`, the same parser the helper
// renders from and executes, so there is no second copy to drift. It is handed
// to the classifier in the `Bash: <command>` form — the documented `Tool: text`
// shape `ClassifyPayload` splits — because an approve card carries a Bash
// command and nothing else. That reuses the permission-card route rather than
// widening `PermissionTierer` with a second method for one caller.
//
// ⚠️ The call is logged by failure class only — neither the payload nor the
// command is logged, because the payload is the operator's card text and the
// command is a command.
//
// ⚠️ The three non-manager arms are reported SEPARATELY, unlike the permission
// path: an approve card is where most operator-targeted cards land, so "no
// command to rate", "no classifier to rate it with" and "the classifier said
// operator" are the distinctions a reader actually counts.
func (a *attentionStore) approveCommandManagerVerdict(
	ctx context.Context,
	payload Payload,
) (bool, RoutingReason) {
	if a.permissionTier == nil {
		return false, RoutingReasonApproveClassifierUnavailable
	}
	command, _, ok := ParseApprovePayload(payload)
	if !ok {
		return false, RoutingReasonApproveNoCommand
	}
	tier, err := a.permissionTier.ClassifyPayload(ctx, "Bash: "+command)
	if err != nil {
		glog.Warningf("action=approve_command_tier_unresolved error=%v", err)
		return false, RoutingReasonApproveClassifierUnavailable
	}
	if tier == RoutineBashTierManager || tier == RoutineBashTierAllowlist {
		return true, ""
	}
	return false, RoutingReasonApproveClassifierOperator
}

// newItem builds a fresh item in the open state. The store owns ItemID, State,
// CreatedAt and the answer fields; the producer owns everything else.
//
// ⚠️ `createdAt`, `target`, `reason` and `escalateAt` are resolved by the
// caller, BEFORE the write transaction: `resolveTarget` reads the spawn ledger,
// which is this same Bolt DB, and a nested read under the write lock fails
// silently. See Push.
func (a *attentionStore) newItem(
	ctx context.Context,
	request PushRequest,
	createdAt libtime.DateTime,
	target Target,
	reason RoutingReason,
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
		AskTool:           request.AskTool,
		RequestID:         request.RequestID,
		QuestionID:        request.QuestionID,
		GateHeld:          request.GateHeld,
		WorkerMode:        request.WorkerMode,
		State:             OpenState,
		CreatedAt:         createdAt,
		// FirstSeenAt is written ONCE, here, from the same instant as CreatedAt —
		// and never again. A duplicate re-push rewrites CreatedAt but leaves this
		// alone, which is what keeps a card's board position stable. See
		// Item.FirstSeenAt.
		FirstSeenAt:   &createdAt,
		AskedAt:       askedAtOrNil(request.AskedAt),
		ExpiresAt:     expiresAt,
		Target:        target,
		RoutingReason: reason,
		Subject:       request.Subject,
		EscalateAt:    escalateAt,
		// Recorded so the renewal pass can tell this deadline from a producer's
		// own TTL. See Item.ExpiresAtDefaulted.
		ExpiresAtDefaulted: defaulted,
	}
	if err := item.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate item failed")
	}
	return item, nil
}
