// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"regexp"
	"strings"
)

// OperatorTierWords is the operator-word list a `pick` payload must match to be
// operator-tier. It mirrors `attention-placement.py`'s `OPERATOR_WORDS` exactly,
// in the same order; `docs/operator-tier.md` carries the table and
// `TestOperatorTierDocMatchesCode` fails when the two drift.
var OperatorTierWords = []string{
	"prod",
	"production",
	"deploy",
	"make apply",
	"make buca",
	"merge",
	"release",
	"delete",
	"force",
	"secret",
	"credential",
	"token",
	"live trade",
	"TDR",
	"approve:",
}

// OperatorArmKind is how an arm value is matched against the operator set.
type OperatorArmKind string

const (
	// OperatorArmEquals matches the whole value.
	OperatorArmEquals OperatorArmKind = "equals"
	// OperatorArmContains matches a substring, mirroring the probe's `in by`.
	OperatorArmContains OperatorArmKind = "contains"
	// OperatorArmPrefix matches a leading substring.
	OperatorArmPrefix OperatorArmKind = "prefix"
)

// OperatorArm is one entry of the operator set.
type OperatorArm struct {
	Kind  OperatorArmKind
	Value string
}

// OperatorTierArms is the set of arms allowed to settle an operator-tier item.
// It mirrors `attention-placement.py`'s `answer_tier` exactly — same exact value,
// same substring, same prefix. `docs/operator-tier.md` carries the table and
// `TestOperatorTierDocMatchesCode` fails when the two drift.
var OperatorTierArms = []OperatorArm{
	{Kind: OperatorArmEquals, Value: "operator"},
	{Kind: OperatorArmContains, Value: "attention-board"},
	{Kind: OperatorArmPrefix, Value: "supervisor:attention-next"},
}

// operatorOnlyWords compiles OperatorTierWords into the case-insensitive pattern
// the probe uses (`re.I`), with one correction the probe needs: a word is bounded
// on the RIGHT only when it ends in a word character. `approve:` ends in a colon,
// so the probe's trailing `\b` never matches the canonical `approve: repair` form
// (a space after the colon is not a word boundary) and the token is a no-op
// there. The store bounds `approve:` on the left only, so it matches.
var operatorOnlyWords = func() *regexp.Regexp {
	closed := make([]string, 0, len(OperatorTierWords))
	open := make([]string, 0, len(OperatorTierWords))
	for _, word := range OperatorTierWords {
		quoted := regexp.QuoteMeta(word)
		if endsWithWordCharacter(word) {
			closed = append(closed, quoted)
		} else {
			open = append(open, quoted)
		}
	}
	parts := make([]string, 0, 2)
	if len(closed) > 0 {
		parts = append(parts, `\b(`+strings.Join(closed, "|")+`)\b`)
	}
	if len(open) > 0 {
		parts = append(parts, `\b(`+strings.Join(open, "|")+`)`)
	}
	return regexp.MustCompile(`(?i)(` + strings.Join(parts, "|") + `)`)
}()

// endsWithWordCharacter reports whether the last byte of word is a regex word
// character, so a trailing `\b` can follow it.
func endsWithWordCharacter(word string) bool {
	if word == "" {
		return false
	}
	last := word[len(word)-1]
	return last == '_' ||
		(last >= 'a' && last <= 'z') ||
		(last >= 'A' && last <= 'Z') ||
		(last >= '0' && last <= '9')
}

// operatorTier reports whether an item may be settled only by the operator.
//
// ⚠️ The `permission` class is not decided here: it is tiered by the classifier
// verdict stored on the item at PUSH time (`Target`), and the answer gate reads
// that stored decision in `operatorTierLowerArmRefused` — an operator-target
// permission card refuses a lower arm, a manager-tier permission card still
// answers, and `ManagerTierAnswerGrace` bounds an automated arm for 120 s on a
// card the routine policy held for a manager. The `ack` class is not governed —
// it is a separate operator-tier class with its own producer path, out of this
// rule's scope.
func operatorTier(item *Item) bool {
	if item.AnswerMechanism == PermissionAnswerMechanism {
		return false
	}
	switch item.InterruptClass {
	case ApproveInterruptClass:
		// ⚠️ An `approve` card is NOT unconditionally operator-tier any more: it is
		// tiered by the command it carries, in `resolveTarget`'s approve branch,
		// and its answer gate reads the stored `Item.Target`. This arm is the
		// fallback for any caller that asks about an approve item without going
		// through that branch — it keeps the pre-classifier answer, which is the
		// safe one.
		return true
	case InterruptClass("decision"):
		return true
	case PickInterruptClass:
		if item.ProducerKind == ManagerProducerKind {
			return true
		}
		return item.ProducerKind == SessionProducerKind &&
			operatorOnlyWords.MatchString(string(item.Payload))
	}
	return false
}

