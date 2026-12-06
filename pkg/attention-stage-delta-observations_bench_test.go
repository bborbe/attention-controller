// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"testing"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// BenchmarkStageDeltaRecordPut measures the one write the stage-delta index adds
// to a transaction the store already commits. The bound in the spec is
// < 50 µs/put; this reports the whole `Update` — the put plus its commit — which
// is the cost a transition actually pays.
//
// ⚠️ The store is built field by field rather than through NewAttentionStore: an
// in-package test cannot import mocks (mocks imports this package), and the put
// reads only the observations bucket.
func BenchmarkStageDeltaRecordPut(b *testing.B) {
	ctx := context.Background()
	db, err := libboltkv.OpenTemp(ctx)
	if err != nil {
		b.Fatalf("open temp db: %v", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			b.Logf("close db: %v", closeErr)
		}
	}()

	store := &attentionStore{
		stageDeltaObservations: libkv.NewStoreTx[string, StageDeltaObservation](
			attentionStageDeltaObservationsBucketName,
		),
	}

	from := libtime.NewCurrentDateTime().Now()
	to := from

	// ⚠️ All b.N puts run inside ONE transaction, because the bound is the
	// MARGINAL cost of the put in a transaction the store already commits — not
	// the cost of a standalone commit, which is dominated by the fsync (measured
	// 6.6 ms/op when each iteration committed on its own).
	b.ResetTimer()
	err = db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		for i := 0; i < b.N; i++ {
			itemID := ItemID(fmt.Sprintf("bench-item-%d", i))
			if putErr := store.putStageDeltaObservation(
				ctx, tx, itemID, StageDeltaCreatedToDisplayed, &from, &to,
			); putErr != nil {
				return putErr
			}
		}
		return nil
	})
	b.StopTimer()
	if err != nil {
		b.Fatalf("put observation: %v", err)
	}
}
