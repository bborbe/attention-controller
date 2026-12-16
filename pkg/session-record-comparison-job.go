// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	// SessionRecordComparisonJobName is the `job=` value on every line the job
	// logs. A probe binds the job's effect to a line by grepping it, so it is a
	// stable identifier rather than a label that happens to read well.
	SessionRecordComparisonJobName = "session-record-comparison"

	// SessionRecordComparisonDefaultInterval is how often the comparison runs.
	//
	// ⚠️ It is the heartbeat's own window (60 s) rather than a rounder number: a
	// pass compares only rows that are LIVE, so a pass spaced wider than the
	// window would miss every row whose freshness lapsed between two passes and
	// the fleet's disagreement rate would be undercounted by exactly the rows
	// that churned.
	SessionRecordComparisonDefaultInterval = 60 * time.Second

	// SessionRecordComparisonPassTimeout bounds one pass. It sits under the
	// interval so a stalled store read costs one cycle instead of pushing the
	// next tick into the first.
	SessionRecordComparisonPassTimeout = 45 * time.Second

	// sessionRecordComparisonProbeTimeout bounds ONE wrapper probe. The wrapper
	// is local, so a probe that needs longer than this is a wrapper that is not
	// answering, and `unreachable` is the honest verdict — never a disagreement.
	sessionRecordComparisonProbeTimeout = 5 * time.Second

	// sessionRecordComparisonLoggedExamples is how many example session ids a
	// class's log line carries. The class table needs a cause, not the whole
	// population: the ledger holds thousands of rows and logging each one would
	// bury the counts the line exists to report.
	sessionRecordComparisonLoggedExamples = 3
)

// SessionRecordComparisonMetrics is the metric surface the comparison writes.
//
// ⚠️ Three methods rather than one: the disagreement counter is cumulative and
// answers "how often did this class fire" (a windowed `increase` is what SC5's
// final-24-hour reading is); the gauge is the current fleet and answers "how
// much of it was compared this pass"; and the sessions counter answers SC3's
// "how many distinct sessions were compared in the window", which neither of
// the other two can: a gauge holds only the last pass, and the disagreement
// counter counts findings, not sessions. Folding them together would tie a
// per-pass reading to a monotonic one.
type SessionRecordComparisonMetrics interface {
	// CountDisagreements adds count to the cumulative total for one class.
	CountDisagreements(class SessionRecordComparisonClass, count int)
	// ReportSessionsCompared sets the current number of distinct sessions
	// compared, split by the record's session type.
	ReportSessionsCompared(headless int, tab int)
	// ObserveSession counts a session the FIRST time this process compares it,
	// so a cumulative counter answers "how many distinct sessions were compared
	// in the window" without a per-session series.
	ObserveSession(sessionType SessionRecordSessionType, sessionID string)
}

// sessionRecordComparisonMetricNames holds the three exposed names.
//
// ⚠️ Name carries the FULL frozen name with Namespace and Subsystem left empty.
// prometheus.NewCounterVec builds the exposed name as
// BuildFQName(Namespace, Subsystem, Name), so a Namespace here would expose the
// series under a different fully-qualified name and the deployed grep would
// silently match nothing.
const (
	sessionRecordDisagreementsTotalName    = "attention_session_record_disagreements_total"
	sessionRecordComparisonSessionsName    = "attention_session_record_comparison_sessions"
	sessionRecordSessionsComparedTotalName = "attention_session_record_sessions_compared_total"
	sessionRecordComparisonSessionsType    = "type"
	sessionRecordComparisonHeadlessType    = "headless"
	sessionRecordComparisonTabType         = "tab"
)

// NewSessionRecordComparisonMetrics creates the Prometheus-backed metrics and
// registers them on the given registry.
//
// ⚠️ Every class is pre-initialised to 0. Without it `increase(...[24h])` on a
// class that never fired returns no data rather than zero, and SC5's "the count
// of unexplained disagreements is 0" would be unevidenced by the very series
// that is supposed to prove it.
func NewSessionRecordComparisonMetrics(
	registry prometheus.Registerer,
) SessionRecordComparisonMetrics {
	disagreements := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: sessionRecordDisagreementsTotalName,
		Help: "Cumulative disagreements between the session record and the stores it duplicates, by class.",
	}, []string{"class"})
	sessions := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: sessionRecordComparisonSessionsName,
		Help: "Distinct sessions compared in the last pass, by the record's session type.",
	}, []string{sessionRecordComparisonSessionsType})
	compared := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: sessionRecordSessionsComparedTotalName,
		Help: "Cumulative distinct sessions compared, counted once each, by the record's session type.",
	}, []string{sessionRecordComparisonSessionsType})

	registry.MustRegister(disagreements, sessions, compared)

	for _, class := range AvailableSessionRecordComparisonClasses {
		disagreements.WithLabelValues(class.String()).Add(0)
	}
	sessions.WithLabelValues(sessionRecordComparisonHeadlessType).Set(0)
	sessions.WithLabelValues(sessionRecordComparisonTabType).Set(0)
	compared.WithLabelValues(sessionRecordComparisonHeadlessType).Add(0)
	compared.WithLabelValues(sessionRecordComparisonTabType).Add(0)

	return &sessionRecordComparisonMetrics{
		disagreements: disagreements,
		sessions:      sessions,
		compared:      compared,
		seen:          make(map[string]struct{}),
	}
}

