// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package boardmetrics provides the Prometheus-backed implementation of the
// board's render metrics port.
package boardmetrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/attention-controller/pkg"
)

// Metrics is the single value NewMetrics returns: the board's render port plus
// the answer refusal counter.
//
// It is a superset of pkg.Metrics rather than a second constructor, because both
// halves must ride the ONE registry the process registers at start-up — a second
// constructor on the same registry would be a second place to forget.
type Metrics interface {
	pkg.Metrics
	pkg.AnswerRefusalCounter
	pkg.LedgerProjectionCounter
	pkg.AnswererObservationCounter
}

// NewMetrics creates the Prometheus-backed Metrics implementation and registers
// its counters on the given registry.
//
// It panics if a collector of the same name is already registered there:
// registration is a startup-time invariant, and a duplicate name means two
// packages claim the same series, which is a programming error rather than a
// condition to recover from.
//
// The process constructs it once on prometheus.DefaultRegisterer — the registry
// promhttp.Handler serves — while a spec constructs it on a private registry,
// so a spec reads its own counters back without touching the process-wide one.
//
// initialLostAnswersTotal seeds attention_lost_answers_total from the durable
// total the store persisted. ⚠️ It exists because the Prometheus counter starts
// at zero on every process: without the seed the metric resets on every restart
// and goal SC3 — zero lost answers per week, read as a counter — could never be
// evidenced. It is variadic so the existing call sites that construct metrics
// for a spec need not pass a value; at most the first is honoured.
func NewMetrics(
	registry prometheus.Registerer,
	initialLostAnswersTotal ...uint64,
) Metrics {
	// ⚠️ Name carries the FULL frozen metric name with Namespace and Subsystem
	// left empty. prometheus.NewCounter builds the exposed name as
	// BuildFQName(Namespace, Subsystem, Name), so a Namespace here would expose
	// the counter under a different fully-qualified name and the deployed grep
	// for the frozen name would silently match nothing.
	renders := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "attention_board_renders_total",
		Help: "Total number of renders performed by the board's shared render path.",
	})
	rowsRendered := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "attention_board_rows_rendered_total",
		Help: "Total number of board rows produced by the board's shared render path.",
	})
	pageRequests := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "attention_board_page_requests_total",
		Help: "Total number of requests for the board page made by a client.",
	})
	// The watcher's cycle duration. A plain Histogram rather than a
	// HistogramVec: the cycle has no dimension worth splitting on, and a label
	// with one value would only add a series to keep in sync.
	//
	// The bucket edges are chosen around what a cycle actually costs — most of
	// a cycle is a vault scan, so the interesting resolution is between a
	// fraction of a second and a few minutes, not in the millisecond range a
	// request-duration histogram would need.
	watcherCycle := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "attention_watcher_cycle_seconds",
		Help: "Duration of one attention-watcher cycle in seconds, reported by the watcher over HTTP.",
		Buckets: []float64{
			0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300,
		},
	})
	// ⚠️ A Counter, never a Gauge, even though the thing it counts is a
	// population. A Gauge named `_total` breaks increase(): the Grafana panel
	// and goal SC3 both read this as a rate, and a Gauge would render a flat
	// line that never fires. It is edge-triggered at the close transition, so
	// it is a true monotonic counter over events, not a snapshot of state.
	lostAnswers := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "attention_lost_answers_total",
		Help: "Total number of answers lost: an item that was answered, then closed, with no delivery attempt ever recorded.",
	})
	// ⚠️ Seed BEFORE registering, so a scrape that races the registration can
	// never observe the counter at zero while the durable total is not. The seed
	// is the durable value read from the store at startup; without it this
	// counter restarts at zero on every process and cannot evidence a week.
	if len(initialLostAnswersTotal) > 0 && initialLostAnswersTotal[0] > 0 {
		lostAnswers.Add(float64(initialLostAnswersTotal[0]))
	}
	// ⚠️ A Counter, never a Gauge, for the same reason lostAnswers is: the
	// observer publishes how many observations it lost, and a reader takes a
	// rate over it. A missing `answerer identity` line is otherwise ambiguous
	// three ways — verified, dropped, or the observer not wired — and this
	// series is what tells the first from the other two.
	observationDropped := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "attention_answerer_observation_dropped_total",
		Help: "Total number of answerer identity observations dropped because the observer's queue was full.",
	})
	// ⚠️ A CounterVec, not a Counter: the three labels are the whole point —
	// "how many answers were refused, on which route, for which reason, with
	// enforcement on" is the reading SC7 asks for, and a single counter could
	// only answer the first. Every label value is a bounded vocabulary owned by
	// this repo (see pkg.AnswerRefusalCounter), so the series count is fixed at
	// start-up rather than grown by traffic.
	answerRefused := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "attention_answer_refused_total",
		Help: "Total number of answers refused because the answerer's identity could not be verified.",
	}, []string{"route", "reason", "mode"})
	// Pre-initialise the known combinations, so a scrape of a process that has
	// refused nothing yet reads 0 rather than "no data" — an absent series and a
	// zero refusal count must not look the same to whoever reads the window.
	for _, route := range answerRefusedRoutes {
		for _, reason := range answerRefusedReasons {
			answerRefused.WithLabelValues(route, reason, answerRefusedModeEnforce).Add(0)
		}
	}
	// The spawn ledger's identity projection. ⚠️ A CounterVec with ONE bounded
	// label, not a bare Counter: the reading SC3 needs is "how many requests did
	// the projection route serve", and naming the projection in the label keeps a
	// future second projection from silently sharing this series. The label domain
	// is a closed set owned here — never a requested field list, never a session id.
	ledgerProjection := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "attention_session_ledger_projection_requests_total",
		Help: "Total requests served by the spawn ledger's identity projection route.",
	}, []string{"projection"})
	// Pre-initialised so a scrape of a process that has served none reads 0 rather
	// than "no data": an absent series and a zero count must not look the same to
	// whoever reads the census window.
	ledgerProjection.WithLabelValues(ledgerProjectionIdentity).Add(0)
	registry.MustRegister(
		renders,
		rowsRendered,
		pageRequests,
		watcherCycle,
		lostAnswers,
		answerRefused,
		ledgerProjection,
		observationDropped,
	)
	// The channel-abort cache counters and the per-pass touched gauge ride the same
	// registry — /metrics and the push job both read it — so production can tell a
	// working cache from one that full-scans every pass. Registered here because this
	// constructor is the one seam that receives the process's registry; main.go sits at
	// revive's 2000-line limit and cannot take another call.
	pkg.RegisterChannelAbortCacheMetrics(registry)
	return &boardMetrics{
		renders:          renders,
		rowsRendered:     rowsRendered,
		pageRequests:     pageRequests,
		watcherCycle:     watcherCycle,
		lostAnswers:      lostAnswers,
		answerRefused:    answerRefused,
		ledgerProjection: ledgerProjection,
		dropped:          observationDropped,
	}
}

