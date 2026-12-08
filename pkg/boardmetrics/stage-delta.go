// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package boardmetrics

// This file holds the stage-delta histogram — how long each leg of a card's
// journey took, derived from the timestamps the store already holds. It is a
// scrape-time collector rather than a set of write-time hooks, and the
// reasoning is in NewStageDeltaCollector's doc comment.

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/attention-controller/pkg"
)

// stageDeltaFamily is the frozen metric name. Namespace and Subsystem stay
// empty for the reason metrics.go records on attention_board_renders_total:
// prometheus builds the exposed name from all three, so a namespace here would
// expose the family under a name nothing greps for.
const stageDeltaFamily = "attention_stage_delta_seconds"

// ⚠️ The recompute counter is a monotonic Counter, never a Gauge or a
// timestamp: the regression check reads whether it ADVANCED inside a sampling
// window, and a counter's increase is the one signal a reset cannot fake. It is
// incremented inside compute() only, so a scrape served from the 300 s cache
// cannot satisfy it — which is exactly what makes it evidence that a window
// straddled a recompute rather than merely missed one. Its name is spelled
// literally, as every other counter in this package is, so the frozen exposed
// name is greppable at the definition.

// stageDeltaRefreshInterval bounds how often the population is read.
//
// It is 300s because the local metrics pusher
// (com.bborbe.attention-metrics-push) scrapes :18080 on StartInterval 300: a
// finer interval buys no fresher reading at the store, and a full scan of the
// history is not free — the store's own comments record that the unbounded
// History form decodes every row.
const stageDeltaRefreshInterval = 300 * time.Second

// stageDeltaBuckets are the histogram's upper bounds in seconds.
//
// Chosen in the same spirit as attention_watcher_cycle_seconds — edges around
// what the measured thing actually costs — but wider, because a forwarding lag
// and a delivery wait span minutes to hours where a watcher cycle spans a
// fraction of a second to a few minutes. prometheus.DefBuckets would top out at
// 10s, which would put every leg of this pipeline in the +Inf bucket and make
// histogram_quantile return the largest bound for all of them.
var stageDeltaBuckets = []float64{
	0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200, 21600,
}

//counterfeiter:generate -o ../../mocks/stage-delta-source.go --fake-name StageDeltaSource . StageDeltaSource

// StageDeltaSource is the narrow read surface the collector needs.
//
// It is deliberately not pkg.AttentionStore: the collector only reads, and
// taking the whole interface would let a future edit reach a write method
// without anything objecting. pkg.AttentionStore satisfies it.
//
// ⚠️ It is the RECORD form, not History/DeliveryAttempts. This collector
// aggregates the population and retains nothing per item, so it must not
// materialise either the item slice or the attempt map: over the ~40,000 rows
// this store carries, those two live sets are what turned one scrape into a 20 s
// GC storm (profile 2026-11-28: compute 5.93 s of application CPU, the rest
// scanning the heap). The records are written on the transition that completes
// each leg, so the walk decodes a ~30-byte value rather than a whole item — the
// 1.12 s of JSON decode the profile measured is gone.
type StageDeltaSource interface {
	// StageDeltaObservationsEach walks every completed leg of every card's
	// journey, handing the pair id and its seconds to visit.
	//
	// ⚠️ There is deliberately NO history or attempt read here. Keeping either
	// would let a future edit re-introduce the per-row decode this redesign
	// exists to remove, and nothing in the collector needs one: the four pairs
	// are all derivable from the records alone.
	StageDeltaObservationsEach(
		ctx context.Context,
		visit func(pairID uint8, seconds float64) error,
	) error
}

// stageDeltaPair is one legal delta: the two stage names it spans, and the id
// the store writes for it.
//
// The four pairs are stated once, here, and both Describe and Collect derive
// from them — so a fifth cannot be added by editing one and forgetting the
// other. See docs/attention-item-timeline.md § The delta vocabulary: there are
// exactly four, and any document naming a different set is wrong.
//
// ⚠️ The id is the STORE's, not this package's: `pkg.StageDeltaAskedToCreated`
// and its three siblings are the constants the write path uses, and this table
// is in their order. The test asserts the two agree — a mismatch would fold one
// leg's seconds into another's histogram, silently.
type stageDeltaPair struct {
	id   uint8
	from string
	to   string
}

var stageDeltaPairs = []stageDeltaPair{
	{id: pkg.StageDeltaAskedToCreated, from: "asked", to: "created"},
	{id: pkg.StageDeltaCreatedToDisplayed, from: "created", to: "displayed"},
	{id: pkg.StageDeltaDisplayedToAnswered, from: "displayed", to: "answered"},
	{id: pkg.StageDeltaAnsweredToDelivered, from: "answered", to: "delivered"},
}

