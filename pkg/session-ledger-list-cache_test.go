// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"bytes"
	"context"
	"encoding/json"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("SessionLedgerStore ListJSON cache", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.SessionLedgerStore

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		store = pkg.NewSessionLedgerStore(db)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// listJSON streams the body into a buffer, which is what the handler does to
	// the response writer — the store no longer returns a []byte.
	listJSON := func() []byte {
		var buf bytes.Buffer
		Expect(store.ListJSON(ctx, &buf, nil)).To(Succeed())
		return buf.Bytes()
	}

	// encoded is what libhttp.SendJSONResponse writes for the same rows. It reads
	// each row back through Get rather than encoding List's result: List serves the
	// cache's decoded snapshot, which deliberately drops the two json.RawMessage
	// payloads (see ledgerListCache), while the list body keeps them. Comparing the
	// streaming body against List would compare it to a body that had already lost
	// the fields this spec exists to protect.
	encoded := func() []byte {
		entries, err := store.List(ctx)
		Expect(err).To(BeNil())
		full := make(pkg.SessionLedgerEntries, len(entries))
		for i, entry := range entries {
			got, found, err := store.Get(ctx, entry.SessionID)
			Expect(err).To(BeNil())
			Expect(found).To(BeTrue())
			full[i] = got
		}
		var buf bytes.Buffer
		Expect(json.NewEncoder(&buf).Encode(full)).To(Succeed())
		return buf.Bytes()
	}

	It("answers the same bytes SendJSONResponse would, including raw-message fields", func() {
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionA, "2026-10-13T10:00:00Z"))).To(Succeed())
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionB, "2026-10-13T11:00:00Z"))).To(Succeed())
		// The two json.RawMessage fields are where a per-row marshal could diverge
		// from the slice encoder: both reformat a RawMessage, and the test must prove
		// the streaming body keeps the same bytes for them.
		withBlobs := ledgerEntry(ledgerSessionC, "2026-10-13T12:00:00Z")
		withBlobs.Result = json.RawMessage(`{"subtype":"success","num_turns":7}`)
		withBlobs.ParkedPermission = json.RawMessage(`{"requestId":"perm_1","toolName":"Bash"}`)
		Expect(store.Post(ctx, withBlobs)).To(Succeed())

		Expect(listJSON()).To(Equal(encoded()))
	})

	It("answers an empty array, never null, for an empty store", func() {
		Expect(string(listJSON())).To(MatchJSON("[]"))
	})

	It("serves a repeat read from the cache, byte for byte", func() {
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionA, "2026-10-13T10:00:00Z"))).To(Succeed())

		first := listJSON()
		second := listJSON()
		Expect(second).To(Equal(first))
	})

	It("drops the cache on Post", func() {
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionA, "2026-10-13T10:00:00Z"))).To(Succeed())
		_ = listJSON()

		Expect(store.Post(ctx, ledgerEntry(ledgerSessionB, "2026-10-13T11:00:00Z"))).To(Succeed())
		body := listJSON()
		Expect(string(body)).To(ContainSubstring(ledgerSessionB))
		Expect(body).To(Equal(encoded()))
	})

	It("drops the cache on Patch", func() {
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionA, "2026-10-13T10:00:00Z"))).To(Succeed())
		_ = listJSON()

		_, found, err := store.Patch(ctx, ledgerSessionA, pkg.SessionLedgerPatch{
			"label": json.RawMessage(`"a patched worker"`),
		})
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())
		Expect(string(listJSON())).To(ContainSubstring("a patched worker"))
	})

	It("drops the cache on Import", func() {
		_ = listJSON()

		added, err := store.Import(ctx, pkg.SessionLedgerEntries{
			ledgerEntry(ledgerSessionC, "2026-10-13T12:00:00Z"),
		})
		Expect(err).To(BeNil())
		Expect(added).To(Equal(1))
		Expect(string(listJSON())).To(ContainSubstring(ledgerSessionC))
	})
})

// The decoded rows are cached for the same reason the encoded body is: the
// provenance resolver re-lists the whole ledger on every page refresh to build
// its `session id -> mode` map, and that read was 37.6 % of all allocation
// (measured 2026-11-03, 654 MB per ten minutes) for a ledger that changes only
// when a session posts.
var _ = Describe("SessionLedgerStore List cache", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.SessionLedgerStore

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		store = pkg.NewSessionLedgerStore(db)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	It("serves a repeat List from the cache", func() {
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionA, "2026-10-13T10:00:00Z"))).To(Succeed())

		first, err := store.List(ctx)
		Expect(err).To(BeNil())
		second, err := store.List(ctx)
		Expect(err).To(BeNil())
		// Same backing array: the second read did not touch BoltDB.
		Expect(&second[0]).To(BeIdenticalTo(&first[0]))
	})

	It("drops the cached rows on Post", func() {
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionA, "2026-10-13T10:00:00Z"))).To(Succeed())
		_, err := store.List(ctx)
		Expect(err).To(BeNil())

		Expect(store.Post(ctx, ledgerEntry(ledgerSessionB, "2026-10-13T11:00:00Z"))).To(Succeed())
		entries, err := store.List(ctx)
		Expect(err).To(BeNil())
		Expect(entries).To(HaveLen(2))
	})

	It("drops the cached rows on Patch", func() {
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionA, "2026-10-13T10:00:00Z"))).To(Succeed())
		_, err := store.List(ctx)
		Expect(err).To(BeNil())

		_, found, err := store.Patch(ctx, ledgerSessionA, pkg.SessionLedgerPatch{
			"label": json.RawMessage(`"a patched worker"`),
		})
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())

		entries, err := store.List(ctx)
		Expect(err).To(BeNil())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Label).To(Equal("a patched worker"))
	})
})