// answerRefusedRoutes is the closed set of routes that can refuse an answer.
// A route outside it is a programming error: the counter is the evidence a
// refusal happened, and a refusal the counter cannot name is a silent one.
var answerRefusedRoutes = []string{"answer"}

// answerRefusedReasons is the closed set of verification outcomes that can
// produce a refusal. It mirrors handler.AnswererOutcome's unverified states —
// "verified" never refuses, so it is deliberately absent.
var answerRefusedReasons = []string{"unverified", "unavailable"}

// answerRefusedModeEnforce is the only mode that refuses. Observation is
// counted nowhere: an observe build logs, and a counter for it would read as a
// refusal that never happened.
const answerRefusedModeEnforce = "enforce"

// ledgerProjectionIdentity is the only projection this service serves. It is a
// constant rather than a caller-supplied string so the label cannot grow a series
// from traffic.
const ledgerProjectionIdentity = "identity"

type boardMetrics struct {
	renders          prometheus.Counter
	rowsRendered     prometheus.Counter
	pageRequests     prometheus.Counter
	watcherCycle     prometheus.Histogram
	lostAnswers      prometheus.Counter
	answerRefused    *prometheus.CounterVec
	ledgerProjection *prometheus.CounterVec
	dropped          prometheus.Counter
}

// BoardRendersTotalCounterInc records that the shared renderer completed one
// render of the board.
func (m *boardMetrics) BoardRendersTotalCounterInc() {
	m.renders.Inc()
}

// BoardRowsRenderedTotalCounterAdd records that one render produced the given
// number of rows.
func (m *boardMetrics) BoardRowsRenderedTotalCounterAdd(rows int) {
	// prometheus.Counter.Add takes a float64, so the row count is converted.
	m.rowsRendered.Add(float64(rows))
}

// BoardPageRequestsTotalCounterInc records that one client asked for the board
// page.
func (m *boardMetrics) BoardPageRequestsTotalCounterInc() {
	m.pageRequests.Inc()
}

// WatcherCycleSecondsHistogramObserve records one watcher cycle's duration.
func (m *boardMetrics) WatcherCycleSecondsHistogramObserve(seconds float64) {
	m.watcherCycle.Observe(seconds)
}

// LostAnswersTotalCounterInc records one answered item that was closed without
// any delivery attempt ever being recorded.
func (m *boardMetrics) LostAnswersTotalCounterInc() {
	m.lostAnswers.Inc()
}

// AnswerRefusedTotalCounterInc records one refused answer.
//
// A label value outside the closed vocabularies is recorded as "other" rather
// than minting a series for it: the caller passes only package constants today,
// and this keeps a future caller's typo from becoming an unbounded label.
func (m *boardMetrics) AnswerRefusedTotalCounterInc(route string, reason string, mode string) {
	m.answerRefused.WithLabelValues(
		boundedLabel(route, answerRefusedRoutes),
		boundedLabel(reason, answerRefusedReasons),
		boundedLabel(mode, []string{answerRefusedModeEnforce}),
	).Inc()
}

// AnswererObservationDroppedTotalCounterInc records one answerer-identity
// observation the observer dropped because its queue was full.
func (m *boardMetrics) AnswererObservationDroppedTotalCounterInc() {
	m.dropped.Inc()
}

// boundedLabel returns value when it is one of allowed, and "other" otherwise.
func boundedLabel(value string, allowed []string) string {
	for _, a := range allowed {
		if a == value {
			return value
		}
	}
	return "other"
}

// LedgerProjectionRequestsTotalCounterInc records one request served by the
// spawn ledger's identity projection route.
func (m *boardMetrics) LedgerProjectionRequestsTotalCounterInc() {
	m.ledgerProjection.WithLabelValues(ledgerProjectionIdentity).Inc()
}
