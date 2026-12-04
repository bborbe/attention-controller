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
