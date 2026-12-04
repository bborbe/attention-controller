// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "testing"

// TestManagerWakeSegmentCarriesTargetAndClass pins the two fields a woken
// manager needs to decide whether a card is its own: every segment names the
// card's target and its interrupt class, whatever tier the card sits at.
//
// ⚠️ It fails when either field is dropped, which is the whole point — the
// defect this replaces was a line that named the item, the producer and the
// payload and left the manager to infer a tier it could not see.
func TestManagerWakeSegmentCarriesTargetAndClass(t *testing.T) {
	tests := []struct {
		name       string
		item       Item
		provenance Provenance
		want       string
	}{
		{
			name: "operator target and approve class",
			item: Item{
				ItemID:         "abc123",
				Target:         OperatorTarget,
				InterruptClass: ApproveInterruptClass,
				Payload:        "Approve the deploy",
			},
			want: `abc123 target="operator" class="approve": Approve the deploy`,
		},
		{
			// A goal slug is a vault title, so it carries spaces and a colon.
			// The quotes are what keep the field tokenizable.
			name: "goal target with a spaced slug and pick class",
			item: Item{
				ItemID:         "def456",
				Target:         Target(GoalTargetPrefix + "Trading: Deploy to Prod"),
				InterruptClass: PickInterruptClass,
				Payload:        "Pick one",
			},
			want: `def456 target="goal:Trading: Deploy to Prod" class="pick": Pick one`,
		},
		{
			name: "empty target reads as operator",
			item: Item{
				ItemID:         "ghi789",
				InterruptClass: AckInterruptClass,
				Payload:        "Acknowledged",
			},
			want: `ghi789 target="operator" class="ack": Acknowledged`,
		},
		{
			name: "empty class reads as unknown",
			item: Item{
				ItemID: "jkl012",
				Target: FleetTarget,
			},
			want: `jkl012 target="fleet" class="unknown"`,
		},
		{
			name: "session name sits between id and the fields",
			item: Item{
				ItemID:         "mno345",
				Target:         OperatorTarget,
				InterruptClass: ApproveInterruptClass,
				Payload:        "FYI",
			},
			provenance: Provenance{SessionName: "Fleet Manager"},
			want:       `mno345 (Fleet Manager) target="operator" class="approve": FYI`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := managerWakeSegment(test.item, test.provenance); got != test.want {
				t.Errorf("managerWakeSegment() = %q, want %q", got, test.want)
			}
		})
	}
}

// TestManagerWakeBatchLineKeepsEachItemsFields guards the batch shape: one line
// carries every card's own target and class, so a batch that mixes tiers cannot
// read as one tier. A build that prints the fields once for the whole batch
// fails here.
func TestManagerWakeBatchLineKeepsEachItemsFields(t *testing.T) {
	items := []Item{
		{
			ItemID:         "aaa",
			Target:         OperatorTarget,
			InterruptClass: ApproveInterruptClass,
			Payload:        "First",
		},
		{
			ItemID:         "bbb",
			Target:         Target(GoalTargetPrefix + "Some Goal"),
			InterruptClass: PickInterruptClass,
			Payload:        "Second",
		},
	}
	got := managerWakeBatchLine(items, nil)
	want := `attention gate: aaa target="operator" class="approve": First; ` +
		`bbb target="goal:Some Goal" class="pick": Second`
	if got != want {
		t.Errorf("managerWakeBatchLine() = %q, want %q", got, want)
	}
}
