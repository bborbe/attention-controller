// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package windows is the ONE definition of every escalation delay and every
// channel waiting window in the attention stack.
//
// ⚠️ Nothing in this package is a convenience wrapper. Rule R17 — a channel's
// waiting window is at least the sum of the escalation delays on its card's
// route to its last answerer — is only enforceable if the delays and the
// windows are read from the same place. A consumer that keeps its own copy of a
// number is the defect this package exists to remove, however equal the two
// copies happen to be today.
//
// The definition is `windows.json`, embedded into the binary. It is JSON rather
// than Go constants because the same numbers are consumed by a Go hook, a
// Python hook and a hook manifest; a Go constant cannot cross those boundaries
// and a copied literal cannot be tested against its source.
package windows

import (
	"context"
	_ "embed"
	"encoding/json"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/validation"
)

//go:embed windows.json
var definitionJSON []byte

// Definition is the single definition of every escalation delay and every
// channel waiting window, in whole seconds so that every consumer — Go, Python
// and JSON — can read it without a unit convention of its own.
type Definition struct {
	// GoalSeconds is a goal manager's answer window.
	GoalSeconds int64 `json:"goal_seconds"`
	// TopicSeconds is a topic manager's answer window.
	TopicSeconds int64 `json:"topic_seconds"`
	// FleetSeconds is the fleet manager's answer window.
	FleetSeconds int64 `json:"fleet_seconds"`
	// TabHookSeconds is the tab permission hook's deadline.
	TabHookSeconds int64 `json:"tab_hook_seconds"`
	// WorkerQuestionSeconds is the worker-question hook's polling budget.
	WorkerQuestionSeconds int64 `json:"worker_question_seconds"`
	// HeadlessParkSeconds is how long a headless permission park waits.
	HeadlessParkSeconds int64 `json:"headless_park_seconds"`
}

// Goal is the goal tier's answer window.
func (d Definition) Goal() time.Duration {
	return time.Duration(d.GoalSeconds) * time.Second
}

// Topic is the topic tier's answer window.
func (d Definition) Topic() time.Duration {
	return time.Duration(d.TopicSeconds) * time.Second
}

// Fleet is the fleet tier's answer window.
func (d Definition) Fleet() time.Duration {
	return time.Duration(d.FleetSeconds) * time.Second
}

// TabHook is the tab permission hook's deadline.
func (d Definition) TabHook() time.Duration {
	return time.Duration(d.TabHookSeconds) * time.Second
}

// WorkerQuestion is the worker-question hook's polling budget.
func (d Definition) WorkerQuestion() time.Duration {
	return time.Duration(d.WorkerQuestionSeconds) * time.Second
}

// HeadlessPark is how long a headless permission park waits.
func (d Definition) HeadlessPark() time.Duration {
	return time.Duration(d.HeadlessParkSeconds) * time.Second
}

// GoalRouteSum is how long a card whose first target is a goal waits before the
// operator sees it. A goal that declares a topic climbs through it; one that
// does not climbs straight to the fleet, exactly as nextTarget does.
func (d Definition) GoalRouteSum(withTopic bool) time.Duration {
	sum := d.Goal() + d.Fleet()
	if withTopic {
		sum += d.Topic()
	}
	return sum
}

// TopicRouteSum is how long a card whose first target is a topic waits before
// the operator sees it.
func (d Definition) TopicRouteSum() time.Duration {
	return d.Topic() + d.Fleet()
}

// MaxRouteSum is the longest route any manager-tier card can take, and
// therefore the floor every channel window must meet.
func (d Definition) MaxRouteSum() time.Duration {
	if goal := d.GoalRouteSum(true); goal > d.TopicRouteSum() {
		return goal
	}
	return d.TopicRouteSum()
}

// Validate enforces R17: every channel window is at least the longest route a
// card can take to its last answerer.
//
// ⚠️ It validates the windows this stack owns. A window that belongs to another
// binary is checked by that binary against the same definition; validating it
// here would make this service refuse to start over a number it does not
// enforce.
func (d Definition) Validate(ctx context.Context) error {
	floor := d.MaxRouteSum()
	checks := validation.All{
		validation.Name("goal_seconds", positive(d.GoalSeconds)),
		validation.Name("topic_seconds", positive(d.TopicSeconds)),
		validation.Name("fleet_seconds", positive(d.FleetSeconds)),
		validation.Name("tab_hook_seconds", positive(d.TabHookSeconds)),
		validation.Name("worker_question_seconds", positive(d.WorkerQuestionSeconds)),
		validation.Name("headless_park_seconds", positive(d.HeadlessParkSeconds)),
		validation.Name("tab_hook", atLeast("tab_hook", d.TabHook(), floor)),
		validation.Name("headless_park", atLeast("headless_park", d.HeadlessPark(), floor)),
	}
	if err := checks.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate windows")
	}
	return nil
}

// positive reports whether value is greater than zero.
func positive(value int64) validation.HasValidation {
	return validation.HasValidationFunc(func(ctx context.Context) error {
		if value <= 0 {
			return errors.Wrapf(ctx, validation.Error, "must be positive, got %d", value)
		}
		return nil
	})
}

// atLeast reports whether a channel's window outlasts the longest route.
func atLeast(name string, window, floor time.Duration) validation.HasValidation {
	return validation.HasValidationFunc(func(ctx context.Context) error {
		if window < floor {
			return errors.Wrapf(
				ctx,
				validation.Error,
				"window %s is %s, shorter than the longest route %s",
				name,
				window,
				floor,
			)
		}
		return nil
	})
}

// Default is the definition every consumer reads.
var Default = mustLoad()

func mustLoad() Definition {
	var definition Definition
	if err := json.Unmarshal(definitionJSON, &definition); err != nil {
		// Embedded at build time: a malformed definition is a build defect, not a
		// runtime condition, so there is no context to thread and no caller to
		// return to.
		panic(err)
	}
	return definition
}
