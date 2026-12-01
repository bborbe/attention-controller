// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"testing"
)

// deliverySessionID must resolve the ASKING session, and the two sources disagree
// on exactly the cards that matter: a relayed card names the relayer in
// producer_id and the worker who asked in liveness_ref. Producer-first would
// deliver the answer into the relayer's conversation, and would record a
// different target_session than the wrapper's own `subjectSessionID` — which is
// what makes a misroute reading uninterpretable.
func TestDeliverySessionIDPrefersTheLivenessSession(t *testing.T) {
	const askedBy = "8425420a-1095-435f-9aa9-2253a7a6eeda"
	const relayer = "1bb9a8b4-f503-4287-bd47-3adb66732f73"

	ctx := context.Background()
	item := Item{
		ProducerID:  ProducerID(relayer),
		LivenessRef: LivenessRef("owner:" + askedBy),
	}

	got, ok := deliverySessionID(ctx, item)
	if !ok {
		t.Fatalf("deliverySessionID reported no target for a card with a liveness session")
	}
	if got != askedBy {
		t.Fatalf(
			"deliverySessionID = %q, want the asking session %q (producer-first would answer %q)",
			got,
			askedBy,
			relayer,
		)
	}
}

// The producer stays the fallback: a card with no parseable liveness ref still
// has a target.
func TestDeliverySessionIDFallsBackToTheProducer(t *testing.T) {
	const producer = "1bb9a8b4-f503-4287-bd47-3adb66732f73"

	ctx := context.Background()
	item := Item{
		ProducerID:  ProducerID(producer),
		LivenessRef: LivenessRef("unparseable"),
	}

	got, ok := deliverySessionID(ctx, item)
	if !ok {
		t.Fatalf("deliverySessionID reported no target for a card with a producer id")
	}
	if got != producer {
		t.Fatalf("deliverySessionID = %q, want the producer fallback %q", got, producer)
	}
}
