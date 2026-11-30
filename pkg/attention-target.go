// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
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