// stageDeltaHistogram is one pair's computed reading for a population.
type stageDeltaHistogram struct {
	count      uint64
	sum        float64
	cumulative map[float64]uint64
}

// NewStageDeltaCollector builds the collector and registers it on the given
// registry.
//
// It is a scrape-time collector, and the choice is deliberate:
//
//   - one read path instead of four write-path hooks, each of which would need
//     its own metrics dependency and would re-observe on a re-attempt (which
//     overwrites rather than appends);
//   - the pre-existing backlog supplies observations immediately, so nothing
//     has to be driven through the pipeline before the family reads non-zero;
//   - the missing-stage rule is one per-item predicate rather than four
//     independent ones;
//   - it reads the resulting displayed_at value rather than instrumenting the
//     seen endpoint's write path, so it cannot inflate displayed→answered.
//
// The observation set is recomputed and emitted as constant histograms, never
// accumulated with Observe: a scrape-time collector that called Observe would
// report a count that grows with the process's uptime rather than with the
// population.
//
// It panics on a duplicate registration for the same reason NewMetrics does:
// registration is a startup invariant, and two packages claiming one series is a
// programming error rather than a condition to recover from.
func NewStageDeltaCollector(
	ctx context.Context,
	registry prometheus.Registerer,
	source StageDeltaSource,
	now libtime.CurrentDateTimeGetter,
) prometheus.Collector {
	recomputes := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "attention_stage_delta_recomputes_total",
		Help: "Total number of times the stage-delta population has been recomputed. " +
			"Incremented only by an actual recompute, never by a cache hit.",
	})
	// ⚠️ Pre-initialized so the series exists before the first recompute. A
	// counter that only appears after 300 s leaves a window that starts on a
	// fresh process with nothing to compare, which reads as "did not advance".
	recomputes.Add(0)
	collector := &stageDeltaCollector{
		desc: prometheus.NewDesc(
			stageDeltaFamily,
			"Seconds between two consecutive stages of an attention card's journey, "+
				"over the four deltas named in docs/attention-item-timeline.md.",
			[]string{"from", "to"},
			nil,
		),
		ctx:        ctx,
		source:     source,
		now:        now,
		recomputes: recomputes,
	}
	registry.MustRegister(collector, recomputes)
	return collector
}

type stageDeltaCollector struct {
	desc       *prometheus.Desc
	ctx        context.Context
	source     StageDeltaSource
	now        libtime.CurrentDateTimeGetter
	recomputes prometheus.Counter

	// mu guards the cached reading AND is held across the population read, so
	// two scrapes arriving together share one read instead of starting one
	// each.
	mu          sync.Mutex
	snapshot    []stageDeltaHistogram
	refreshedAt libtime.DateTime
	haveReading bool
}

// Describe sends the single descriptor every observation shares.
func (c *stageDeltaCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

// Collect emits one constant histogram per legal pair.
//
// ⚠️ All four are emitted every time, including a pair with no observations
// (count 0, sum 0). A zero-count series is a true statement — no card has that
// leg — and it keeps the exposed label set at exactly four regardless of the
// population, which is what the dashboard's queries depend on.
//
// ⚠️ The one exception: while the store's one-time backfill has not finished,
// Collect emits NOTHING. A partial population would read as a real histogram,
// and zeroes would claim "no card has any delta"; an absent series says "not
// measured yet", which is the truth.
func (c *stageDeltaCollector) Collect(ch chan<- prometheus.Metric) {
	reading, ok := c.reading()
	if !ok {
		return
	}
	for i, pair := range stageDeltaPairs {
		histogram := reading[i]
		ch <- prometheus.MustNewConstHistogram(
			c.desc,
			histogram.count,
			histogram.sum,
			histogram.cumulative,
			pair.from,
			pair.to,
		)
	}
}

// reading returns the last completed snapshot without computing.
//
// The population is refreshed by Run on its own timer, never inside a
// scrape: folding ~250k records costs 7 s cold and 3.5 s partly warm, and doing
// it here held c.mu while every other client blocked on the mutex — a serial
// sampler read that as a fast endpoint while a concurrent one stalled.
//
// It reports ok=false only while no refresh has completed yet, so Collect emits
// no series rather than a zeroed one.
func (c *stageDeltaCollector) reading() ([]stageDeltaHistogram, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.haveReading {
		return nil, false
	}
	return c.snapshot, true
}

// Refresh folds the population once, off the scrape path.
func (c *stageDeltaCollector) Refresh() {
	c.refresh()
}

// The collector's background loop. main starts it — the one place a goroutine
// is permitted (go-concurrency/no-raw-go-func) — so the assertion here is what
// keeps the two in step.
var _ interface{ Run() } = (*stageDeltaCollector)(nil)

// Run folds the population once and then on the refresh interval until the
// collector's context is cancelled. It is started from main; the collector
// never starts its own goroutine. A failed fold is logged and the previous
// reading kept, so the loop has no error to return.
func (c *stageDeltaCollector) Run() {
	select {
	case <-c.ctx.Done():
		return
	default:
	}
	c.refresh()
	ticker := time.NewTicker(stageDeltaRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.refresh()
		}
	}
}

