// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"testing"

	"github.com/bborbe/attention-controller/pkg"
)

// TestOperatorTargetedItemsKeepsOnlyOperator is SC2's discriminating probe: the
// board must render the operator-targeted item and the untargeted (empty) one,
// and must NOT render a goal-, topic- or fleet-targeted item.
func TestOperatorTargetedItemsKeepsOnlyOperator(t *testing.T) {
	items := pkg.Items{
		{ItemID: "op", Target: pkg.OperatorTarget},
		{ItemID: "empty"},
		{ItemID: "goal", Target: pkg.Target("goal:Some Goal")},
		{ItemID: "topic", Target: pkg.Target("topic:Some Topic")},
		{ItemID: "fleet", Target: pkg.FleetTarget},
	}
	got := operatorTargetedItems(items)
	if len(got) != 2 {
		t.Fatalf("want 2 operator-targeted items, got %d", len(got))
	}
	for _, item := range got {
		if !item.Target.IsOperator() {
			t.Fatalf("board rendered a non-operator item %q (target %q)", item.ItemID, item.Target)
		}
	}
}
