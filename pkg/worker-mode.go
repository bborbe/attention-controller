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

// WorkerMode is the kind of worker a session is, as its own supervisor resolved
// it at spawn.
//
// ⚠️ It is declared by the producer and stored unchanged. The store never derives
// it: a tab session and a headless one differ in something the store cannot
// observe from a card, and a derived value would silently disagree with the
// process that actually holds the gate.
type WorkerMode string

const (
	// HeadlessWorkerMode is a session with no pane, whose stdin is owned by its
	// supervisor. It cannot receive a keystroke, so a claimless answer is the
	// only channel it has.
	HeadlessWorkerMode WorkerMode = "headless"
	// InteractiveWorkerMode is a session with a pane and an operator at the
	// keyboard.
	InteractiveWorkerMode WorkerMode = "interactive"
)

// WorkerModes is a collection of WorkerMode.
type WorkerModes []WorkerMode

// AvailableWorkerModes holds every legal declared mode.
//
// ⚠️ The empty value is deliberately absent. It is a stored state — every card
// created before this field existed carries it — but it is not something a
// producer may declare, and treating it as a legal declaration would let a
// producer opt into the legacy path.
var AvailableWorkerModes = WorkerModes{
	HeadlessWorkerMode,
	InteractiveWorkerMode,
}

// String returns the mode as a string.
func (m WorkerMode) String() string {
	return string(m)
}

// Validate returns an error when the mode is neither empty nor a legal
// declaration.
func (m WorkerMode) Validate(ctx context.Context) error {
	if m == "" {
		return nil
	}
	if !AvailableWorkerModes.Contains(m) {
		return errors.Wrapf(ctx, validation.Error, "unknown worker mode '%s'", m)
	}
	return nil
}

// Contains reports whether the collection holds the given mode.
func (m WorkerModes) Contains(mode WorkerMode) bool {
	return collection.Contains(m, mode)
}

// AdmitsClaimlessAnswer reports whether an answer that names no claim may be
// admitted for this card.
//
// The rule it encodes: a headless worker has no pane and no keystroke channel,
// so a claimless answer is the only way its gate can be settled — admit it. An
// interactive worker has a pane, so a claimless answer is ambiguous about who
// answered and must not be admitted. An ABSENT mode is a card created before the
// field existed; it is legacy, admitted and counted, never dropped — refusing it
// would strand every pre-existing card at deploy time.
func (i Item) AdmitsClaimlessAnswer() bool {
	return i.WorkerMode == "" || i.WorkerMode == HeadlessWorkerMode
}

// IsLegacyWorkerMode reports whether the card predates the worker-mode field.
func (i Item) IsLegacyWorkerMode() bool {
	return i.WorkerMode == ""
}

// GateWaiting reports whether this card is a headless permission card with no
// bound gate request id — a prompt queued behind another permission prompt of
// its session, waiting for its own park to register.
//
// ⚠️ It is derived rather than only read from GateHeld so a card created before
// the field existed (empty RequestID, headless) is held too: an unbound
// headless card can never be delivered by the wrapper's answer route, and
// offering it as answerable is the refusal the operator was handed after the
// click.
func (i Item) GateWaiting() bool {
	if i.AnswerMechanism != PermissionAnswerMechanism ||
		i.State != OpenState ||
		i.AnsweredAt != nil ||
		i.RequestID != "" {
		return false
	}
	return i.GateHeld || i.WorkerMode == HeadlessWorkerMode
}

// GateHoldReason is the plain text the board shows on a held permission card
// in place of answer controls. Empty when the card is not held.
func (i Item) GateHoldReason() string {
	if !i.GateWaiting() {
		return ""
	}
	if i.QuestionID == "" {
		return "waiting for its permission prompt to be matched — not answerable yet"
	}
	return "waiting behind another permission prompt of this session"
}

// AnswerDeliverableByBoard reports whether the board may offer an answer for
// this card — the condition the board row renders `can_release` from.
//
// It is deliberately a SUPERSET of the store's refusal rule
// (`!AdmitsClaimlessAnswer()`), so a control the page shows is always a decision
// the store will take; the board row narrows it further for a legacy card with a
// resolved pane, which the store cannot see.
//
//   - A live hook invocation can release a tab prompt, so `liveClaim` admits it.
//   - A HELD card is refused EVEN with a live claim: its gate has not
//     registered, so the store refuses every answer (`ErrGateHeld`) and the
//     board must not offer one.
//   - A headless card has no pane and no keystroke channel; its wrapper owns its
//     stdin, so a claimless answer is its only channel — admit it — unless it is
//     HELD waiting for its gate to bind, in which case no answer can be delivered
//     until the bind lands.
//   - A LEGACY card (created before `worker_mode` existed) is admitted and
//     counted rather than stranded: refusing it would dead-end every pre-existing
//     card at deploy time. The board row narrows this to cards with no resolved
//     pane, where the legacy card is provably headless.
//   - An INTERACTIVE card with no live invocation has neither a waiting hook nor
//     a claimless channel, so the board must not offer a decision it cannot
//     honour — only the pane can release it.
func (i Item) AnswerDeliverableByBoard(liveClaim bool) bool {
	if i.AnswerMechanism != PermissionAnswerMechanism ||
		i.State != OpenState ||
		i.AnsweredAt != nil {
		return false
	}
	if i.GateWaiting() {
		return false
	}
	return liveClaim || i.AdmitsClaimlessAnswer()
}
