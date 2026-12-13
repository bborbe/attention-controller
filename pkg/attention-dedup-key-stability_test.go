// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// A dedup key is the identity open-scoped suppression compares, so it must be
// a function of the gate and nothing else. A key carrying a per-post value
// never matches its own previous post, and every re-post mints another card.
//
// Measured 2026-12-13: session 090c392a composed
// `--dedup-key prw-v0331-mirror-fresh-$(date +%s)` inline, and one approval
// question reached the board as three open cards.
var _ = Describe("Dedup key stability at the push path", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// validRequest fills every field a producer must supply so each case
	// declares only the dedup key under test.
	validRequest := func(dedupKey pkg.DedupKey) pkg.PushRequest {
		return pkg.PushRequest{
			ProducerID:      "producer-1",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     "session:producer-1",
			DedupKey:        dedupKey,
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		}
	}

	It("accepts the fixture, so the refusals below are about the key alone", func() {
		Expect(validRequest("prw-v0331-mirror").Validate(ctx)).To(BeNil())
	})

	DescribeTable(
		"refuses a dedup key that carries a per-post value",
		func(key pkg.DedupKey) {
			err := validRequest(key).Validate(ctx)
			Expect(err).To(HaveOccurred(),
				"a moving dedup key must be refused at the push path, not stored")
			Expect(err.Error()).To(ContainSubstring("per-post"),
				"the refusal must name the defect it is guarding against")
		},
		Entry("epoch second", pkg.DedupKey("prw-v0331-mirror-fresh-1797117855")),
		// Same shape, without the incident's "fresh" token: a guard matching
		// that token would refuse nothing real, so it must fail here.
		Entry("epoch second, no incident token", pkg.DedupKey("prw-v0331-mirror-1797117855")),
		// A caller that joins its nonce with another separator is composing the
		// same moving key; a guard anchored on a literal '-' misses it.
		Entry(
			"epoch second after an underscore",
			pkg.DedupKey("prw-v0331-mirror-fresh_1797117855"),
		),
		Entry("epoch second after a colon", pkg.DedupKey("prw-v0331-mirror-fresh:1797117855")),
	)

	DescribeTable(
		"accepts a stable dedup key",
		func(key pkg.DedupKey) {
			Expect(validRequest(key).Validate(ctx)).To(BeNil(),
				"a key that names the gate must not be refused")
		},
		Entry("plain slug", pkg.DedupKey("prw-v0331-mirror")),
		Entry("small numeric suffix", pkg.DedupKey("prw-v0331-mirror-2")),
		Entry("eight-digit park id", pkg.DedupKey("park:12345678")),
		Entry(
			"command approval hash",
			pkg.DedupKey("command-approval:5677c8c0f657e69e43c88770a95b5423e7f40e1c"),
		),
		Entry("heartbeat watch key", pkg.DedupKey("heartbeat-48h-watch-terminal")),
		// A date suffix is not guardable: this is the measured stable key from
		// pkg/decision-record_test.go, and refusing it would break a live
		// producer on the day it was posted.
		Entry("dated name", pkg.DedupKey("sun-k3s-migration-nuke-2026-11-24")),
		// A uuid suffix is not guardable either: these two are stable,
		// session-scoped keys, and a uuid arm refuses them — the regression the
		// 2026-12-13 review caught.
		Entry("compact key", pkg.DedupKey("compact:9f2c1d4e-7a3b-4c8e-9d1f-2b6a0c5e8d31")),
		Entry(
			"compact approval key",
			pkg.DedupKey("compact-approval:9f2c1d4e-7a3b-4c8e-9d1f-2b6a0c5e8d31"),
		),
		Entry(
			"uuid suffix",
			pkg.DedupKey("prw-v0331-mirror-fresh-9f2c1d4e-7a3b-4c8e-9d1f-2b6a0c5e8d31"),
		),
	)

	It("returns the existing open item for a re-post and keeps two gates distinct", func() {
		first, err := store.Push(ctx, validRequest("prw-v0331-mirror"))
		Expect(err).To(BeNil())
		for i := 0; i < 2; i++ {
			_, err = store.Push(ctx, validRequest("prw-v0331-mirror"))
			Expect(err).To(BeNil())
		}
		items, err := store.Read(ctx)
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(1), "three posts of one gate must leave one open item")
		Expect(items[0].ItemID).To(Equal(first.ItemID),
			"the re-post must return the existing item, not mint a twin")

		_, err = store.Push(ctx, validRequest("prw-v0332-mirror"))
		Expect(err).To(BeNil())
		items, err = store.Read(ctx)
		Expect(err).To(BeNil())
		Expect(items).To(HaveLen(2), "two distinct gates must stay two cards")
	})
})
