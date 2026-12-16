// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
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
	// ⚠️ An `approve` card is tiered by the command it CARRIES, exactly as a
	// `permission` card is tiered by its payload — not by the interrupt class
	// alone. The class used to be operator-tier unconditionally, so every card
	// the approve-run helper posted for a routine command went to the operator
	// even when a manager owned the session and was allowed to answer it.
	//
	// ⚠️ The `permission` mechanism is EXCLUDED here, not an oversight: a
	// permission gate is also `approve`-class and must keep its own tiering path
	// below (`permissionTierIsManager`, which reads the `Tool: text` payload).
	// Catching it here would rate a permission card by a fenced command it does
	// not carry and send every held gate to the operator.
	//
	// The command read here is the one `ParseApprovePayload` extracts from the
	// payload, and that payload is what the helper later executes, so the string
	// tiered and the string run are the same string. A manager- or allowlist-tier
	// verdict falls through to the structural owner below; anything else — an
	// operator verdict, no classifier, a failed call, or a payload carrying no
	// command — keeps the card with the operator, which is the fail-open
	// direction the rest of this function uses.
	//
	// ⚠️ The classifier's verdict is NOT sufficient on its own: it rates a Bash
	// command's blast radius, and it does not recognise every form the answer side
	// refuses. Two store-side rules therefore win over a manager verdict.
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
	if request.InterruptClass == ApproveInterruptClass &&
		request.AnswerMechanism != PermissionAnswerMechanism {
		// ⚠️ The two string rules run FIRST and short-circuit: each is a pure read of
		// the fenced command, while the classifier is a subprocess with a timeout, so
		// a card either rule already reserves for the operator never needs the
		// classifier's opinion.
		if approveCommandIsOperatorOnly(request.Payload) ||
			approveCommandRunsScriptFile(request.Payload) ||
			!a.approveCommandIsManager(ctx, request.Payload) {
			return OperatorTarget, nil
		}
	} else if requestIsOperatorTier(request) {
		// Operator-tier forms target the operator even when a manager owns the
		// session.
		return OperatorTarget, nil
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
	if request.AnswerMechanism == PermissionAnswerMechanism &&
		a.permissionCardTargetsOperator(ctx, request) {
		return OperatorTarget, nil
	}
	// ⚠️ Ownership resolves from the LIVENESS subject, but the producer is named
	// separately: a card's liveness ref may name a manager while the session that
	// raised it is a worker, and a worker's task under a goal must not be routed
	// to a topic tier that cannot answer it. The producer-aware form is used when
	// the tier supports it; the plain form stays the fallback so a fake that
	// implements only `OwnerTier` keeps working.
	var target Target
	var ok bool
	if aware, isAware := a.ownerTier.(ProducerAwareOwnerTier); isAware {
		target, ok = aware.OwnerTierFor(
			ctx,
			ownerTierSessionID(request),
			producerSessionID(request),
		)
	} else {
		target, ok = a.ownerTier.OwnerTier(ctx, ownerTierSessionID(request))
	}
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
	target = reserveFleetForOperator(target, request.InterruptClass)
	after, escalates := target.EscalateAfter()
	if !escalates {
		return target, nil
	}
	escalateAt := now.Add(after)
	return target, &escalateAt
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

// permissionCardTargetsOperator reports whether a permission card is the
// operator's before ownership is consulted.
//
// A question card (an AskUserQuestion park published as `permission`) skips the
// payload classifier — its payload is question text that names no tool — and is
// instead judged by the pick rule's operator-word check. Every other permission
// card keeps the classifier path.
func (a *attentionStore) permissionCardTargetsOperator(
	ctx context.Context,
	request PushRequest,
) bool {
	if isQuestionCardRequest(request) {
		return questionCardIsOperatorTier(request)
	}
	return !a.permissionTierIsManager(ctx, request.Payload)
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

// permissionTierIsManager reports whether the classifier placed this card at or
// below the manager tier, so ownership may decide it.
//
// False is the operator direction, for every way the tier can be unknown: no
// classifier attached (off, missing, or unwired), a failed or timed-out call, an
// operator verdict, and a tier this store does not recognise. ⚠️ The call is
// logged by failure class only — the error text carries neither the payload nor
// the classifier's output, and the payload is the operator's card text.
func (a *attentionStore) permissionTierIsManager(ctx context.Context, payload Payload) bool {
	if a.permissionTier == nil {
		return false
	}
	tier, err := a.permissionTier.ClassifyPayload(ctx, payload.String())
	if err != nil {
		glog.Warningf("action=permission_tier_unresolved error=%v", err)
		return false
	}
	return tier == RoutineBashTierManager || tier == RoutineBashTierAllowlist
}

// approveCommandIsManager reports whether the classifier placed the command an
// approve card carries at or below the manager tier, so ownership may decide the
// card.
//
// False is the operator direction, for every way the tier can be unknown: no
// classifier attached, a payload carrying no fenced command, a failed or
// timed-out call, an operator verdict, and a tier this store does not recognise.
// That is the same fail-open direction `permissionTierIsManager` uses, and it is
// what keeps a routine card with the operator when the classifier cannot answer.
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
func (a *attentionStore) approveCommandIsManager(ctx context.Context, payload Payload) bool {
	if a.permissionTier == nil {
		return false
	}
	command, _, ok := ParseApprovePayload(payload)
	if !ok {
		return false
	}
	tier, err := a.permissionTier.ClassifyPayload(ctx, "Bash: "+command)
	if err != nil {
		glog.Warningf("action=approve_command_tier_unresolved error=%v", err)
		return false
	}
	return tier == RoutineBashTierManager || tier == RoutineBashTierAllowlist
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
		AskTool:           request.AskTool,
		RequestID:         request.RequestID,
		QuestionID:        request.QuestionID,
		WorkerMode:        request.WorkerMode,
		State:             OpenState,
		CreatedAt:         createdAt,
		// FirstSeenAt is written ONCE, here, from the same instant as CreatedAt —
		// and never again. A duplicate re-push rewrites CreatedAt but leaves this
		// alone, which is what keeps a card's board position stable. See
		// Item.FirstSeenAt.
		FirstSeenAt: &createdAt,
		AskedAt:     askedAtOrNil(request.AskedAt),
		ExpiresAt:   expiresAt,
		Target:      target,
		Subject:     request.Subject,
		EscalateAt:  escalateAt,
		// Recorded so the renewal pass can tell this deadline from a producer's
		// own TTL. See Item.ExpiresAtDefaulted.
		ExpiresAtDefaulted: defaulted,
	}
	if err := item.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate item failed")
	}
	return item, nil
}