// refresh recomputes the snapshot and swaps it in.
//
// A failed read keeps the last good snapshot rather than emitting a zeroed
// histogram: zeroes read as "no card has any delta", a very different claim
// from "this refresh could not measure". While the store's backfill has not
// finished the refresh does nothing, so Collect keeps emitting nothing.
func (c *stageDeltaCollector) refresh() {
	snapshot, err := c.compute()
	if errors.Is(err, pkg.ErrStageDeltaObservationsNotBuilt) {
		glog.V(3).Infof("stage delta not built yet, emitting no series")
		return
	}
	if err != nil {
		glog.Warningf("stage delta refresh failed, serving the previous reading: %v", err)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshot = snapshot
	c.refreshedAt = c.now.Now()
	c.haveReading = true
	glog.V(3).Infof("stage delta refreshed at %s", c.refreshedAt)
}

// compute walks the population once and folds every item into the four pairs.
//
// ⚠️ It walks, it does not materialise. The previous form read the whole
// population into a slice and every delivery attempt into a map, then folded
// them; over the ~40,000 rows this store carries that live set is what turned
// one scrape into a 20 s GC storm (profile 2026-11-28: compute 5.93 s of
// application CPU, the rest scanning the heap). Two folding walks replace it:
//
//  1. the record set, folded one record at a time — a ~30-byte value per
//     completed leg, never an item.
//
// The four pairs, the bucket edges and the +Inf rule are unchanged, so the
// histograms are the ones the old walks produced; what is gone is the per-row
// item decode.
func (c *stageDeltaCollector) compute() ([]stageDeltaHistogram, error) {
	// Per-bucket counts first, accumulated to cumulative below, which is what
	// MustNewConstHistogram expects. totals is tracked separately and is NOT
	// derived from the buckets: an observation above the last bound belongs in
	// the implicit +Inf bucket, which has no entry in the map, so deriving the
	// sample count from the finite buckets would drop it from _count while
	// keeping it in _sum. Delivery waits longer than six hours are reachable,
	// so that divergence is not hypothetical.
	counts := make([][]uint64, len(stageDeltaPairs))
	sums := make([]float64, len(stageDeltaPairs))
	totals := make([]uint64, len(stageDeltaPairs))
	for i := range counts {
		counts[i] = make([]uint64, len(stageDeltaBuckets))
	}

	// ⚠️ A record whose pair id this build does not know is SKIPPED, not folded
	// into pair 0: a record written by a newer build must not corrupt an older
	// one's histogram, and indexing the slices with it would panic.
	err := c.source.StageDeltaObservationsEach(
		c.ctx,
		func(pairID uint8, seconds float64) error {
			index := int(pairID)
			if index >= len(stageDeltaPairs) {
				return nil
			}
			sums[index] += seconds
			totals[index]++
			// sort.SearchFloat64s returns the first index whose bound is >= the
			// value, which is the bucket Histogram.Observe would increment. A
			// value above every bound returns len(buckets) and increments no
			// finite bucket — exactly as Observe leaves it in +Inf alone — so it
			// is counted by totals and not by counts.
			if bucket := sort.SearchFloat64s(stageDeltaBuckets, seconds); bucket < len(
				stageDeltaBuckets,
			) {
				counts[index][bucket]++
			}
			return nil
		},
	)
	if err != nil {
		return nil, err
	}

	// ⚠️ Incremented only after the walk succeeded. A recompute that failed
	// halfway serves the previous snapshot, and counting it would let a broken
	// window satisfy the regression check that reads this counter.
	c.recomputes.Inc()
	return foldToHistograms(counts, sums, totals), nil
}

// foldToHistograms accumulates per-bucket counts into the cumulative form and
// carries the sample count and sum.
//
// ⚠️ count comes from totals, never from the cumulative buckets. The buckets
// describe the finite bounds only, so a population with an observation above
// the top bound has a count larger than its last cumulative bucket — which is
// what +Inf is for.
func foldToHistograms(counts [][]uint64, sums []float64, totals []uint64) []stageDeltaHistogram {
	histograms := make([]stageDeltaHistogram, len(counts))
	for i := range counts {
		cumulative := make(map[float64]uint64, len(stageDeltaBuckets))
		var running uint64
		for j, bound := range stageDeltaBuckets {
			running += counts[i][j]
			cumulative[bound] = running
		}
		histograms[i] = stageDeltaHistogram{
			count:      totals[i],
			sum:        sums[i],
			cumulative: cumulative,
		}
	}
	return histograms
}
