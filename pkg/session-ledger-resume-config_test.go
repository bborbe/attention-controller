// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// The resume-configuration fields the wrapper reads back from the spawn ledger
// when it resumes a session: the permission mode the worker runs in, its tool
// allowlist and its explicit model. The store only carries them — the wrapper
// decides what a resume does with them.
var _ = Describe("SessionLedgerEntry resume configuration fields", func() {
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

	It("round-trips permission_mode, allowed_tools and model", func() {
		entry := ledgerEntry(ledgerSessionA, "2026-12-28T10:00:00Z")
		entry.PermissionMode = "acceptEdits"
		entry.AllowedTools = []string{"Read", "Edit"}
		entry.Model = "claude-opus-5-6"
		Expect(store.Post(ctx, entry)).To(BeNil())

		got, found, err := store.Get(ctx, ledgerSessionA)
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())
		Expect(got.PermissionMode).To(Equal("acceptEdits"))
		Expect(got.AllowedTools).To(Equal([]string{"Read", "Edit"}))
		Expect(got.Model).To(Equal("claude-opus-5-6"))
	})

	It("patches permission_mode without touching the rest of the row", func() {
		entry := ledgerEntry(ledgerSessionA, "2026-12-28T10:00:00Z")
		entry.PermissionMode = "auto"
		entry.Launcher = "/usr/local/bin/cc-private"
		Expect(store.Post(ctx, entry)).To(BeNil())

		merged, found, err := store.Patch(ctx, ledgerSessionA, pkg.SessionLedgerPatch{
			"permission_mode": json.RawMessage(`"acceptEdits"`),
		})
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())
		Expect(merged.PermissionMode).To(Equal("acceptEdits"))
		Expect(merged.Launcher).To(Equal("/usr/local/bin/cc-private"))
	})

	It("keeps the new fields absent on a row that never set them", func() {
		Expect(store.Post(ctx, ledgerEntry(ledgerSessionB, "2026-12-28T10:00:00Z"))).To(BeNil())
		got, found, err := store.Get(ctx, ledgerSessionB)
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())
		Expect(got.PermissionMode).To(BeEmpty())
		Expect(got.AllowedTools).To(BeEmpty())
		Expect(got.Model).To(BeEmpty())
	})
})