type sessionRecordComparisonMetrics struct {
	disagreements *prometheus.CounterVec
	sessions      *prometheus.GaugeVec
	compared      *prometheus.CounterVec

	// mutex guards seen, the in-process set of sessions already counted.
	// ⚠️ In-process, so a restart re-counts every session still live. The
	// counter answers "distinct sessions seen in this run"; across a restart the
	// window reading is the sum of runs, which over-counts only the overlap. A
	// per-session series was rejected: it would mint one label value per session
	// forever and turn /metrics into a transcript.
	mutex sync.Mutex
	seen  map[string]struct{}
}

// CountDisagreements adds count to the cumulative total for one class.
func (m *sessionRecordComparisonMetrics) CountDisagreements(
	class SessionRecordComparisonClass,
	count int,
) {
	if count <= 0 {
		return
	}
	m.disagreements.WithLabelValues(class.String()).Add(float64(count))
}

// ReportSessionsCompared sets the current distinct-session counts.
func (m *sessionRecordComparisonMetrics) ReportSessionsCompared(headless int, tab int) {
	m.sessions.WithLabelValues(sessionRecordComparisonHeadlessType).Set(float64(headless))
	m.sessions.WithLabelValues(sessionRecordComparisonTabType).Set(float64(tab))
}

// ObserveSession counts a session the first time this process compares it.
//
// ⚠️ The key is type AND id: the same session id must never be counted under
// both types, and a session that flips type would otherwise vanish from the
// set. The counter increments once per key for the process's lifetime.
func (m *sessionRecordComparisonMetrics) ObserveSession(
	sessionType SessionRecordSessionType,
	sessionID string,
) {
	if sessionID == "" {
		return
	}
	label := ""
	switch sessionType {
	case HeadlessSessionRecordSessionType:
		label = sessionRecordComparisonHeadlessType
	case TabSessionRecordSessionType:
		label = sessionRecordComparisonTabType
	default:
		// An empty or unknown type has no series; counting it would invent a
		// bucket the window's coverage reading does not name.
		return
	}
	key := label + "\x00" + sessionID
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if _, found := m.seen[key]; found {
		return
	}
	m.seen[key] = struct{}{}
	m.compared.WithLabelValues(label).Inc()
}

// NewSessionRecordComparisonJob builds the job that compares the session record
// against the four stores it duplicates, once per interval, for the whole
// lifetime of the process.
//
// ⚠️ The job NEVER repairs a store and never writes a record. Its whole output
// is the two metrics and its log line: a comparison that also corrected what it
// found could not report a disagreement, because it would have deleted the
// evidence before the reading was taken.
func NewSessionRecordComparisonJob(
	records SessionRecordStore,
	heartbeats SessionHeartbeatStore,
	ledger SessionLedgerStore,
	store AttentionStore,
	wrappers ClaudeWrapperClient,
	metrics SessionRecordComparisonMetrics,
	now libtime.CurrentDateTimeGetter,
	window libtime.Duration,
	interval time.Duration,
) run.Func {
	return func(ctx context.Context) error {
		pass := func() {
			passCtx, cancel := context.WithTimeout(ctx, SessionRecordComparisonPassTimeout)
			defer cancel()
			if err := runSessionRecordComparisonPass(
				passCtx, records, heartbeats, ledger, store, wrappers, metrics, now, window,
			); err != nil {
				// Logged, not fatal: a failed pass costs one interval of readings, it
				// loses nothing — the next pass re-reads the same stores — and taking
				// the process down would drop the board over a diagnostic.
				glog.Errorf(
					"job=%s action=pass status=error error=%v",
					SessionRecordComparisonJobName,
					err,
				)
			}
		}

		select {
		case <-ctx.Done():
			return nil
		default:
		}
		pass()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				pass()
			}
		}
	}
}

// runSessionRecordComparisonPass reads every store, compares, and reports.
func runSessionRecordComparisonPass(
	ctx context.Context,
	records SessionRecordStore,
	heartbeats SessionHeartbeatStore,
	ledger SessionLedgerStore,
	store AttentionStore,
	wrappers ClaudeWrapperClient,
	metrics SessionRecordComparisonMetrics,
	now libtime.CurrentDateTimeGetter,
	window libtime.Duration,
) error {
	input, err := readSessionRecordComparisonInput(
		ctx,
		records,
		heartbeats,
		ledger,
		store,
		wrappers,
		now,
		window,
	)
	if err != nil {
		return err
	}
	comparison := CompareSessionRecords(ctx, now.Now(), window, input)

	metrics.ReportSessionsCompared(comparison.HeadlessSessions, comparison.TabSessions)
	for _, sessionID := range comparison.HeadlessSessionIDs {
		metrics.ObserveSession(HeadlessSessionRecordSessionType, sessionID)
	}
	for _, sessionID := range comparison.TabSessionIDs {
		metrics.ObserveSession(TabSessionRecordSessionType, sessionID)
	}
	counts := comparison.Disagreements.CountByClass()
	for _, class := range AvailableSessionRecordComparisonClasses {
		metrics.CountDisagreements(class, counts[class])
	}
	logSessionRecordComparison(comparison, counts)
	return nil
}

