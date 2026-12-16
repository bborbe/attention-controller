// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
)

// sweepGateGateSet is a SweepGateGateFeed backed by one store read.
type sweepGateGateSet map[string]bool

// HasOpenGate implements SweepGateGateFeed.
func (s sweepGateGateSet) HasOpenGate(sessionID string) bool {
	return s[sessionID]
}

// SweepGateOpenGates reads the store once and reports which sessions hold an
// unanswered gate.
//
// ⚠️ This is NOT a literal translation of the script's `is_open_gate`, and the
// difference is deliberate. The script read a *watcher event record* —
// `state`/`kind`/`event`/`detail`/`session_id` — because it ran as a separate
// process with no route to the store. This package runs inside the store, so the
// same question is asked of the stored items, and the fields do not line up
// one-to-one:
//
//   - script `state != answered`      → `Item.State` is not AnsweredState
//   - script `kind ∈ {permission, question}` → `AnswerMechanism` is permission or
//     message (an `ack` item is not a gate, and neither is a plain `message`
//     without a tool behind it)
//   - script `event == "Stop"`        → **`Item.AskTool == ""`**
//
// That last mapping is the one worth reading twice. The script needed a *second*
// guard — the `detail`-prefix test for `later (on ` — because `kind` alone could
// not tell a rendered closer panel from a real parked call: the `Stop` panel and
// the `Notification` elicitation both arrive as `kind: question`. `Item.AskTool`
// exists for exactly that job, and its own comment says a `Stop` closer is the
// case that matters. So in the store model the tool name answers the question
// directly, and the detail-prefix test is SUBSUMED rather than reproduced —
// carrying it over would add a text heuristic where a recorded fact now exists.
//
// ⚠️ One case genuinely differs and is resolved toward the over-report the script
// fixed: a record with NO event counted as a gate in the script ("nothing is
// silently reclassified"). Here an item with an empty `AskTool` does not, because
// in the store that is the Stop-closer shape rather than a pre-marker row.
func SweepGateOpenGates(
	ctx context.Context,
	store AttentionStore,
) (SweepGateGateFeed, error) {
	items, err := store.Read(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read attention items failed")
	}
	open := make(sweepGateGateSet, len(items))
	for _, item := range items {
		if !sweepGateIsOpenGate(item) {
			continue
		}
		// The producer is the session that asked, which is what the script keyed
		// its feed by. `LivenessRef` is deliberately not used: it describes how to
		// CHECK liveness (`<model>:<value>`, and the model may be a pane), not
		// which session the gate belongs to.
		open[string(item.ProducerID)] = true
	}
	return open, nil
}

// sweepGateIsOpenGate is the store-side equivalent of the script's `is_open_gate`.
func sweepGateIsOpenGate(item Item) bool {
	if item.State == AnsweredState || item.State == ClosedState {
		return false
	}
	switch item.AnswerMechanism {
	case PermissionAnswerMechanism, MessageAnswerMechanism:
	default:
		return false
	}
	// ⚠️ A gate is a RAISED, UNANSWERED call. A `Stop` closer renders a panel
	// describing what waiting looks like; it carries no tool, and counting it would
	// park every session that merely ended its turn.
	return item.AskTool != ""
}
