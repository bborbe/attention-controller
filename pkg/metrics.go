// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

//counterfeiter:generate -o ../mocks/metrics.go --fake-name Metrics . Metrics

// LostAnswerCounter records one lost answer — an item that was answered, then
// closed, with no delivery attempt ever recorded.
//
// It is a separate interface from Metrics so the store depends on the single
// counter it writes rather than on the board's render port. boardMetrics
// satisfies both, so the process injects the same value into each.
type LostAnswerCounter interface {
	// LostAnswersTotalCounterInc records one answered item that was closed
	// without any delivery attempt ever being recorded. It is edge-triggered on
	// the close transition, never re-scanned: a store scan over the same closed
	// items must not move it again.
	//
	// ⚠️ The only legal caller is attentionStore.addLostAnswersTotal, and only
	// AFTER the close transaction commits. The durable half of the same count is
	// written inside that transaction, so incrementing here from inside one would
	// leave the counter and the durable total disagreeing whenever the
	// transaction aborts.
	LostAnswersTotalCounterInc()
}

// AnswerRefusalCounter counts answers the controller refused because it could
// not prove the answerer's identity.
//
// It is a separate interface from Metrics for the same reason LostAnswerCounter
// is: the answer handler depends on the one counter it writes, not on the
// board's render port. boardMetrics satisfies both, so the process injects the
// same value into each.
type AnswerRefusalCounter interface {
	// AnswerRefusedTotalCounterInc records one refused answer.
	//
	// ⚠️ Labels are the route, the verification outcome and the enforcement
	// mode — all three bounded vocabularies owned by this package. The item id,
	// the declared arm and the client are deliberately NOT labels: they are
	// unbounded, and an item id per series would let a hostile caller mint
	// series until the scrape endpoint falls over. They go in the log line
	// instead.
	AnswerRefusedTotalCounterInc(route string, reason string, mode string)
}

// AnswererObservationCounter counts answerer-identity observations the observer
// could not record because its queue was full.
//
// ⚠️ It exists because a dropped observation is otherwise indistinguishable
// from a verified one: the observer writes no line on a full queue (delaying a
// settlement to write an audit line is the failure the queue exists to avoid),
// so a missing `answerer identity` line read as "verified" is really one of
// three states — verified, dropped, or the observer not wired at all. This
// counter is what separates the first from the other two.
type AnswererObservationCounter interface {
	// AnswererObservationDroppedTotalCounterInc records one observation the
	// observer dropped rather than block the answer path.
	//
	// ⚠️ The only legal caller is AnswererObserver.Observe's non-blocking
	// `default:` branch. It is a monotonic counter, never a gauge: the reader
	// asks "how many were lost since start", and a gauge would render a level
	// that never fires.
	AnswererObservationDroppedTotalCounterInc()
}

// AnswererCounters is what the answer route needs to count: refused answers and
// dropped observations.
//
// One value satisfies both — boardMetrics implements each counter — so the
// process injects the same value into the handler and the observer rather than
// threading two.
type AnswererCounters interface {
	AnswerRefusalCounter
	AnswererObservationCounter
}

// Metrics counts what the board does — the shared renderer's work and the
// per-client page requests — so the fan-out ratio and the request rate can be
// read off the deployed binary's /metrics rather than only proven by a spec.
//
// It is injected rather than reached for: the handler's constructor takes
// one, so a spec can build the counters on its own registry and read them
// back without touching the process-wide default registry the running
// service serves.
type Metrics interface {
	LostAnswerCounter

	// BoardRendersTotalCounterInc records that the shared renderer completed
	// one render of the board. It is called from the shared renderer, never
	// from a per-client path, so N attached streams and M store changes move
	// it by M and not by N×M.
	BoardRendersTotalCounterInc()

	// BoardRowsRenderedTotalCounterAdd records that one render produced the
	// given number of rows, so the rows total is the render count multiplied
	// by the board's size.
	BoardRowsRenderedTotalCounterAdd(rows int)

	// BoardPageRequestsTotalCounterInc records that one client asked for the
	// board page. It is called from the per-client page path, so it moves once
	// per request a client makes — which is exactly the reading
	// BoardRendersTotalCounterInc cannot provide, because that one is
	// incremented only inside the shared renderer and so does not move when a
	// single client loads the page.
	BoardPageRequestsTotalCounterInc()

	// WatcherCycleSecondsHistogramObserve records how long one watcher cycle
	// took, as reported by the watcher itself.
	//
	// The controller exposes it only because the watcher is a separate process
	// that exports nothing and already speaks HTTP to this port; the
	// measurement is the watcher's, and this method is the transport for it.
	// A cycle the watcher never reports therefore leaves the series absent
	// rather than observed at zero — an absent sample is a fact about the
	// transport, while a zero would be a claim about the cycle that nothing
	// measured.
	WatcherCycleSecondsHistogramObserve(seconds float64)
}
