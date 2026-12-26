// Copyright (c) 2025 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package factory

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"strings"

	libsentry "github.com/bborbe/sentry"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/buildidentity"
	"github.com/bborbe/attention-controller/pkg/handler"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// CreateAttentionPushHandler creates the handler a producer calls to declare
// that a human is needed.
func CreateAttentionPushHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionPushHandler(store)
}

// CreateAttentionReadHandler creates the handler every arm reads.
func CreateAttentionReadHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionReadHandler(store)
}

// CreateAttentionBoardReadHandler creates the handler the board page reads: the
// open items plus the answered records it renders dimmed, each with the render
// data the board derives for it. It takes the page handler's provenance
// resolver, speak flag and vault directory so the JSON board and the page
// derive a card from the same inputs.
func CreateAttentionBoardReadHandler(
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
	provenance pkg.ProvenanceResolver,
	speakEnabled bool,
	vaultDir string,
	vaultName string,
	pages *vaultapi.Pages,
	client handler.SubjectPageLookup,
	records pkg.SessionRecordStore,
	recordProjector pkg.SessionRecordProjector,
) http.Handler {
	return handler.NewAttentionBoardReadHandler(
		store,
		claims,
		provenance,
		speakEnabled,
		vaultDir,
		handler.WithVaultPages(pages),
		handler.WithSubjectPageLookup(client),
		handler.WithVaultName(vaultName),
		handler.WithSessionRecords(records, recordProjector),
	)
}

// CreateWhoNeedsMeHandler creates the handler that returns who-needs-me's answer
// as joined JSON data, so a manager reads it from this service instead of
// spawning the per-tick Python script.
func CreateWhoNeedsMeHandler(reader pkg.WhoNeedsMeReader) http.Handler {
	return handler.NewWhoNeedsMeHandler(reader)
}

// CreateSessionHeartbeatPostHandler creates the handler a session's MCP timer
// calls to declare that it is still alive.
func CreateSessionHeartbeatPostHandler(store pkg.SessionHeartbeatStore) http.Handler {
	return handler.NewSessionHeartbeatPostHandler(store)
}

// CreateSessionHeartbeatGetHandler creates the handler that answers one
// session's liveness.
func CreateSessionHeartbeatGetHandler(
	store pkg.SessionHeartbeatStore,
	now libtime.CurrentDateTimeGetter,
	window libtime.Duration,
) http.Handler {
	return handler.NewSessionHeartbeatGetHandler(store, now, window)
}

// CreateSessionHeartbeatListHandler creates the handler that answers every
// session's liveness at once.
func CreateSessionHeartbeatListHandler(
	store pkg.SessionHeartbeatStore,
	now libtime.CurrentDateTimeGetter,
	window libtime.Duration,
) http.Handler {
	return handler.NewSessionHeartbeatListHandler(store, now, window)
}

// CreateSessionRecordPostHandler creates the handler a session's own writer
// calls to store the observed half of its record.
func CreateSessionRecordPostHandler(
	store pkg.SessionRecordStore,
	tokens *handler.ChildTokenRegistry,
	samplers *handler.SessionRefusalSamplers,
) http.Handler {
	return handler.NewSessionRecordPostHandler(store, tokens, samplers)
}

// CreateSessionRecordGetHandler creates the handler that answers one session's
// record.
func CreateSessionRecordGetHandler(
	store pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) http.Handler {
	return handler.NewSessionRecordGetHandler(store, projector)
}

// CreateSessionRecordListHandler creates the handler that answers every
// session's record at once.
func CreateSessionRecordListHandler(
	store pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) http.Handler {
	return handler.NewSessionRecordListHandler(store, projector)
}

// CreateSessionRecordStreamHandler creates the handler that pushes a change
// event when a record is written.
func CreateSessionRecordStreamHandler(
	store pkg.SessionRecordStore,
	notifier pkg.AttentionChangeNotifier,
) http.Handler {
	return handler.NewSessionRecordStreamHandler(store, notifier)
}

// CreateSessionLedgerPostHandler creates the handler a supervisor calls to
// record one spawn.
func CreateSessionLedgerPostHandler(store pkg.SessionLedgerStore) http.Handler {
	return handler.NewSessionLedgerPostHandler(store)
}

// CreateSessionLedgerPatchHandler creates the handler a supervisor calls to add
// fields to a row it did not create.
func CreateSessionLedgerPatchHandler(store pkg.SessionLedgerStore) http.Handler {
	return handler.NewSessionLedgerPatchHandler(store)
}

