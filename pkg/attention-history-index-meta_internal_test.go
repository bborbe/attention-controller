// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"time"

	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("historyIndexEntryFast", func() {
	ctx := context.Background()

	It("reads state and expiry from the top-level fields only", func() {
		created := libtime.DateTime(time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC))
		expires := libtime.DateTime(time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC))
		item := Item{
			ItemID:    "item-1",
			State:     OpenState,
			CreatedAt: created,
			ExpiresAt: &expires,
			// A payload carrying JSON-looking text must not confuse the scanner:
			// only top-level fields decide state and expiry.
			Payload: Payload(
				`nested {"state":"answered","created_at":"2000-01-01T00:00:00Z"} "state":"closed"`,
			),
		}
		raw, err := json.Marshal(item)
		Expect(err).NotTo(HaveOccurred())

		fastItem, fastRaw, err := historyIndexEntryFast(
			ctx,
			libkv.NewByteItem([]byte("key"), raw),
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(fastRaw).To(Equal(raw))
		Expect(fastItem.State).To(Equal(OpenState))
		Expect(fastItem.CreatedAt.Time()).To(BeTemporally("==", created.Time()))
		Expect(fastItem.ExpiresAt).NotTo(BeNil())
		Expect(fastItem.ExpiresAt.Time()).To(BeTemporally("==", expires.Time()))
	})

	It("treats a null expires_at as no producer deadline", func() {
		raw := []byte(
			`{"state":"answered","expires_at":null,"created_at":"2026-12-22T10:00:00Z"}`,
		)
		meta, err := parseHistoryIndexMeta(ctx, raw)
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.state).To(Equal(AnsweredState))
		Expect(meta.expiresAt).To(BeNil())
		Expect(meta.createdAt.Time()).To(
			BeTemporally("==", time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)),
		)
	})

	It("falls back to the full decode when the fast scan cannot read the entry", func() {
		// A non-object value cannot be scanned as a history entry; the fallback
		// reports the same error the full decode always reported.
		_, _, err := historyIndexEntryFast(
			ctx,
			libkv.NewByteItem([]byte("key"), []byte(`not-json`)),
		)
		Expect(err).To(HaveOccurred())
	})
})
