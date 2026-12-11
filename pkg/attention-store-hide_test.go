// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	stderrors "errors"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("Hide", func() {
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

	push := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("session-" + dedupKey.String()),
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-" + dedupKey.String()),
			DedupKey:        dedupKey,
			InterruptClass:  "ack",
			Payload:         "this session is parked on a prompt in its own pane",
			AnswerMechanism: pkg.AckAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// withoutHidden returns the item's JSON with the hide stamp zeroed, so a
	// before/after comparison asserts that NOTHING ELSE changed — state, the
	// answer fields, the flag pair, the delivery fields and every field added
	// later. A hide that closed or answered the item would fail here.
	withoutHidden := func(item *pkg.Item) string {
		clone := *item
		clone.HiddenAt = nil
		b, err := json.Marshal(clone)
		Expect(err).To(BeNil())
		return string(b)
	}

	get := func(itemID pkg.ItemID) *pkg.Item {
		item, err := store.Get(ctx, itemID)
		Expect(err).To(BeNil())
		return item
	}

	It("stamps the hide and leaves the item open and answerable", func() {
		item := push("park:hideopen")

		hidden, err := store.Hide(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(hidden.HiddenAt).NotTo(BeNil())

		read := get(item.ItemID)
		Expect(read.HiddenAt).NotTo(BeNil())
		// The whole point of the write: a park card must stay open so the wake
		// job keeps suppressing its re-post and the retract can still close it.
		Expect(read.State).To(Equal(pkg.OpenState))
		Expect(read.AnsweredAt).To(BeNil())
		Expect(read.AnsweredBy).To(BeEmpty())
	})

	It("changes nothing but the hide stamp on an open item", func() {
		item := push("park:hideonly")
		_, err := store.Flag(ctx, item.ItemID, "asked the wrong team")
		Expect(err).To(BeNil())
		before := withoutHidden(get(item.ItemID))

		_, err = store.Hide(ctx, item.ItemID)
		Expect(err).To(BeNil())

		after := get(item.ItemID)
		Expect(after.HiddenAt).NotTo(BeNil())
		Expect(withoutHidden(after)).To(Equal(before))
	})

	It("refuses to hide an item that is not open", func() {
		item := push("park:hideclosed")
		_, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())

		_, err = store.Hide(ctx, item.ItemID)
		Expect(stderrors.Is(err, pkg.ErrItemNotOpen)).To(BeTrue())
	})

	It("clears the stamp on unhide and is idempotent", func() {
		item := push("park:unhide")
		_, err := store.Hide(ctx, item.ItemID)
		Expect(err).To(BeNil())

		_, err = store.Unhide(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(get(item.ItemID).HiddenAt).To(BeNil())

		// A second unhide carries no stamp to clear and is already in the
		// requested state, so it succeeds rather than refusing.
		_, err = store.Unhide(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(get(item.ItemID).HiddenAt).To(BeNil())
	})

	It("clears the stamp on an answered item, because unhide is not state-gated", func() {
		item := push("park:unhideanswered")
		_, err := store.Hide(ctx, item.ItemID)
		Expect(err).To(BeNil())
		_, err = store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())

		_, err = store.Unhide(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(get(item.ItemID).HiddenAt).To(BeNil())
	})

	It("returns ErrItemNotFound for an unknown id", func() {
		_, err := store.Hide(ctx, pkg.ItemID("no-such-item"))
		Expect(stderrors.Is(err, pkg.ErrItemNotFound)).To(BeTrue())

		_, err = store.Unhide(ctx, pkg.ItemID("no-such-item"))
		Expect(stderrors.Is(err, pkg.ErrItemNotFound)).To(BeTrue())
	})
})