// CreateSessionLedgerGetHandler creates the handler that answers one session's
// ledger row.
func CreateSessionLedgerGetHandler(store pkg.SessionLedgerStore) http.Handler {
	return handler.NewSessionLedgerGetHandler(store)
}

// CreateSessionLedgerListHandler creates the handler that answers the spawn
// ledger — the whole array, or its identity projection when `?fields=` asks for
// it — the read that replaces the supervisor's frozen roster.
func CreateSessionLedgerListHandler(
	store pkg.SessionLedgerStore,
	counter pkg.LedgerProjectionCounter,
	liveIDs ...pkg.LiveSessionIDProvider,
) http.Handler {
	return handler.NewSessionLedgerListHandler(store, counter, liveIDs...)
}

// CreateAttentionAnswerHandler creates the handler that applies an answer as an
// atomic compare-and-set.
func CreateAttentionAnswerHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionAnswerHandler(store)
}

// CreateAttentionClaimHandler creates the handler a hook calls to register its
// live invocation against an item.
func CreateAttentionClaimHandler(claims pkg.ClaimStore) http.Handler {
	return handler.NewAttentionClaimHandler(claims)
}

// CreateAttentionClaimReleaseHandler creates the handler that ends a claim.
func CreateAttentionClaimReleaseHandler(claims pkg.ClaimStore) http.Handler {
	return handler.NewAttentionClaimReleaseHandler(claims)
}

// CreateChildTokenPostHandler creates the handler a spawner calls to bind a
// token to the child session it just created.
func CreateChildTokenPostHandler(
	registry *handler.ChildTokenRegistry,
	spawnerToken string,
) http.Handler {
	return handler.NewChildTokenPostHandler(registry, spawnerToken)
}

// CreateAttentionAnswerHandlerWithLiveness creates the answer handler with the
// answerer derivation wired to the session registry.
//
// ⚠️ Observation is OFF by default and only the board listener gets it. The
// switch is `ATTENTION_ENFORCE_ANSWERER`; unset or `0` returns the plain
// handler, so a build with no switch set does no new request-path work at all.
// A nil liveness means this is the bearer-gated store listener, which is already
// authenticated — attaching an observer there would log every valid request as
// unverified and teach the operator to ignore the line.
//
// The observer runs on a background context: it is a log sink, and tying it to a
// request context would stop it as soon as the first request returned.
func CreateAttentionAnswerHandlerWithLiveness(
	store pkg.AttentionStore,
	liveness pkg.SessionLivenessChecker,
	boardToken string,
	childTokens *handler.ChildTokenRegistry,
	counters pkg.AnswererCounters,
) http.Handler {
	observationOn := liveness != nil && answererObservationEnabled()
	enforcementOn := liveness != nil && answererEnforcementEnabled()
	if !observationOn && !enforcementOn {
		return handler.NewAttentionAnswerHandler(store)
	}
	verifier := &handler.BoardTokenVerifier{
		Liveness:    liveness,
		BoardToken:  boardToken,
		ChildTokens: childTokens,
	}
	var observer *handler.AnswererObserver
	if observationOn {
		// The drop counter rides the same value the refusal counter does: a
		// missing `answerer identity` line must be distinguishable from a
		// verified one, and the queue-full branch writes no line.
		observer = handler.NewAnswererObserver(
			verifier,
			0,
			handler.WithObservationDropCounter(counters),
		)
		observer.Start(context.Background())
	}
	// A nil enforcement leaves the request path untouched — observation and
	// enforcement are separate switches, so turning one on never turns the other
	// on, and an upgrade never starts refusing answers nobody opted to refuse.
	var enforcement handler.AnswererVerifier
	if enforcementOn {
		enforcement = verifier
	}
	return handler.NewAttentionAnswerHandlerWithObserver(store, observer, enforcement, counters)
}

// answererEnforcementEnabled reads the ENFORCEMENT switch, which is deliberately
// not the observation switch.
//
// ⚠️ Redefining the shipped `ATTENTION_ENFORCE_ANSWERER` to mean enforce would
// turn every existing deployment from observe to enforce on upgrade, with no
// operator action — exactly the surprise this rollout exists to remove. Unset
// and every unrecognised value mean off.
func answererEnforcementEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ATTENTION_REFUSE_UNVERIFIED"))) {
	case "1", "true", "on":
		return true
	default:
		return false
	}
}

