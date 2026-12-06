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

var _ = Describe("StageDeltaBackfillJob", func() {
	var (
		backfiller *mocks.StageDeltaBackfiller
		clock      libtime.CurrentDateTimeGetter
	)

	BeforeEach(func() {
		backfiller = &mocks.StageDeltaBackfiller{}
		clock = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(stdtime.Date(2026, 12, 6, 15, 0, 0, 0, stdtime.UTC))
		})
	})

	It("retries a failed run and returns nil once the fill completes", func() {
		backfiller.BackfillStageDeltaObservationsReturnsOnCall(
			0, pkg.StageDeltaBackfillResult{}, stderrors.New("disk busy"),
		)
		backfiller.BackfillStageDeltaObservationsReturnsOnCall(
			1, pkg.StageDeltaBackfillResult{Rows: 3, Batches: 1}, nil,
		)
		job := pkg.NewStageDeltaBackfillJob(backfiller, clock, stdtime.Millisecond)

		Expect(job.Run(context.Background())).To(BeNil())
		Expect(backfiller.BackfillStageDeltaObservationsCallCount()).To(Equal(2))
	})

	// ⚠️ The runner cancels every sibling on the first error, so the job must
	// never hand one up — a cancelled context ends it quietly.
	It("returns nil, not an error, when the context ends mid-retry", func() {
		backfiller.BackfillStageDeltaObservationsReturns(
			pkg.StageDeltaBackfillResult{}, stderrors.New("still busy"),
		)
		job := pkg.NewStageDeltaBackfillJob(backfiller, clock, stdtime.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			defer GinkgoRecover()
			stdtime.Sleep(20 * stdtime.Millisecond)
			cancel()
		}()

		Expect(job.Run(ctx)).To(BeNil())
		Expect(backfiller.BackfillStageDeltaObservationsCallCount()).To(Equal(1))
	})

	It("refuses a non-positive retry interval", func() {
		job := pkg.NewStageDeltaBackfillJob(backfiller, clock, 0)
		Expect(job.Run(context.Background())).NotTo(BeNil())
		Expect(backfiller.BackfillStageDeltaObservationsCallCount()).To(Equal(0))
	})
})
