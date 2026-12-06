// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// scriptedBackfiller returns the scripted errors in order, then succeeds.
type scriptedBackfiller struct {
	errs  []error
	calls int
}

func (s *scriptedBackfiller) BackfillStageDeltaObservations(
	_ context.Context,
	_ func(pkg.StageDeltaBackfillResult) error,
) (pkg.StageDeltaBackfillResult, error) {
	s.calls++
	if s.calls <= len(s.errs) {
		return pkg.StageDeltaBackfillResult{}, s.errs[s.calls-1]
	}
	return pkg.StageDeltaBackfillResult{Rows: 3, Batches: 1}, nil
}

var _ = Describe("StageDeltaBackfillJob", func() {
	It("retries a failed run and returns nil once the fill completes", func() {
		backfiller := &scriptedBackfiller{errs: []error{stderrors.New("disk busy")}}
		job := pkg.NewStageDeltaBackfillJob(backfiller, stdtime.Millisecond)

		Expect(job.Run(context.Background())).To(BeNil())
		Expect(backfiller.calls).To(Equal(2))
	})

	// ⚠️ The runner cancels every sibling on the first error, so the job must
	// never hand one up — a cancelled context ends it quietly.
	It("returns nil, not an error, when the context ends mid-retry", func() {
		backfiller := &scriptedBackfiller{errs: []error{
			stderrors.New("one"), stderrors.New("two"), stderrors.New("three"),
		}}
		job := pkg.NewStageDeltaBackfillJob(backfiller, stdtime.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			stdtime.Sleep(20 * stdtime.Millisecond)
			cancel()
		}()

		Expect(job.Run(ctx)).To(BeNil())
		Expect(backfiller.calls).To(Equal(1))
	})

	It("refuses a non-positive retry interval", func() {
		job := pkg.NewStageDeltaBackfillJob(&scriptedBackfiller{}, 0)
		Expect(job.Run(context.Background())).NotTo(BeNil())
	})
})