// answererObservationEnabled reads the rollout switch. Unset, empty, `0` and
// `false` all mean off — the safe default, because the switch exists to turn
// request-path work OFF, and an unreadable value must not turn it on.
func answererObservationEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ATTENTION_ENFORCE_ANSWERER"))) {
	case "1", "true", "on":
		return true
	default:
		return false
	}
}

// CreateAttentionEscalateHandler creates the handler that records which
// session is carrying an item, as an atomic compare-and-set.
func CreateAttentionEscalateHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionEscalateHandler(store)
}

// CreateAttentionCloseHandler creates the handler that applies
// open -> closed and answered -> closed.
func CreateAttentionCloseHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionCloseHandler(store)
}

// CreateAttentionFlagHandler creates the handler that records that the
// operator believes an item should never have reached them.
func CreateAttentionFlagHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionFlagHandler(store)
}

// CreateAttentionClaimAnswerHandler creates the handler a producer calls to
// claim the item's current answer generation.
func CreateAttentionClaimAnswerHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionClaimAnswerHandler(store)
}

// CreateAttentionConsumeAnswerHandler creates the handler a producer calls to
// consume the claimed answer and settle the card.
func CreateAttentionConsumeAnswerHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionConsumeAnswerHandler(store)
}

// CreateAttentionRetryDeliveryHandler creates the handler that re-evaluates
// delivery and resets the retry schedule for the current answer generation; it
// never re-posts the answer.
func CreateAttentionRetryDeliveryHandler(
	store pkg.AttentionStore,
	wake func(),
	now libtime.CurrentDateTimeGetter,
) http.Handler {
	return handler.NewAttentionRetryDeliveryHandler(store, wake, now)
}

// CreateAttentionUnflagHandler creates the handler that clears an item's flag.
func CreateAttentionUnflagHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionUnflagHandler(store)
}

// CreateRecordBackingMiddleware creates the middleware that gives a card served
// from a session record its store item on the first answer or hide.
func CreateRecordBackingMiddleware(
	store pkg.AttentionStore,
	records pkg.SessionRecordStore,
) mux.MiddlewareFunc {
	return handler.NewRecordBackingMiddleware(store, records)
}

// CreateAttentionHideHandler creates the handler that takes an item off the
// operator's board without answering or closing it.
func CreateAttentionHideHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionHideHandler(store)
}

// CreateAttentionUnhideHandler creates the handler that puts a hidden item back
// on the operator's board.
func CreateAttentionUnhideHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionUnhideHandler(store)
}

// CreatePendingWakesHandler creates the handler that drains the wakes owed to
// one manager session. It is a POST because the drain deletes what it returns,
// and it is the manager's only read path to the in-process store.
func CreatePendingWakesHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewPendingWakesHandler(store)
}

// CreateAttentionRateHandler creates the handler that records or clears the
// operator's 👍/👎 rating of an item.
func CreateAttentionRateHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionRateHandler(store)
}

// CreateAttentionSeenHandler creates the handler the board calls when it has
// painted a card, stamping displayed_at from the store's own clock.
func CreateAttentionSeenHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionSeenHandler(store)
}

// CreateAttentionHistoryHandler creates the handler that returns every item
// regardless of state, for counting resolutions rather than rendering.
func CreateAttentionHistoryHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionHistoryHandler(store)
}

// CreateAttentionMisroutesHandler creates the handler that answers the weekly
// per-producer misroute count — the reader the item schema names for a flag.
func CreateAttentionMisroutesHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionMisroutesHandler(store)
}

// CreateAttentionGetHandler creates the handler that returns a single item by
// id, whatever its state. It carries the live claim's `can_release` and
// `invocation_id`, so an answering arm that is not the board can name the
// invocation it settles instead of posting its own session as the resolver.
func CreateAttentionGetHandler(store pkg.AttentionStore, claims pkg.ClaimStore) http.Handler {
	return handler.NewAttentionGetHandler(store, claims)
}

// CreateAttentionAttemptGetHandler creates the handler that answers "did this
// item's answer reach the session?" in one query, returning the derived
// delivery status rather than the raw record.
func CreateAttentionAttemptGetHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionAttemptGetHandler(store)
}