// readSessionRecordComparisonInput reads the four listings and probes the
// wrapper for every live headless record.
func readSessionRecordComparisonInput(
	ctx context.Context,
	records SessionRecordStore,
	heartbeats SessionHeartbeatStore,
	ledger SessionLedgerStore,
	store AttentionStore,
	wrappers ClaudeWrapperClient,
	now libtime.CurrentDateTimeGetter,
	window libtime.Duration,
) (SessionRecordComparisonInput, error) {
	recordList, err := records.List(ctx)
	if err != nil {
		return SessionRecordComparisonInput{}, errors.Wrap(ctx, err, "list session records failed")
	}
	heartbeatList, err := heartbeats.List(ctx)
	if err != nil {
		return SessionRecordComparisonInput{}, errors.Wrap(
			ctx,
			err,
			"list session heartbeats failed",
		)
	}
	ledgerList, err := ledger.List(ctx)
	if err != nil {
		return SessionRecordComparisonInput{}, errors.Wrap(ctx, err, "list session ledger failed")
	}
	// ⚠️ Read, never History: Read is the open, unexpired set an arm renders now,
	// which is exactly the set the record's one open question is compared
	// against. History would count every card the fleet ever raised.
	items, err := store.Read(ctx)
	if err != nil {
		return SessionRecordComparisonInput{}, errors.Wrap(ctx, err, "read attention items failed")
	}
	return SessionRecordComparisonInput{
		Records:    recordList,
		Heartbeats: heartbeatList,
		Ledger:     ledgerList,
		OpenItems:  items,
		Wrappers:   probeWrappersForHeadlessRecords(ctx, wrappers, recordList, now.Now(), window),
	}, nil
}

// probeWrappersForHeadlessRecords asks the wrapper what it holds for each live
// headless record.
//
// ⚠️ Only a probe that ANSWERED contributes an entry. `unreachable` means
// nothing was learned, and treating it as a disagreement would report a wrapper
// restart as fleet drift — the same confusion the answer path's probe split
// exists to prevent.
func probeWrappersForHeadlessRecords(
	ctx context.Context,
	wrappers ClaudeWrapperClient,
	records SessionRecords,
	now libtime.DateTime,
	window libtime.Duration,
) map[string]WrapperSession {
	if wrappers == nil {
		return nil
	}
	probed := make(map[string]WrapperSession, len(records))
	for _, record := range records {
		if record.SessionType != HeadlessSessionRecordSessionType {
			continue
		}
		if !record.IsLive(now, window) {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, sessionRecordComparisonProbeTimeout)
		state, session := wrappers.Probe(probeCtx, record.SessionID)
		cancel()
		if state != WrapperProbeOK || session == nil {
			continue
		}
		probed[record.SessionID] = *session
	}
	return probed
}

// logSessionRecordComparison writes the pass's one summary line plus one line
// per class that fired, with a few example session ids.
func logSessionRecordComparison(
	comparison SessionRecordComparison,
	counts map[SessionRecordComparisonClass]int,
) {
	glog.V(2).Infof(
		"job=%s action=pass status=ok headless=%d tab=%d disagreements=%d",
		SessionRecordComparisonJobName,
		comparison.HeadlessSessions,
		comparison.TabSessions,
		len(comparison.Disagreements),
	)
	examples := sessionRecordComparisonExamples(comparison.Disagreements)
	for _, class := range AvailableSessionRecordComparisonClasses {
		count := counts[class]
		if count == 0 {
			continue
		}
		// ⚠️ V(2), like the summary: a persistent disagreement fires this line
		// every 60 s for the process's lifetime, and at default verbosity nine
		// such classes would be nine lines a minute. The counter is the durable
		// record; the log line is for a reader already at -v=2.
		glog.V(2).Infof(
			"job=%s action=class class=%s count=%d examples=%s",
			SessionRecordComparisonJobName,
			class.String(),
			count,
			examples[class],
		)
	}
}

// sessionRecordComparisonExamples collects a bounded sample of session ids per
// class, so one log line names a cause to inspect without carrying the whole
// population.
func sessionRecordComparisonExamples(
	disagreements SessionRecordDisagreements,
) map[SessionRecordComparisonClass]string {
	collected := make(map[SessionRecordComparisonClass][]string, len(disagreements))
	for _, disagreement := range disagreements {
		ids := collected[disagreement.Class]
		if len(ids) >= sessionRecordComparisonLoggedExamples {
			continue
		}
		collected[disagreement.Class] = append(ids, disagreement.SessionID)
	}
	rendered := make(map[SessionRecordComparisonClass]string, len(collected))
	for class, ids := range collected {
		value := ""
		for i, id := range ids {
			if i > 0 {
				value += ","
			}
			value += id
		}
		rendered[class] = value
	}
	return rendered
}
