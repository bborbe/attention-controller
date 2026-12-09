// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// The emitting store is a decorator whose whole contract is "delegate the drain,
// then record one emission naming what it delivered". The specs are written
// against a faked inner store for the same reason the notifying store's are: a
// real store would put its own validation between the assertion and the thing
// being asserted.
var _ = Describe("Emitting attention store", func() {
	var ctx context.Context
	var inner *mocks.AttentionStore
	var sink *recordingEmissionSink
	var clock libtime.CurrentDateTime
	var store pkg.AttentionStore

	var createdAtA libtime.DateTime
	var createdAtB libtime.DateTime

	BeforeEach(func() {
		ctx = context.Background()
		inner = &mocks.AttentionStore{}
		sink = &recordingEmissionSink{}
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, stdtime.December, 8, 12, 0, 0, 0, stdtime.UTC))
		store = pkg.NewEmittingAttentionStore(inner, sink, clock)

		createdAtA = libtime.NewDateTime(2026, stdtime.December, 8, 10, 0, 0, 0, stdtime.UTC)
		createdAtB = libtime.NewDateTime(2026, stdtime.December, 8, 11, 0, 0, 0, stdtime.UTC)
	})

	Context("when the drain delivers cards", func() {
		BeforeEach(func() {
			inner.DrainPendingWakesReturns(pkg.Items{
				{ItemID: "aaaa", CreatedAt: createdAtA},
				{ItemID: "bbbb", CreatedAt: createdAtB},
			}, nil)
		})

		It("returns the drained cards unchanged", func() {
			items, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(items).To(HaveLen(2))
			Expect(items[0].ItemID).To(Equal(pkg.ItemID("aaaa")))
		})

		It("records one emission naming every delivered card", func() {
			_, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(sink.records).To(HaveLen(1))
			Expect(sink.records[0].ManagerSession).To(Equal("manager-1"))
			Expect(sink.records[0].ItemIDs).To(Equal([]pkg.ItemID{"aaaa", "bbbb"}))
		})

		It("records no single ItemID for a multi-card drain", func() {
			_, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(sink.records[0].ItemID).To(Equal(pkg.ItemID("")))
		})

		It("carries each card's own CreatedAt, parallel to ItemIDs", func() {
			_, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(sink.records[0].ItemCreatedAt).To(Equal([]libtime.DateTime{
				createdAtA, createdAtB,
			}))
			Expect(sink.records[0].ItemCreatedAt).To(HaveLen(len(sink.records[0].ItemIDs)))
		})

		It("stamps the emission from the injected clock", func() {
			_, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			// A literal, not clock.Now(): comparing to the same clock would pass
			// even if SetNow had never been called.
			Expect(sink.records[0].EmittedAt).To(Equal(
				libtime.NewDateTime(2026, stdtime.December, 8, 12, 0, 0, 0, stdtime.UTC),
			))
		})

		It("marks the emission with the store-drain carrier", func() {
			_, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(sink.records[0].Carrier).To(Equal(pkg.WakeCarrierStoreDrain))
		})

		It("records a single-item drain's ItemID as well", func() {
			inner.DrainPendingWakesReturns(pkg.Items{
				{ItemID: "cccc", CreatedAt: createdAtA},
			}, nil)
			_, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(sink.records[0].ItemID).To(Equal(pkg.ItemID("cccc")))
			Expect(sink.records[0].ItemIDs).To(Equal([]pkg.ItemID{"cccc"}))
		})
	})

	Context("when the drain delivers nothing", func() {
		BeforeEach(func() {
			inner.DrainPendingWakesReturns(pkg.Items{}, nil)
		})

		It("records no emission", func() {
			items, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(items).To(BeEmpty())
			Expect(sink.records).To(BeEmpty())
		})
	})

	Context("when the drain returns a nil slice", func() {
		// The real store returns a nil Items on an empty drain — it never
		// initialises the slice — so this is the shape production actually emits.
		BeforeEach(func() {
			inner.DrainPendingWakesReturns(nil, nil)
		})

		It("records no emission", func() {
			items, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(items).To(BeEmpty())
			Expect(sink.records).To(BeEmpty())
		})
	})

	Context("when no sink is wired", func() {
		BeforeEach(func() {
			store = pkg.NewEmittingAttentionStore(inner, nil, clock)
			inner.DrainPendingWakesReturns(pkg.Items{
				{ItemID: "aaaa", CreatedAt: createdAtA},
			}, nil)
		})

		It("still returns the delivered cards", func() {
			items, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(items).To(HaveLen(1))
		})
	})

	Context("when the drain fails", func() {
		BeforeEach(func() {
			inner.DrainPendingWakesReturns(nil, pkg.ErrManagerSessionRequired)
		})

		It("returns the error and records no emission", func() {
			_, err := store.DrainPendingWakes(ctx, "")
			Expect(err).To(Equal(pkg.ErrManagerSessionRequired))
			Expect(sink.records).To(BeEmpty())
		})
	})

	Context("when the emission write fails", func() {
		BeforeEach(func() {
			sink.err = stderrors.New("disk full")
			inner.DrainPendingWakesReturns(pkg.Items{
				{ItemID: "aaaa", CreatedAt: createdAtA},
			}, nil)
		})

		It("still returns the delivered cards — the delivery already happened", func() {
			items, err := store.DrainPendingWakes(ctx, "manager-1")
			Expect(err).To(BeNil())
			Expect(items).To(HaveLen(1))
			Expect(sink.records).To(HaveLen(1))
		})
	})

	Context("for a method other than the drain", func() {
		It("delegates without recording an emission", func() {
			inner.GetReturns(nil, nil)
			_, err := store.Get(ctx, "aaaa")
			Expect(err).To(BeNil())
			Expect(inner.GetCallCount()).To(Equal(1))
			Expect(sink.records).To(BeEmpty())
		})
	})
})
