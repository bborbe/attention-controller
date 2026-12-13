// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/handler"
)

// A spawned child is stripped of CLAUDE_CODE_SESSION_ID, so it cannot supply
// resolved_by. The token minted for it at spawn is what proves its own identity
// — and crucially it proves the CHILD's, not the parent's, so the child does not
// collapse into the session that spawned it.
//
// ⚠️ The bindings are PERSISTED, and that is the load-bearing half: a restart
// used to empty the registry while every child it served kept running, so each
// child's token stopped verifying forever and its writer retried into a 403
// storm. The "survives a restart" case below is the control — it fails on the
// in-memory version this replaced.
var _ = Describe("ChildTokenRegistry", func() {
	var ctx context.Context
	var db libkv.DB
	var registry *handler.ChildTokenRegistry

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		registry, err = handler.NewChildTokenRegistry(ctx, db)
		Expect(err).To(BeNil())
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	It("verifies a token against the session it was registered for", func() {
		Expect(registry.Register(ctx, "child-1", "tok-a")).To(BeNil())
		Expect(registry.Verify("child-1", "tok-a")).To(BeTrue())
	})

	It("rejects a token presented for a different session", func() {
		Expect(registry.Register(ctx, "child-1", "tok-a")).To(BeNil())
		Expect(registry.Verify("child-2", "tok-a")).To(BeFalse())
	})

	It("rejects an unknown session rather than treating it as a wildcard", func() {
		Expect(registry.Verify("nobody", "tok-a")).To(BeFalse())
	})

	It("rejects an empty session or token", func() {
		Expect(registry.Register(ctx, "child-1", "tok-a")).To(BeNil())
		Expect(registry.Verify("", "tok-a")).To(BeFalse())
		Expect(registry.Verify("child-1", "")).To(BeFalse())
	})

	It("stops honouring a token after Forget", func() {
		Expect(registry.Register(ctx, "child-1", "tok-a")).To(BeNil())
		Expect(registry.Forget(ctx, "child-1")).To(BeNil())
		Expect(registry.Verify("child-1", "tok-a")).To(BeFalse())
	})

	It("replaces the previous token when a session re-registers", func() {
		Expect(registry.Register(ctx, "child-1", "tok-a")).To(BeNil())
		Expect(registry.Register(ctx, "child-1", "tok-b")).To(BeNil())
		Expect(registry.Verify("child-1", "tok-a")).To(BeFalse())
		Expect(registry.Verify("child-1", "tok-b")).To(BeTrue())
	})

	// SC3's control: a second registry over the same store is what a restart
	// produces, and the binding must outlive the first one.
	It("survives a restart: a fresh registry over the same store verifies the token", func() {
		Expect(registry.Register(ctx, "child-1", "tok-a")).To(BeNil())
		reloaded, err := handler.NewChildTokenRegistry(ctx, db)
		Expect(err).To(BeNil())
		Expect(reloaded.Verify("child-1", "tok-a")).To(BeTrue())
	})

	// SC3's negative half: durability must not be bought by writing the
	// credential to disk.
	It("persists a digest, never the raw token", func() {
		Expect(registry.Register(ctx, "child-1", "tok-a")).To(BeNil())
		values := make([]string, 0, 1)
		store := libkv.NewStoreTx[string, string](handler.ChildTokenBucketName)
		Expect(db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
			return store.Map(ctx, tx, func(ctx context.Context, key string, value string) error {
				values = append(values, value)
				return nil
			})
		})).To(BeNil())
		Expect(values).To(HaveLen(1))
		Expect(values[0]).NotTo(Equal("tok-a"))
		Expect(values[0]).NotTo(ContainSubstring("tok-a"))
		// `<unix seconds>:<sha256 hex>` — the digest half is 32 bytes hex-encoded,
		// and the stamp is what lets a sweep bound the bucket.
		Expect(values[0]).To(MatchRegexp(`^[0-9]+:[0-9a-f]{64}$`))
	})

	// The bucket grows one row per spawn and nothing else deletes it, so a TTL
	// sweep is what keeps it bounded.
	It("sweeps a binding older than the TTL", func() {
		store := libkv.NewStoreTx[string, string](handler.ChildTokenBucketName)
		Expect(db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			return store.Add(ctx, tx, "ancient", "1:"+strings.Repeat("a", 64))
		})).To(BeNil())
		reloaded, err := handler.NewChildTokenRegistry(ctx, db)
		Expect(err).To(BeNil())
		swept, err := reloaded.Sweep(ctx, time.Hour)
		Expect(err).To(BeNil())
		Expect(swept).To(Equal(1))
		values := make([]string, 0, 1)
		Expect(db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
			return store.Map(ctx, tx, func(ctx context.Context, key string, value string) error {
				values = append(values, key)
				return nil
			})
		})).To(BeNil())
		Expect(values).To(BeEmpty())
	})
})

var _ = Describe("BoardTokenVerifier child channel", func() {
	var ctx context.Context
	var db libkv.DB
	var registry *handler.ChildTokenRegistry

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		registry, err = handler.NewChildTokenRegistry(ctx, db)
		Expect(err).To(BeNil())
		Expect(registry.Register(ctx, "child-1", "tok-a")).To(BeNil())
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	It("verifies a child that presents its own registered token", func() {
		verifier := &handler.BoardTokenVerifier{ChildTokens: registry}
		got := verifier.VerifyValues(handler.Presented{
			Declared:     "goal manager x",
			ChildSession: "child-1",
			ChildToken:   "tok-a",
		})
		Expect(got.Outcome).To(Equal(handler.AnswererVerified))
		// The child's own session, never the parent's.
		Expect(got.Arm).To(Equal("child-1"))
	})

	It("refuses a child token that does not match the session it names", func() {
		verifier := &handler.BoardTokenVerifier{ChildTokens: registry}
		got := verifier.VerifyValues(handler.Presented{
			Declared:     "goal manager x",
			ChildSession: "child-2",
			ChildToken:   "tok-a",
		})
		Expect(got.Outcome).To(Equal(handler.AnswererUnverified))
	})
})
