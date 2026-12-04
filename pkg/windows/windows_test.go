// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package windows_test

import (
	"context"
	"testing"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/validation"

	"github.com/bborbe/attention-controller/pkg/windows"
)

// TestDefaultSatisfiesR17 is the R17 acceptance test: the shipped definition's
// windows are each at least the longest route a card can take.
func TestDefaultSatisfiesR17(t *testing.T) {
	if err := windows.Default.Validate(context.Background()); err != nil {
		t.Fatalf("Default must satisfy R17: %v", err)
	}
}

// TestDefaultTabHookMeetsTheGoalTopicRoute pins the value SC5 raises: a tab
// permission hook must outlast a card that climbs goal -> topic -> fleet ->
// operator.
func TestDefaultTabHookMeetsTheGoalTopicRoute(t *testing.T) {
	route := windows.Default.GoalRouteSum(true)
	if windows.Default.TabHook() < route {
		t.Fatalf("tab hook %s is shorter than the goal+topic route %s",
			windows.Default.TabHook(), route)
	}
	if windows.Default.HeadlessPark() < route {
		t.Fatalf("headless park %s is shorter than the goal+topic route %s",
			windows.Default.HeadlessPark(), route)
	}
}

// TestValidateRejectsAShortWindow is the failing-window test: a definition whose
// tab hook is below the longest route must be refused.
func TestValidateRejectsAShortWindow(t *testing.T) {
	definition := windows.Default
	definition.TabHookSeconds = int64(definition.MaxRouteSum()/time.Second) - 1
	err := definition.Validate(context.Background())
	if err == nil {
		t.Fatal("a tab hook below the longest route must fail validation")
	}
	if !errors.Is(err, validation.Error) {
		t.Fatalf("want a validation error, got %v", err)
	}
}

// TestRouteSums pins the arithmetic every consumer relies on.
func TestRouteSums(t *testing.T) {
	if got, want := windows.Default.GoalRouteSum(true),
		windows.Default.Goal()+windows.Default.Topic()+windows.Default.Fleet(); got != want {
		t.Fatalf("goal+topic route: got %s want %s", got, want)
	}
	if got, want := windows.Default.GoalRouteSum(false),
		windows.Default.Goal()+windows.Default.Fleet(); got != want {
		t.Fatalf("goal route: got %s want %s", got, want)
	}
	if got, want := windows.Default.TopicRouteSum(),
		windows.Default.Topic()+windows.Default.Fleet(); got != want {
		t.Fatalf("topic route: got %s want %s", got, want)
	}
}
