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
// ⚠️ It is the FOLDING form of both reads, not History/DeliveryAttempts. This
// collector aggregates the population and retains nothing per item, so it must
// not materialise either the item slice or the attempt map: over the ~40,000
// rows this store carries, those two live sets are what turned one scrape into a
// 20 s GC storm (profile 2026-11-28: compute 5.93 s of application CPU, the rest
// scanning the heap). The folding reads walk the same population, in the same
// order, with the same exclusions, so the histogram they produce is the
// histogram the materialising reads produced.
type StageDeltaSource interface {
	// HistoryEach walks the population History(0, 0) returns, newest first, and
	// hands each item to visit as it is decoded. It is used rather than
	// Read/ReadBoard because those remove dead items as a side effect, and a
	// metrics scrape must not mutate what it measures.
	HistoryEach(ctx context.Context, visit func(pkg.Item) error) error

	// DeliveryAttemptsEach walks every recorded delivery attempt in one read
	// transaction and hands each to visit.
	DeliveryAttemptsEach(
		ctx context.Context,
		visit func(pkg.ItemID, pkg.DeliveryAttempt) error,
	) error
}

// stageDeltaPair is one legal delta: the two stage names it spans, and how to
// extract its value from an item.
//
// The four pairs are stated once, here, and both Describe and Collect derive
// from them — so a fifth cannot be added by editing one and forgetting the
// other. See docs/attention-item-timeline.md § The delta vocabulary: there are
// exactly four, and any document naming a different set is wrong.
type stageDeltaPair struct {
	from string
	to   string
	// seconds returns the delta's value in seconds and whether the item
	// carries both of the pair's stages. An absent stage yields ok=false, and
	// the item contributes no observation to this pair — never a zero, and
	// never a substitute field.
	//
	// delivery is the item's settled delivery; hasDelivery is false when the
	// item has no delivered attempt, in which case delivery is the zero value.
	// Only the answered→delivered pair reads either; the other three ignore
	// both. Passing the value plus its presence, rather than a pointer, keeps
	// the fold free of one allocation per delivered item.
	seconds func(
		item pkg.Item,
		delivery stageDeltaDelivery,
		hasDelivery bool,
	) (float64, bool)
}

// stageDeltaDelivery is the only part of a delivery attempt this collector
// retains: the instant the delivery settled.
//
// ⚠️ It is a struct rather than the attempt itself so the fold can drop the
// attempt map. A full pkg.DeliveryAttempt per delivered card is what the
// materialising read held; the settlement time is the one field the
// answered→delivered delta needs, and the outcome test happens at the walk,
// where the whole attempt is already in hand.
type stageDeltaDelivery struct {
	settledAt libtime.DateTime
}

var stageDeltaPairs = []stageDeltaPair{
	{
		from: "asked",
		to:   "created",
		seconds: func(item pkg.Item, _ stageDeltaDelivery, _ bool) (float64, bool) {
			return secondsBetween(item.AskedAt, &item.CreatedAt)
		},
	},
	{
		from: "created",
		to:   "displayed",
		seconds: func(item pkg.Item, _ stageDeltaDelivery, _ bool) (float64, bool) {
			return secondsBetween(&item.CreatedAt, item.DisplayedAt)
		},
	},
	{
		from: "displayed",
		to:   "answered",
		seconds: func(item pkg.Item, _ stageDeltaDelivery, _ bool) (float64, bool) {
			return secondsBetween(item.DisplayedAt, item.AnsweredAt)
		},
	},
	{
		from: "answered",
		to:   "delivered",
		seconds: func(item pkg.Item, delivery stageDeltaDelivery, hasDelivery bool) (float64, bool) {
			// ⚠️ Only a delivered attempt is the delivery. A failed or held
			// attempt carries an AttemptedAt of its own, but the contract says
			// the release IS the delivery — counting either would report a
			// delivery time for an answer that never arrived, which is 245 of
			// the 736 answered cards measured on 2026-11-11. The outcome test
			// happens at the attempt walk, so an item with no delivered attempt
			// arrives here with hasDelivery false.
			if !hasDelivery {
				return 0, false
			}
			// ⚠️ The settlement's own time, not the last write's: a redundant
			// carrier can overwrite AttemptedAt after the delivery, and the
			// answered->delivered latency is the delivery's, not its echo's.
			return secondsBetween(item.AnsweredAt, &delivery.settledAt)
		},
	},
}

