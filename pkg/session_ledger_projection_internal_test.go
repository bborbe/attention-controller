// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
)

// BenchmarkLedgerIdentityList pins the claim that a WARM projected read
// allocates nothing.
//
// ⚠️ **The claim is the point of the change, not a nicety.** The projection
// exists so a caller can read six fields instead of twenty-six; if the handler
// re-marshalled rows on every request it would move that allocation onto this
// service instead of removing it, and the census would still pay it — one hop
// later. A non-zero `B/op` here is therefore a regression, not a measurement
// note.
//
// The body buffer is reused across iterations on purpose: a fresh `bytes.Buffer`
// per iteration would report the harness's own allocation and hide the store's.
func BenchmarkLedgerIdentityList(b *testing.B) {
	ctx := context.Background()
	db, err := libboltkv.OpenTemp(ctx)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	store := NewSessionLedgerStore(db)
	spawned := libtime.DateTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	for i := 0; i < 100; i++ {
		entry := SessionLedgerEntry{
			SessionID: fmt.Sprintf("%08d-0000-4000-8000-000000000000", i),
			AgentID:   fmt.Sprintf("agent_%d", i),
			Label:     "a worker",
			Role:      "agent",
			Mode:      "headless",
			Location:  LocalSessionHeartbeatLocation,
			SpawnedAt: spawned,
		}
		if err := store.Post(ctx, entry); err != nil {
			b.Fatal(err)
		}
	}

	// Warm the projected fragments, so the measured loop reads cache only.
	var warm bytes.Buffer
	if err := store.ListJSONIdentity(ctx, &warm, nil); err != nil {
		b.Fatal(err)
	}

	buf := &bytes.Buffer{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf.Reset()
		if err := store.ListJSONIdentity(ctx, buf, nil); err != nil {
			b.Fatal(err)
		}
	}
}
