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
	"github.com/golang/glog"
)

// EscalationInterval is how often the escalation arm looks for items whose
// deadline has passed.
//
// ⚠️ It is well under the shortest tier window (120 s), so a deadline is acted
// on within seconds rather than at the next tier's cadence. The cost is one
// in-process store read per tick; a tick with nothing expired writes nothing.
const EscalationInterval = 10 * time.Second

// EscalationJob moves an unanswered item's target one tier up when its deadline
// passes, and advances the deadline for the new tier.
//
// It is the arm that makes `escalate_at` mean something. Without it a card
// targeted at a dead manager sits open forever: it is not on the operator's
// board (target ≠ operator) and no manager is alive to answer it — a filter
// arrived at from a new direction. With it, that card is a LATE one: goal →
// topic → fleet → operator, one rung per deadline.
type EscalationJob interface {
	// Run escalates until the context is cancelled.
	Run(ctx context.Context) error

	// EscalateOnce runs one pass. It is a seam so a spec can drive a pass
	// deterministically with a fake clock instead of sleeping.
	EscalateOnce(ctx context.Context) error
}

// NewEscalationJob creates the escalation arm.
func NewEscalationJob(
	store AttentionStore,
	scope GoalScope,
	now libtime.CurrentDateTimeGetter,
) EscalationJob {
	return &escalationJob{store: store, scope: scope, now: now}
}

type escalationJob struct {
	store AttentionStore
	scope GoalScope
	now   libtime.CurrentDateTimeGetter
}

// Run escalates until the context is cancelled.
func (j *escalationJob) Run(ctx context.Context) error {
	ticker := time.NewTicker(EscalationInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("escalation job stopped")
			return nil
		case <-ticker.C:
			if err := j.EscalateOnce(ctx); err != nil {
				glog.Warningf("job=escalation action=error error=%v", err)
			}
		}
	}
}

// EscalateOnce moves every open item whose deadline has passed one tier up.
//
// ⚠️ A failed move is logged and skipped, never fatal: the item keeps its
// target and the next pass retries it, which is the same delay-not-drop
// direction the target model exists for. The compare-and-set on `from` means a
// retry cannot double-hop a card that moved in between.
func (j *escalationJob) EscalateOnce(ctx context.Context) error {
	items, err := j.store.Read(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "read attention items failed")
	}
	now := j.now.Now()
	moved := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if item.EscalateAt == nil || item.EscalateAt.Time().After(now.Time()) {
			continue
		}
		// An answered card is settled — a held `permission` answer still reads
		// `open`, but climbing it would rewrite the target AFTER the answer and
		// misattribute the answer to a higher tier (measured 2026-12-28: item
		// 6090b897…). The store refuses the move too; skipping here keeps the
		// pass from logging a move it was never going to make.
		if item.AnsweredAt != nil {
			continue
		}
		next, ok := nextTarget(item.Target, j.scope)
		if !ok {
			// The operator is terminal: nothing climbs past it. Clear the
			// deadline so the item stops being examined every tick.
			if _, err := j.store.AdvanceTarget(ctx, item.ItemID, item.Target, item.Target, nil); err != nil {
				glog.Warningf(
					"job=escalation action=settle_error item=%s error=%v", item.ItemID, err,
				)
			}
			continue
		}
		deadline := escalateAtFor(next, now)
		didMove, err := j.store.AdvanceTarget(ctx, item.ItemID, item.Target, next, deadline)
		if err != nil {
			glog.Warningf(
				"job=escalation action=move_error item=%s from=%s to=%s error=%v",
				item.ItemID, item.Target, next, err,
			)
			continue
		}
		if !didMove {
			continue
		}
		glog.V(2).Infof(
			"job=escalation action=escalated item=%s from=%s to=%s", item.ItemID, item.Target, next,
		)
		moved++
	}
	if moved > 0 {
		glog.Infof("job=escalation action=pass escalated=%d", moved)
	}
	return nil
}

// nextTarget returns the tier one rung above current, and false when current is
// terminal.
//
// ⚠️ A goal with no declaring topic climbs straight to the fleet: the topic
// rung does not exist for it, and inventing one would leave the card on a tier
// nothing serves. Every other hop is exactly one rung, and the chain stops at
// the operator rather than climbing past it.
func nextTarget(current Target, scope GoalScope) (Target, bool) {
	value := string(current)
	if goal, ok := strings.CutPrefix(value, GoalTargetPrefix); ok {
		if scope != nil {
			if topic, found := scope.TopicOf(goal); found && topic != "" {
				return Target(TopicTargetPrefix + topic), true
			}
		}
		return FleetTarget, true
	}
	if strings.HasPrefix(value, TopicTargetPrefix) {
		return FleetTarget, true
	}
	if current == FleetTarget {
		return OperatorTarget, true
	}
	return "", false
}

// escalateAtFor returns the deadline an item at target carries from now, or nil
// when the target is terminal.
func escalateAtFor(target Target, now libtime.DateTime) *libtime.DateTime {
	after, ok := target.EscalateAfter()
	if !ok {
		return nil
	}
	deadline := now.Add(after)
	return &deadline
}