// CreateAttentionAttemptRecordHandler creates the handler the attempting arm
// calls to record which arm tried and whether it delivered.
func CreateAttentionAttemptRecordHandler(store pkg.AttentionStore) http.Handler {
	return handler.NewAttentionAttemptRecordHandler(store)
}

// CreateAttentionWatcherCycleHandler creates the handler the attention watcher
// POSTs one cycle duration to, so the cycle is chartable without a second
// exporter and a second port.
func CreateAttentionWatcherCycleHandler(metrics pkg.Metrics) http.Handler {
	return handler.NewAttentionWatcherCycleHandler(metrics)
}

// CreateAttentionReactPageHandler serves the embedded React frontend as the
// board page. dist is the frontend/dist sub-tree, opened by main with fs.Sub so
// this package stays pure plumbing and decides nothing about the embed root;
// identity is injected into the served index.html footer so the deploy gate's
// commit probe keeps working.
func CreateAttentionReactPageHandler(
	dist fs.FS,
	identity buildidentity.Identity,
	metrics pkg.Metrics,
	boardToken string,
) http.Handler {
	return handler.NewAttentionReactPageHandler(dist, identity, metrics, boardToken)
}

// CreateAttentionStreamHandler creates the board's live channel: the
// server-sent event stream the page subscribes to so a changed row reaches an
// open board without a reload.
//
// It takes the notifier as well as the store because the two are separate
// halves of one mechanism — the store signals, the stream listens — and the
// notifier is passed in rather than constructed here for the same reason the
// provenance resolver is: `pkg/factory` is pure plumbing, and a notifier built
// here would be a second instance nothing writes to.
//
// speakEnabled is threaded through so a row arriving over the stream renders
// exactly as the same row does on a fresh page load. A row that dropped it
// would be a control that disappears when the board updates itself.
//
// vaultDir is threaded through on the same principle, and it is the second
// value that must match the page's: a row whose task link were built from a
// different vault name — or from none at all — would be the same card rendering
// differently depending on whether it arrived by load or by stream, which is
// exactly the drift this handler exists to prevent.
//
// metrics is threaded through so the renderer reports through the one
// process-wide instance, which is built once in `main` on the registry /metrics
// already serves. It is passed rather than constructed here for the same reason
// the notifier is: `pkg/factory` is pure plumbing, and a second instance would
// be a second registration of the same collector.
func CreateAttentionStreamHandler(
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
	notifier pkg.AttentionChangeNotifier,
	provenance pkg.ProvenanceResolver,
	speakEnabled bool,
	vaultDir string,
	vaultName string,
	pages *vaultapi.Pages,
	client handler.SubjectPageLookup,
	metrics pkg.Metrics,
	records pkg.SessionRecordStore,
	recordProjector pkg.SessionRecordProjector,
) http.Handler {
	return handler.NewAttentionStreamHandler(
		store,
		claims,
		notifier,
		provenance,
		speakEnabled,
		vaultDir,
		metrics,
		handler.WithVaultPages(pages),
		handler.WithSubjectPageLookup(client),
		handler.WithVaultName(vaultName),
		handler.WithSessionRecords(records, recordProjector),
	)
}

// CreateAttentionJumpHandler creates the endpoint the board's Jump button calls
// to hand an item back to the session that raised it.
//
// The activator performs the jump in-process, so no token and no fleet-jump
// origin are threaded through here: the board's path owns the whole jump, which
// is the point of the fold.
func CreateAttentionJumpHandler(
	store pkg.AttentionStore,
	provenance pkg.ProvenanceResolver,
	activator pkg.PaneActivator,
	sessions pkg.SessionJumper,
) http.Handler {
	return handler.NewAttentionJumpHandler(store, provenance, activator, sessions)
}

// CreateLegacyJumpHandler creates the pane-addressed jump route the manager
// layer's links target: `GET /jump?pane=<N>&t=<token>`.
//
// ⚠️ It is the compatibility surface the fold keeps rather than moves.
// `claude-supervisor/scripts/jump-link.py` emits pane-addressed links into nine
// manager-layer surfaces, so retiring the route would break every manager's
// jump link; serving it from this process instead leaves those consumers
// untouched and makes one process answer for both the card and its jump
// control. The token stays required here because a pane-addressed GET is
// reachable by any page the operator visits, and this is the surface with no
// item id to fall back on.
func CreateLegacyJumpHandler(
	jumpTokens pkg.JumpTokenReader,
	activator pkg.PaneActivator,
) http.Handler {
	return handler.NewLegacyJumpHandler(jumpTokens, activator)
}

