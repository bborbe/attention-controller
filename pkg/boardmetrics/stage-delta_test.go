// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package boardmetrics_test

import (
	"context"
	"errors"
	"sort"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/boardmetrics"
)

// stageDeltaFamilyFor gathers the registry and returns the family, failing the
// spec when it is absent. Every call is one scrape, which is why the specs use
// it as the scrape trigger rather than gathering separately.
func stageDeltaFamilyFor(registry *prometheus.Registry) *dto.MetricFamily {
	families, err := registry.Gather()
	Expect(err).Should(BeNil())
	for _, family := range families {
		if family.GetName() == "attention_stage_delta_seconds" {
			return family
		}
	}
	return nil
}

// recomputeCount returns the value of attention_stage_delta_recomputes_total,
// scraping once. It fails the spec when the counter is not exposed.
func recomputeCount(registry *prometheus.Registry) float64 {
	families, err := registry.Gather()
	Expect(err).Should(BeNil())
	for _, family := range families {
		if family.GetName() == "attention_stage_delta_recomputes_total" {
			Expect(family.GetMetric()).To(HaveLen(1))
			return family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	Fail("attention_stage_delta_recomputes_total is not exposed")
	return 0
}

// stageDeltaFor returns the single histogram carrying the given label pair,
// scraping once.
func stageDeltaFor(registry *prometheus.Registry, from, to string) *dto.Histogram {
	family := stageDeltaFamilyFor(registry)
	Expect(family).ShouldNot(BeNil())
	for _, metric := range family.GetMetric() {
		labels := map[string]string{}
		for _, label := range metric.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		if labels["from"] == from && labels["to"] == to {
			return metric.GetHistogram()
		}
	}
	return nil
}

// stageDeltaPairsOf returns every observed from→to pair, sorted.
func stageDeltaPairsOf(registry *prometheus.Registry) []string {
	family := stageDeltaFamilyFor(registry)
	Expect(family).ShouldNot(BeNil())
	pairs := make([]string, 0, len(family.GetMetric()))
	for _, metric := range family.GetMetric() {
		labels := map[string]string{}
		for _, label := range metric.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		pairs = append(pairs, labels["from"]+"→"+labels["to"])
	}
	sort.Strings(pairs)
	return pairs
}

// finiteBounds returns a histogram's upper bounds, excluding +Inf.
func finiteBounds(histogram *dto.Histogram) []float64 {
	bounds := make([]float64, 0, len(histogram.GetBucket()))
	for _, bucket := range histogram.GetBucket() {
		bounds = append(bounds, bucket.GetUpperBound())
	}
	sort.Float64s(bounds)
	return bounds
}

// stubObservations makes the source serve the given records, in order. It is
// the mock form of the read the collector actually makes.
func stubObservations(
	source *mocks.StageDeltaSource,
	observations []pkg.StageDeltaObservation,
	walkErr error,
) {
	source.StageDeltaObservationsEachCalls(
		func(_ context.Context, visit func(uint8, float64) error) error {
			if walkErr != nil {
				return walkErr
			}
			for _, observation := range observations {
				if err := visit(observation.PairID, observation.Seconds); err != nil {
					return err
				}
			}
			return nil
		},
	)
}

// observe is a shorthand for one record.
func observe(pairID uint8, seconds float64) pkg.StageDeltaObservation {
	return pkg.StageDeltaObservation{PairID: pairID, Seconds: seconds}
}

// refresher is the collector's manual-fold seam. It stays unexported in the
// test on purpose: the package keeps one exported interface, so it does not
// need a second counterfeiter mock.
type refresher interface {
	Refresh()
}

var _ = Describe("StageDeltaCollector", func() {
	var (
		registry  *prometheus.Registry
		source    *mocks.StageDeltaSource
		clock     stdtime.Time
		collector prometheus.Collector
	)

	BeforeEach(func() {
		registry = prometheus.NewRegistry()
		source = &mocks.StageDeltaSource{}
		stubObservations(source, nil, nil)
		clock = stdtime.Date(2026, 11, 13, 10, 0, 0, 0, stdtime.UTC)
	})

	// register builds the collector once per spec. Registration panics on a
	// duplicate, so every scrape below goes through registry.Gather rather than
	// a second construction.
	//
	// ⚠️ The context is already cancelled: the background loop exits before its
	// first fold, so each spec drives the fold itself and nothing races it. The
	// loop's own behaviour is pinned by the two specs at the bottom.
	register := func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		collector = boardmetrics.NewStageDeltaCollector(
			ctx,
			registry,
			source,
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
				return libtime.DateTime(clock)
			}),
		)
	}

	// refreshNow drives one fold synchronously — the same one the background
	// loop runs. A scrape never computes, so a spec that wants a population
	// asks for it here.
	refreshNow := func() {
		r, ok := collector.(refresher)
		Expect(ok).To(BeTrue(), "the collector must expose Refresh")
		r.Refresh()
	}

	Context("the exposed label set", func() {
		It("carries exactly from and to, and exactly the four contract pairs", func() {
			register()
			refreshNow()

			Expect(stageDeltaPairsOf(registry)).To(Equal([]string{
				"answered→delivered",
				"asked→created",
				"created→displayed",
				"displayed→answered",
			}))
			for _, metric := range stageDeltaFamilyFor(registry).GetMetric() {
				names := make([]string, 0, len(metric.GetLabel()))
				for _, label := range metric.GetLabel() {
					names = append(names, label.GetName())
				}
				sort.Strings(names)
				Expect(names).To(Equal([]string{"from", "to"}))
			}
		})

		It("exposes all four pairs over an empty population", func() {
			register()
			refreshNow()

			Expect(stageDeltaPairsOf(registry)).To(Equal([]string{
				"answered→delivered",
				"asked→created",
				"created→displayed",
				"displayed→answered",
			}))
			for _, metric := range stageDeltaFamilyFor(registry).GetMetric() {
				Expect(metric.GetHistogram().GetSampleCount()).To(BeNumerically("==", 0))
			}
		})
	})

	It("uses the frozen bucket edges, not prometheus.DefBuckets", func() {
		register()
		refreshNow()

		histogram := stageDeltaFor(registry, "asked", "created")
		Expect(histogram).ShouldNot(BeNil())
		Expect(finiteBounds(histogram)).To(Equal([]float64{
			0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200, 21600,
		}))
	})

	// ⚠️ The store writes one record per COMPLETED leg, so the collector's only
	// job is to fold each record into the histogram its pair id names. A record
	// landing in the wrong series is the failure this pins.
	// ⚠️ While the store's one-time backfill has not finished, the collector
	// emits no series at all — not zeroes, not a partial histogram — and caches
	// nothing, so the next fold after the marker is set reports the full set.
	It("emits nothing until the store is built, then the full histogram", func() {
		stubObservations(source, nil, pkg.ErrStageDeltaObservationsNotBuilt)
		register()
		refreshNow()

		families, err := registry.Gather()
		Expect(err).To(BeNil())
		for _, family := range families {
			Expect(family.GetName()).NotTo(Equal("attention_stage_delta_seconds"))
		}
		Expect(recomputeCount(registry)).To(BeNumerically("==", 0))

		stubObservations(source, []pkg.StageDeltaObservation{
			observe(pkg.StageDeltaAskedToCreated, 5),
			observe(pkg.StageDeltaCreatedToDisplayed, 2),
			observe(pkg.StageDeltaDisplayedToAnswered, 9),
			observe(pkg.StageDeltaAnsweredToDelivered, 60),
		}, nil)
		refreshNow()

		Expect(stageDeltaPairsOf(registry)).To(HaveLen(4))
		for _, pair := range [][2]string{
			{"asked", "created"},
			{"created", "displayed"},
			{"displayed", "answered"},
			{"answered", "delivered"},
		} {
			Expect(stageDeltaFor(registry, pair[0], pair[1]).GetSampleCount()).
				To(BeNumerically(">=", 1))
		}
	})

	It("folds each record into the histogram its pair id names", func() {
		stubObservations(source, []pkg.StageDeltaObservation{
			observe(pkg.StageDeltaAskedToCreated, 5),
			observe(pkg.StageDeltaCreatedToDisplayed, 2),
			observe(pkg.StageDeltaCreatedToDisplayed, 3),
			observe(pkg.StageDeltaDisplayedToAnswered, 9),
			observe(pkg.StageDeltaAnsweredToDelivered, 60),
		}, nil)

		register()
		refreshNow()

		Expect(
			stageDeltaFor(registry, "asked", "created").GetSampleCount(),
		).To(BeNumerically("==", 1))
		Expect(
			stageDeltaFor(registry, "created", "displayed").GetSampleCount(),
		).To(BeNumerically("==", 2))
		Expect(
			stageDeltaFor(registry, "displayed", "answered").GetSampleCount(),
		).To(BeNumerically("==", 1))
		Expect(
			stageDeltaFor(registry, "answered", "delivered").GetSampleCount(),
		).To(BeNumerically("==", 1))
		Expect(
			stageDeltaFor(registry, "created", "displayed").GetSampleSum(),
		).To(BeNumerically("==", 5))
	})

	// ⚠️ A record written by a newer build carries a pair id this build does not
	// know. It must be skipped, never folded into pair 0 and never panic.
	It("skips a record whose pair id it does not know", func() {
		stubObservations(source, []pkg.StageDeltaObservation{
			observe(99, 7),
			observe(pkg.StageDeltaAskedToCreated, 4),
		}, nil)

		register()
		refreshNow()

		Expect(
			stageDeltaFor(registry, "asked", "created").GetSampleCount(),
		).To(BeNumerically("==", 1))
		Expect(
			stageDeltaFor(registry, "asked", "created").GetSampleSum(),
		).To(BeNumerically("==", 4))
	})

	It("observes a negative delta unclamped", func() {
		stubObservations(source, []pkg.StageDeltaObservation{
			observe(pkg.StageDeltaAskedToCreated, -30),
		}, nil)

		register()
		refreshNow()

		histogram := stageDeltaFor(registry, "asked", "created")
		Expect(histogram.GetSampleCount()).To(BeNumerically("==", 1))
		Expect(histogram.GetSampleSum()).To(BeNumerically("<", 0))
	})

	// ⚠️ An observation above the last finite bound belongs in +Inf alone. It
	// must still reach the sample count: a count derived from the finite buckets
	// would drop it while keeping it in the sum, and _sum/_count would then
	// describe two different populations.
	It(
		"counts an observation above the top bucket, and keeps it out of the finite buckets",
		func() {
			stubObservations(source, []pkg.StageDeltaObservation{
				observe(pkg.StageDeltaCreatedToDisplayed, (7 * stdtime.Hour).Seconds()),
			}, nil)

			register()
			refreshNow()

			histogram := stageDeltaFor(registry, "created", "displayed")
			Expect(histogram.GetSampleCount()).To(BeNumerically("==", 1))
			Expect(histogram.GetSampleSum()).To(BeNumerically("==", (7 * stdtime.Hour).Seconds()))
			for _, bucket := range histogram.GetBucket() {
				if bucket.GetUpperBound() <= 21600 {
					Expect(bucket.GetCumulativeCount()).To(BeNumerically("==", 0))
				}
			}
		},
	)

	It("reports a snapshot of the population, not an accumulation", func() {
		stubObservations(source, []pkg.StageDeltaObservation{
			observe(pkg.StageDeltaCreatedToDisplayed, 2),
		}, nil)
		register()
		refreshNow()

		Expect(
			stageDeltaFor(registry, "created", "displayed").GetSampleCount(),
		).To(BeNumerically("==", 1))
		// Same population, a second fold: the snapshot replaces, it does not add.
		refreshNow()
		Expect(
			stageDeltaFor(registry, "created", "displayed").GetSampleCount(),
		).To(BeNumerically("==", 1))

		// One more record: the next fold reports two, not three.
		stubObservations(source, []pkg.StageDeltaObservation{
			observe(pkg.StageDeltaCreatedToDisplayed, 2),
			observe(pkg.StageDeltaCreatedToDisplayed, 3),
		}, nil)
		refreshNow()
		Expect(
			stageDeltaFor(registry, "created", "displayed").GetSampleCount(),
		).To(BeNumerically("==", 2))
	})

	// ⚠️ The whole point of the background fold: a scrape reads no population.
	// This is the regression the change exists for — the fold used to run inside
	// Collect under c.mu, so the first scrape after the 300 s tick paid 7 s cold
	// while every other client blocked.
	It("never reads the population on a scrape", func() {
		register()
		refreshNow()
		before := source.StageDeltaObservationsEachCallCount()

		stageDeltaPairsOf(registry)
		stageDeltaPairsOf(registry)
		stageDeltaPairsOf(registry)

		Expect(source.StageDeltaObservationsEachCallCount()).To(Equal(before))
	})

	// ⚠️ The Addendum's (d) test: a deliberately slow source, a scrape while the
	// fold is in flight, and a scrape that returns immediately with the previous
	// reading (or none). A scrape that waits on the fold is the defect.
	It("does not make a scrape wait on an in-flight fold", func() {
		block := make(chan struct{})
		entered := make(chan struct{}, 1)
		source.StageDeltaObservationsEachCalls(func(
			_ context.Context,
			_ func(uint8, float64) error,
		) error {
			entered <- struct{}{}
			<-block
			return nil
		})
		register()

		folded := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			refreshNow()
			close(folded)
		}()
		<-entered

		scraped := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			_, err := registry.Gather()
			Expect(err).To(BeNil())
			close(scraped)
		}()
		Eventually(scraped, "100ms").Should(BeClosed())

		close(block)
		Eventually(folded, "1s").Should(BeClosed())
	})

	// ⚠️ The counter is the observable the regression check reads to prove a
	// sampling window straddled a recompute. A scrape must not advance it, or a
	// window that never recomputed would read as evidence it did.
	It("counts a recompute, and never a scrape", func() {
		register()
		refreshNow()
		Expect(recomputeCount(registry)).To(BeNumerically("==", 1))

		stageDeltaPairsOf(registry)
		stageDeltaPairsOf(registry)
		Expect(recomputeCount(registry)).To(BeNumerically("==", 1))

		refreshNow()
		Expect(recomputeCount(registry)).To(BeNumerically("==", 2))
	})

	It("does not advance the counter when the population read fails", func() {
		register()
		refreshNow()
		Expect(recomputeCount(registry)).To(BeNumerically("==", 1))

		stubObservations(source, nil, errors.New("store unavailable"))
		refreshNow()
		Expect(recomputeCount(registry)).To(BeNumerically("==", 1))
	})

	// The loop itself: Run folds once at startup and returns when the context
	// is cancelled.
	It("folds once at startup and stops when its context is cancelled", func() {
		liveCtx, cancel := context.WithCancel(context.Background())
		collector = boardmetrics.NewStageDeltaCollector(
			liveCtx,
			registry,
			source,
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
				return libtime.DateTime(clock)
			}),
		)

		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			runner, ok := collector.(interface{ Run() })
			Expect(ok).To(BeTrue(), "the collector must expose Run")
			runner.Run()
			close(done)
		}()

		Eventually(func() int {
			family := stageDeltaFamilyFor(registry)
			if family == nil {
				return 0
			}
			return len(family.GetMetric())
		}, "2s", "10ms").Should(Equal(4))

		cancel()
		Eventually(done, "1s").Should(BeClosed())
	})
})
