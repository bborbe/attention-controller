// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/boardmetrics"
)

// writerProbe issues a one-row write every interval and records how long each
// waited, standing in for the delivery arms that queued behind the unbatched
// fill.
type writerProbe struct {
	mu      sync.Mutex
	writes  int
	maxWait stdtime.Duration
}

func (w *writerProbe) run(ctx context.Context, db libkv.DB, interval stdtime.Duration) {
	bucket := libkv.NewBucketName("stage-delta-harness-writer")
	ticker := stdtime.NewTicker(interval)
	defer ticker.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		started := stdtime.Now()
		err := db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			b, err := tx.CreateBucketIfNotExists(ctx, bucket)
			if err != nil {
				return err
			}
			return b.Put(ctx, []byte(fmt.Sprintf("%09d", i)), []byte("x"))
		})
		waited := stdtime.Since(started)
		if err != nil {
			return
		}
		w.mu.Lock()
		w.writes++
		if waited > w.maxWait {
			w.maxWait = waited
		}
		w.mu.Unlock()
	}
}

// ⚠️ OPT-IN: runs only with STAGE_DELTA_STORE_COPY pointing at a COPY of a real
// bolt.db. It MUTATES that file (drops the observations bucket, writes the
// fill), so never point it at the live store. It is SC4 of the task "Stage-Delta
// Backfill Holds the Board's Write Lock for 22 Minutes".
var _ = Describe("Stage-delta backfill on a production copy", func() {
	It("fills a full store in batches while a concurrent writer keeps writing", func() {
		path := os.Getenv("STAGE_DELTA_STORE_COPY")
		if path == "" {
			Skip("set STAGE_DELTA_STORE_COPY to a copy of bolt.db to run")
		}
		ctx := context.Background()
		db, err := libboltkv.OpenFile(ctx, path)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()

		err = db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			err := tx.DeleteBucket(ctx, libkv.NewBucketName("attention-stage-delta-observations"))
			if err != nil && !isBucketNotFound(err) {
				return err
			}
			err = tx.DeleteBucket(ctx, libkv.NewBucketName("attention-stage-delta-backfill"))
			if err != nil && !isBucketNotFound(err) {
				return err
			}
			return nil
		})
		Expect(err).To(BeNil())

		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store := pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		registry := prometheus.NewRegistry()
		boardmetrics.NewStageDeltaCollector(ctx, registry, store, libtime.NewCurrentDateTime())

		probeCtx, stopProbe := context.WithCancel(ctx)
		probe := &writerProbe{}
		var probeDone sync.WaitGroup
		probeDone.Add(1)
		go func() {
			defer probeDone.Done()
			probe.run(probeCtx, db, 100*stdtime.Millisecond)
		}()

		var midGather stdtime.Duration
		midSeries := -1
		started := stdtime.Now()
		result, err := store.BackfillStageDeltaObservations(
			ctx,
			func(progress pkg.StageDeltaBackfillResult) error {
				if progress.Batches != 1 {
					return nil
				}
				// Mid-backfill scrape, fired from the batch boundary, never a sleep.
				gatherStarted := stdtime.Now()
				families, gatherErr := registry.Gather()
				midGather = stdtime.Since(gatherStarted)
				if gatherErr != nil {
					return gatherErr
				}
				midSeries = countStageDeltaSeries(families)
				return nil
			},
		)
		duration := stdtime.Since(started)
		stopProbe()
		probeDone.Wait()
		Expect(err).To(BeNil())

		probe.mu.Lock()
		writes, maxWait := probe.writes, probe.maxWait
		probe.mu.Unlock()
		writesPerSecond := float64(writes) / duration.Seconds()
		GinkgoWriter.Printf(
			"SC4 rows=%d batches=%d duration=%s writes=%d writes_per_s=%.1f max_writer_wait=%s mid_gather=%s mid_series=%d\n",
			result.Rows,
			result.Batches,
			duration,
			writes,
			writesPerSecond,
			maxWait,
			midGather,
			midSeries,
		)
		fmt.Fprintf(
			os.Stderr,
			"SC4 rows=%d batches=%d duration=%s writes=%d writes_per_s=%.1f max_writer_wait=%s mid_gather=%s mid_series=%d\n",
			result.Rows,
			result.Batches,
			duration,
			writes,
			writesPerSecond,
			maxWait,
			midGather,
			midSeries,
		)

		Expect(result.Rows).To(BeNumerically(">=", 194000))
		Expect(writesPerSecond).To(BeNumerically(">=", 1))
		Expect(maxWait).To(BeNumerically("<", stdtime.Second))
		Expect(midGather).To(BeNumerically("<", 100*stdtime.Millisecond))
		Expect(midSeries).To(Equal(0))

		// After the marker: every pair id present in the bucket reports samples.
		present := map[uint8]bool{}
		Expect(store.StageDeltaObservationsEach(ctx, func(pairID uint8, _ float64) error {
			present[pairID] = true
			return nil
		})).To(BeNil())
		Expect(present).NotTo(BeEmpty())
		families, err := registry.Gather()
		Expect(err).To(BeNil())
		Expect(countStageDeltaSeries(families)).To(Equal(4))
		samples := stageDeltaSamplesByPair(families)
		for pairID := range present {
			Expect(samples[pairID]).To(BeNumerically(">=", 1), "pair %d", pairID)
		}
	})
})

func countStageDeltaSeries(families []*dto.MetricFamily) int {
	count := 0
	for _, family := range families {
		if family.GetName() == "attention_stage_delta_seconds" {
			count += len(family.GetMetric())
		}
	}
	return count
}

// stageDeltaSamplesByPair maps each series' from/to labels back to the store's
// pair id and returns its sample count.
func stageDeltaSamplesByPair(families []*dto.MetricFamily) map[uint8]uint64 {
	ids := map[string]uint8{
		"asked>created":      pkg.StageDeltaAskedToCreated,
		"created>displayed":  pkg.StageDeltaCreatedToDisplayed,
		"displayed>answered": pkg.StageDeltaDisplayedToAnswered,
		"answered>delivered": pkg.StageDeltaAnsweredToDelivered,
	}
	out := map[uint8]uint64{}
	for _, family := range families {
		if family.GetName() != "attention_stage_delta_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			out[ids[labels["from"]+">"+labels["to"]]] = metric.GetHistogram().GetSampleCount()
		}
	}
	return out
}

func isBucketNotFound(err error) bool {
	return errors.Is(err, libkv.BucketNotFoundError)
}