// CreateLegacyHealthHandler creates the liveness probe for the legacy
// pane-addressed jump listener.
//
// It is separate from CreateHealthzHandler because the two answer different
// contracts on different ports: this one reproduces the Python jump server's
// plain-text `ok`, while `/healthz` is the board's JSON liveness response.
func CreateLegacyHealthHandler() http.Handler {
	return handler.NewLegacyHealthHandler()
}

// CreateAttentionSpeakHandler creates the handler that reads an item aloud
// through the tts server at ttsURL.
func CreateAttentionSpeakHandler(store pkg.AttentionStore, ttsURL string) http.Handler {
	return handler.NewAttentionSpeakHandler(store, ttsURL)
}

// CreateAttentionCancelHandler creates the handler that stops a reading this
// board started, through the tts server at ttsURL.
//
// It takes no store, unlike its speak sibling: the cancel is addressed by the
// tts message id the board's own /speak response returned, so there is nothing
// to look up. Reading the store here would add a failure mode rather than
// remove one — an item answered or closed between the speak and the stop would
// 404 and leave the operator unable to stop a reading they can hear.
func CreateAttentionCancelHandler(ttsURL string) http.Handler {
	return handler.NewAttentionCancelHandler(ttsURL)
}

// CreateTestLoglevelHandler creates an HTTP handler that tests different glog verbosity levels.
func CreateTestLoglevelHandler() http.Handler {
	return handler.NewTestLoglevelHandler()
}

// CreateSentryAlertHandler creates an HTTP handler that sends test alerts to Sentry.
func CreateSentryAlertHandler(sentryClient libsentry.Client) http.Handler {
	return handler.NewSentryAlertHandler(sentryClient)
}

// CreateHealthzHandler creates an HTTP handler that serves the canonical
// `/healthz` liveness response (HTTP 200, body `{"status":"ok"}`,
// Content-Type: application/json).
func CreateHealthzHandler() http.Handler {
	return handler.NewHealthzHandler()
}

// CreateStartupGate creates the board listener's handler while the process
// initializes: the liveness probe and /metrics answer at once, `/` renders a
// starting page and every other path answers 503 `{"status":"starting"}`
// naming the pending init step, until Open hands the listener to the router.
func CreateStartupGate(liveness http.Handler, metrics http.Handler) handler.StartupGate {
	return handler.NewStartupGate(map[string]http.Handler{
		"/healthz": liveness,
		"/metrics": metrics,
	})
}

// CreateBearerTokenHandler wraps next so that every request reaching it must
// present the configured bearer token in the Authorization header.
//
// It is the enforcement seam of the second, cluster-reachable listener: that
// listener registers its routes through the board's own business-route
// function, so the route inventory cannot drift, and this middleware is what
// makes reaching that inventory require the token.
func CreateBearerTokenHandler(next http.Handler, token string) http.Handler {
	return handler.NewBearerTokenHandler(next, token)
}

// CreateEventIngestSink builds the sink the attention watcher runs for hook
// events. It exists so `main.go` and the specs build the SAME sink: a resolver
// the tests inject would let production stay nil and pass a test that proves
// nothing.
//
// The resolver is derived from the session ledger, which is the authoritative
// answer to "is this session a manager" — see
// pkg.NewSessionProducerKindResolver.
func CreateEventIngestSink(
	store pkg.AttentionStore,
	ledger pkg.SessionLedgerStore,
	stateDir string,
	fleet pkg.FleetManagerRegistry,
	options ...pkg.StoreEventSinkOption,
) pkg.EventIngestSink {
	return pkg.NewEventIngestSink(
		store,
		ledger,
		stateDir,
		pkg.NewSessionProducerKindResolver(ledger, fleet),
		options...,
	)
}

// CreateContextCrossingSink builds the context-crossing sink with the same
// resolver as the ingest sink. A crossing card is an `ack`, so its producer
// kind does not change its routing today; wiring the same resolver keeps one
// answer to "who produced this" across both sinks rather than two that can
// drift.
func CreateContextCrossingSink(
	store pkg.AttentionStore,
	ledger pkg.SessionLedgerStore,
	fleet pkg.FleetManagerRegistry,
) pkg.ContextCrossingSink {
	return pkg.NewStoreContextCrossingSink(
		store,
		pkg.NewSessionProducerKindResolver(ledger, fleet),
	)
}