// secondsBetween returns the signed seconds from one stage to the next, and
// whether both stages carry a timestamp.
//
// ⚠️ Signed and unfloored. A producer whose clock runs ahead of the store's
// makes a delta negative, and the honest reading of skew is the signed value:
// clamping asserts the leg took no time, which is the opposite of what a
// negative says. Not flooring keeps the sub-second resolution a percentile
// needs, where the card's text renderer deliberately floors to whole seconds.
func secondsBetween(from, to *libtime.DateTime) (float64, bool) {
	if from == nil || to == nil {
		return 0, false
	}
	return to.Sub(*from).Duration().Seconds(), true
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
func (c *stageDeltaCollector) Collect(ch chan<- prometheus.Metric) {
	reading := c.reading()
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

// reading returns the current snapshot, recomputing it when the refresh
// interval has elapsed.
//
// A failed read keeps the last good snapshot rather than emitting a zeroed
// histogram: zeroes read as "no card has any delta", which is a very different
// claim from "this scrape could not measure".
func (c *stageDeltaCollector) reading() []stageDeltaHistogram {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.haveReading &&
		c.now.Now().Time().Sub(c.refreshedAt.Time()) < stageDeltaRefreshInterval {
		return c.snapshot
	}

	snapshot, err := c.compute()
	if err != nil {
		glog.Warningf("stage delta refresh failed, serving the previous reading: %v", err)
		if c.haveReading {
			return c.snapshot
		}
		return emptyStageDeltaHistograms()
	}

	c.snapshot = snapshot
	c.refreshedAt = c.now.Now()
	c.haveReading = true
	return snapshot
}

// compute walks the population once and folds every item into the four pairs.
//
// ⚠️ It walks, it does not materialise. The previous form read the whole
// population into a slice and every delivery attempt into a map, then folded
// them; over the ~40,000 rows this store carries that live set is what turned
// one scrape into a 20 s GC storm (profile 2026-11-28: compute 5.93 s of
// application CPU, the rest scanning the heap). Two folding walks replace it:
//
//  1. the attempts, retaining only the settlement time of a DELIVERED attempt,
//     keyed by item id — the one field the answered→delivered pair needs;
//  2. the history population, folded pair by pair as each item is decoded.
//
// The population, the order and the exclusions are the ones the materialising
// reads used, so the histograms are unchanged; what is gone is the live set.
func (c *stageDeltaCollector) compute() ([]stageDeltaHistogram, error) {
	deliveries, err := c.deliveries()
	if err != nil {
		return nil, err
	}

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

	// ⚠️ No ctx check in this callback: the walk that drives it checks
	// ctx.Done() before every row (walkHistoryPage), so a cancelled process
	// stops at the next item without a second check per item here. The loops
	// inside the callback are bounded by len(stageDeltaPairs).
	err = c.source.HistoryEach(c.ctx, func(item pkg.Item) error {
		delivery, hasDelivery := deliveries[item.ItemID]
		for i, pair := range stageDeltaPairs {
			seconds, ok := pair.seconds(item, delivery, hasDelivery)
			if !ok {
				continue
			}
			sums[i] += seconds
			totals[i]++
			// sort.SearchFloat64s returns the first index whose bound is >= the
			// value, which is the bucket Histogram.Observe would increment. A
			// value above every bound returns len(buckets) and increments no
			// finite bucket — exactly as Observe leaves it in +Inf alone — so it
			// is counted by totals and not by counts.
			if index := sort.SearchFloat64s(stageDeltaBuckets, seconds); index < len(
				stageDeltaBuckets,
			) {
				counts[i][index]++
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// ⚠️ Incremented only after BOTH walks succeeded. A recompute that failed
	// halfway serves the previous snapshot, and counting it would let a broken
	// window satisfy the regression check that reads this counter.
	c.recomputes.Inc()
	return foldToHistograms(counts, sums, totals), nil
}

// deliveries returns the settlement time of every DELIVERED attempt, keyed by
// item id.
//
// ⚠️ It retains one field per delivered attempt rather than the attempt map the
// materialising read built. The outcome test happens here, where the whole
// attempt is in hand, so the fold only ever sees attempts that are deliveries.
func (c *stageDeltaCollector) deliveries() (map[pkg.ItemID]stageDeltaDelivery, error) {
	deliveries := make(map[pkg.ItemID]stageDeltaDelivery)
	err := c.source.DeliveryAttemptsEach(
		c.ctx,
		func(itemID pkg.ItemID, attempt pkg.DeliveryAttempt) error {
			if attempt.EffectiveOutcome() != pkg.DeliveredOutcome {
				return nil
			}
			deliveries[itemID] = stageDeltaDelivery{settledAt: attempt.EffectiveAttemptedAt()}
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	return deliveries, nil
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

// emptyStageDeltaHistograms is the reading served before the first successful
// refresh and after one that failed with nothing cached: four present pairs,
// each with count 0.
func emptyStageDeltaHistograms() []stageDeltaHistogram {
	counts := make([][]uint64, len(stageDeltaPairs))
	for i := range counts {
		counts[i] = make([]uint64, len(stageDeltaBuckets))
	}
	return foldToHistograms(
		counts,
		make([]float64, len(stageDeltaPairs)),
		make([]uint64, len(stageDeltaPairs)),
	)
}
