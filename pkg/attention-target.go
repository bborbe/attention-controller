// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// Target is who must answer an attention item: the operator, or a kinded
// manager subject.
//
// ⚠️ The subject is KINDED (`goal:<slug>` / `topic:<slug>`), not a bare slug:
// the escalation chain must know which tier it is looking at, and a bare slug
// cannot tell a goal from a topic of the same name.
type Target string

const (
	// OperatorTarget is the operator's own board.
	OperatorTarget Target = "operator"
	// GoalTargetPrefix names a goal manager's subject.
	GoalTargetPrefix = "goal:"
	// TopicTargetPrefix names a topic manager's subject.
	TopicTargetPrefix = "topic:"
	// FleetTarget names the fleet manager — the tier between topic and operator.
	// ⚠️ It is a bare value, not `fleet:<slug>`: there is exactly one fleet, so it
	// has no subject to name. Without it the goal→topic→fleet→operator chain could
	// not express its third rung.
	FleetTarget Target = "fleet"
)

// Tier escalation windows: how long an unanswered item may sit at each tier
// before its target climbs one rung.
//
// ⚠️ These are ANSWER latencies, not loop cadences. The manager round's measured
// median (1029 s) is how often a manager's loop runs; the gate feed fires on
// `hst:` within seconds, so a manager normally answers long before its window
// closes. Escalating early is the safe direction — the card is still open and
// the tier above can act on it.
const (
	// GoalTierWindow is a goal manager's answer window.
	GoalTierWindow = 120 * time.Second
	// TopicTierWindow is a topic manager's answer window.
	TopicTierWindow = 300 * time.Second
	// FleetTierWindow is the fleet manager's answer window.
	FleetTierWindow = 600 * time.Second
)

// EscalateAfter returns how long an item at this target may go unanswered
// before it climbs one tier, and false when the target is terminal.
//
// ⚠️ The operator is terminal: there is no rung above it, so an operator-targeted
// item carries no `escalate_at` at all. The fleet's window is the last one that
// escalates — to the operator.
func (t Target) EscalateAfter() (libtime.Duration, bool) {
	switch {
	case t.IsOperator():
		return 0, false
	case t == FleetTarget:
		return libtime.Duration(FleetTierWindow), true
	case strings.HasPrefix(string(t), GoalTargetPrefix):
		return libtime.Duration(GoalTierWindow), true
	case strings.HasPrefix(string(t), TopicTargetPrefix):
		return libtime.Duration(TopicTierWindow), true
	default:
		return 0, false
	}
}

// targetRank orders the tiers for the one comparison a re-push needs: a target
// may climb (escalation, or a producer setting `operator_only` on a later push)
// but never descend. The operator is the top rung and is terminal; an empty
// target reads as the operator, so it ranks there too.
//
// ⚠️ It ranks a SUBJECT as its tier, not as its identity: `goal:A` and `goal:B`
// are the same rank, so a re-push whose task moved between goals takes the new
// goal rather than being frozen at the old one. Only a tier change is a
// descent.
func targetRank(t Target) int {
	switch {
	case t.IsOperator():
		return 4
	case t == FleetTarget:
		return 3
	case strings.HasPrefix(string(t), TopicTargetPrefix):
		return 2
	case strings.HasPrefix(string(t), GoalTargetPrefix):
		return 1
	default:
		return 4
	}
}

// UndeterminedTarget is the target a card falls to when no tier can be
// determined. It is OperatorTarget by the schema's fail-open direction: an
// unresolvable card is the operator's, never nobody's.
//
// ⚠️ It DOCUMENTS the current default; it does not change it. A `permission`
// item has no tier classifier in the store — `permission-tier.py` is a
// Bash-only bridge (`routine-bash-classifier.go`), not injected here — so a
// permission gate resolves by ownership. Wiring the classifier into the store
// is a separate row; until then this constant names the default so a reader
// does not change it by accident.
const UndeterminedTarget Target = OperatorTarget

// requestIsOperatorTier reports whether a push is an operator-only form, so the
// store targets it at the operator even when a manager owns the session.
// `operatorTier()` is the ONE classifier for this; a second copy would drift.
func requestIsOperatorTier(request PushRequest) bool {
	return operatorTier(&Item{
		AnswerMechanism: request.AnswerMechanism,
		InterruptClass:  request.InterruptClass,
		ProducerKind:    request.ProducerKind,
		Payload:         request.Payload,
	})
}

// String returns the target as a string.
func (t Target) String() string {
	return string(t)
}

// IsOperator reports whether the item is the operator's to answer. An empty
// target reads as the operator — the pre-change default and the fail-open
// direction: an untargeted card is the operator's, never nobody's.
func (t Target) IsOperator() bool {
	return t == "" || t == OperatorTarget
}

// Validate accepts the empty target (read as operator), `operator`, `fleet`,
// and a non-empty `goal:` / `topic:` subject.
func (t Target) Validate(ctx context.Context) error {
	if t.IsOperator() || t == FleetTarget {
		return nil
	}
	value := string(t)
	for _, prefix := range []string{GoalTargetPrefix, TopicTargetPrefix} {
		if strings.HasPrefix(value, prefix) && strings.TrimPrefix(value, prefix) != "" {
			return nil
		}
	}
	return errors.Wrapf(ctx, validation.Error, "unknown target '%s'", value)
}