// operatorArm reports whether arm is one the operator answers through. The empty
// arm is not an operator arm — the callers decide separately whether a no-arm
// write is allowed, because a producer withdrawal and an armless answer mean
// different things.
// IsOperatorArm reports whether an arm is one the operator tier accepts.
//
// Exported for the answerer-identity check: a claimed operator arm must be
// proven through the operator's own channel, and that decision needs the same
// arm set the tier decision uses, not a second copy that could drift.
func IsOperatorArm(arm string) bool {
	return operatorArm(arm)
}

// AnswerTargetsOperator reports whether an answer to this card must carry an
// operator identity.
//
// ⚠️ It applies the SAME rule the store's answer gate applies, including the
// approve-card special case: an `approve` card's tier is decided at PUSH time
// from the command it carries and stored on the item, so re-deriving it here
// would classify a manager-tier approve card as operator-tier and refuse an
// answer the store would have settled. Reading the stored decision is the only
// way the two agree.
func AnswerTargetsOperator(item *Item) bool {
	if item.InterruptClass == ApproveInterruptClass &&
		item.AnswerMechanism != PermissionAnswerMechanism {
		return item.Target.IsOperator()
	}
	return operatorTier(item)
}

// AnswerTargetsManager reports whether an answer to this card must come from a
// session the controller can verify.
//
// It reads the SAME stored decision `AnswerTargetsOperator` reads, and takes the
// complement for the one class where that decision is made: an `approve` card
// whose tier was resolved at PUSH time and stored on the item. An approve card
// whose target is not the operator's was routed to a manager by the classifier
// (`approveCommandManagerVerdict`) or by ownership, so the answer that settles it must
// name a session, and the controller must be able to prove that session is live.
//
// ⚠️ The `permission` mechanism is excluded, exactly as the operator case
// excludes it: a permission gate's answer path is governed by
// ManagerTierAnswerGrace, and adding a second refusal rule there would refuse
// answers that gate deliberately lets through after its window.
//
// A card that is not an approve card is not manager-tier here: `pick` cards
// produced by a manager are already operator-tier (`operatorTier`), and every
// other class is routine, where an unverified arm must keep working.
func AnswerTargetsManager(item *Item) bool {
	if item.InterruptClass != ApproveInterruptClass {
		return false
	}
	if item.AnswerMechanism == PermissionAnswerMechanism {
		return false
	}
	return !item.Target.IsOperator()
}

func operatorArm(arm string) bool {
	for _, candidate := range OperatorTierArms {
		switch candidate.Kind {
		case OperatorArmEquals:
			if arm == candidate.Value {
				return true
			}
		case OperatorArmContains:
			if strings.Contains(arm, candidate.Value) {
				return true
			}
		case OperatorArmPrefix:
			if strings.HasPrefix(arm, candidate.Value) {
				return true
			}
		}
	}
	return false
}

// operatorTierLowerArmRefused reports whether this arm may not cause the
// transition on this item.
//
// allowEmptyArm is true on the close route — a producer withdrawing its own card
// names no arm and answers nothing — and false on the answer route, where an
// armless answer names no operator and is therefore refused.
func operatorTierLowerArmRefused(item *Item, arm string, allowEmptyArm bool) bool {
	operator := operatorTier(item)
	// ⚠️ An `approve` card's tier is decided at PUSH time from the command the
	// card carries (`resolveTarget` → `approveCommandManagerVerdict`) and stored on
	// the item. Re-deriving it here would need the classifier, and a failed call
	// would fail closed to `operator` — silently re-blocking the manager answer
	// this card was routed for. So read the decision the store already made.
	//
	// ⚠️ A `permission` card's tier is the classifier verdict stored on the item
	// at PUSH time (`permissionCardTarget`): an operator verdict keeps `Target`
	// on the operator even when a manager owns the session. A MANAGER-tier
	// permission card keeps its own tiering and `ManagerTierAnswerGrace`, but an
	// operator-target permission card may not be answered by a lower arm — the
	// permission mechanism is not an exemption from the operator tier.
	// Measured 2026-12-21: 6 rows where `answer_permission` classified the full
	// park input as manager while the store's stored-payload verdict kept the
	// card on the operator, and the manager's answer landed.
	//
	// An empty target reads as the operator, so a card stored before the field
	// existed stays refused to a lower arm: the fail-closed direction.
	if item.InterruptClass == ApproveInterruptClass &&
		item.AnswerMechanism != PermissionAnswerMechanism {
		operator = item.Target.IsOperator()
	}
	if item.AnswerMechanism == PermissionAnswerMechanism {
		operator = item.Target.IsOperator()
	}
	if arm == "" {
		return !allowEmptyArm && operator
	}
	return operator && !operatorArm(arm)
}
