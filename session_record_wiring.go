// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"net/http"
	"path/filepath"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/buildidentity"
	"github.com/bborbe/attention-controller/pkg/factory"
	"github.com/bborbe/attention-controller/pkg/handler"
)

// registerSessionRecordRoutes wires the session-record endpoints under
// /api/1.0/.
//
// ⚠️ **The stream is registered BEFORE the /{sessionID} read, and the order is
// load-bearing.** Gorilla mux matches in registration order and both patterns are
// one segment wide, so a /{sessionID} route registered first would capture
// `stream` as a session id and the change feed would answer 404 forever.
//
// ⚠️ The two reads answer different questions, exactly as the heartbeat's do: the
// bare path lists every record (each with `age_seconds` and `live`), while
// /{sessionID} answers one and returns 404 for an id never written. Collapsing
// `absent` onto `stale` is the distinction the read endpoints exist to keep.
func registerSessionRecordRoutes(
	router *mux.Router,
	store pkg.SessionRecordStore,
	notifier pkg.AttentionChangeNotifier,
	projector pkg.SessionRecordProjector,
	tokens *handler.ChildTokenRegistry,
	samplers *handler.SessionRefusalSamplers,
) {
	router.Path("/api/1.0/session-record").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionRecordListHandler(store, projector))
	router.Path("/api/1.0/session-record/stream").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionRecordStreamHandler(store, notifier))
	router.Path("/api/1.0/session-record/{sessionID}").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionRecordGetHandler(store, projector))
	router.Path("/api/1.0/session-record/{sessionID}/observed").
		Methods(http.MethodPost).
		Handler(factory.CreateSessionRecordPostHandler(store, tokens, samplers))
}

// addSessionSurfaces builds the two session stores, registers their endpoints and
// returns the stores so `main` can hand the same instances to the router and to
// the runner.
//
// ⚠️ It exists because createHTTPServer is at the linter's length bound, and it
// groups the two surfaces that share one property: both are local to this host,
// so neither is registered on the cluster-reachable bearer-token listener.
//
// ⚠️ The record's freshness window is the HEARTBEAT's, deliberately. The contract
// states the record's window "matches today's shipped SESSION_HEARTBEAT_WINDOW
// (default 60s)", so stage 1 changes no reader's timing and a second config field
// would be a second number that could drift from the first.
//
// ⚠️ The window is RETURNED as well as used here, so the record comparison
// compares against the same number every reader projects with. A comparison that
// re-parsed the setting would be a second place it could drift.
func (a *application) addSessionSurfaces(
	ctx context.Context,
	router *mux.Router,
	deps storeDeps,
) (pkg.SessionHeartbeatService, pkg.SessionRecordService, libtime.Duration, error) {
	heartbeatStore, window, err := a.createSessionHeartbeatStore(ctx)
	if err != nil {
		return nil, nil, libtime.Duration(0), err
	}
	registerSessionHeartbeatRoutes(router, heartbeatStore, window)

	// One sampler set for this process: the refusal line is capped per session,
	// so a writer retrying forever cannot fill the service log.
	registerSessionRecordRoutes(
		router,
		deps.sessionRecords,
		deps.sessionRecordNotifier,
		pkg.NewSessionRecordProjector(libtime.NewCurrentDateTime(), window),
		deps.childTokens,
		handler.NewSessionRefusalSamplers(nil),
	)
	return heartbeatStore, deps.sessionRecords, window, nil
}

// createStoreStores builds the ONE attention notifier, session-ledger store and
// session-record store this process shares. The notifier is fanned into the
// record store so a record write wakes the board, and the record store is built
// before the attention store because the owner-tier resolver reads role and
// owner from it.
func (a *application) createStoreStores(
	ctx context.Context,
	db libkv.DB,
) (
	pkg.AttentionChangeNotifier,
	pkg.SessionLedgerStore,
	pkg.SessionRecordService,
	pkg.AttentionChangeNotifier,
	error,
) {
	notifier := pkg.NewAttentionChangeNotifier()
	ledger, sessionRecords, sessionRecordNotifier, err := a.createStoreLedgerAndRecords(
		ctx, db, notifier,
	)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return notifier, ledger, sessionRecords, sessionRecordNotifier, nil
}

// createStoreLedgerAndRecords builds the ONE session-ledger store and the
// session-record store the attention store reads.
//
// ⚠️ The ledger store is built here so the attention store and the HTTP server
// share it: a second instance would carry a second ledgerListCache — a second
// retained copy of every encoded row (measured 2026-12-11: `bytes.Clone` 42.79
// MB across two caches). The session-record store is built BEFORE the attention
// store because the owner-tier resolver the store carries reads role and owner
// from the record.
func (a *application) createStoreLedgerAndRecords(
	ctx context.Context,
	db libkv.DB,
	attentionNotifier pkg.AttentionChangeNotifier,
) (pkg.SessionLedgerStore, pkg.SessionRecordService, pkg.AttentionChangeNotifier, error) {
	registerPermissionClassifierMetrics(a.AttentionRoutineBashClassifier)
	ledgerRetention, err := parseSessionLedgerRetention(ctx, a.SessionLedgerRetention)
	if err != nil {
		return nil, nil, nil, err
	}
	ledger := pkg.NewSessionLedgerStoreWithRetention(db, nil, time.Duration(*ledgerRetention))
	sessionRecords, sessionRecordNotifier, err := a.createSessionRecordStoreOnly(
		ctx, attentionNotifier,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	return ledger, sessionRecords, sessionRecordNotifier, nil
}

// registerBoardWithSessionSurfaces starts the session stores and registers the
// board routes that render from the session records, in that order.
func (a *application) registerBoardWithSessionSurfaces(
	ctx context.Context,
	router *mux.Router,
	deps storeDeps,
	provenance pkg.ProvenanceResolver,
	buildIdentity buildidentity.Identity,
	liveness pkg.SessionLivenessChecker,
) (pkg.SessionHeartbeatService, pkg.SessionRecordService, libtime.Duration, error) {
	heartbeat, records, window, projector, err := a.startSessionSurfaces(
		ctx, router, deps, liveness,
	)
	if err != nil {
		return nil, nil, libtime.Duration(0), err
	}
	// The board's record cards read the same transcript evidence the reconciler
	// does. Probe mode builds no checker: it must read nothing outside its own
	// datadir, and its transcript root holds no session.
	var questionEnded pkg.QuestionEndedChecker
	if !a.ProbeMode {
		questionEnded, err = a.newQuestionEndedChecker(ctx, liveness)
		if err != nil {
			return nil, nil, libtime.Duration(0), err
		}
	}
	if err := a.registerBoardRoutes(
		ctx, router, deps, provenance, buildIdentity, records, projector, questionEnded,
	); err != nil {
		return nil, nil, libtime.Duration(0), err
	}
	return heartbeat, records, window, nil
}

// startSessionSurfaces builds the session stores, registers their routes, and
// wires the record store into the liveness checker and the board's projector.
func (a *application) startSessionSurfaces(
	ctx context.Context,
	router *mux.Router,
	deps storeDeps,
	liveness pkg.SessionLivenessChecker,
) (
	pkg.SessionHeartbeatService,
	pkg.SessionRecordService,
	libtime.Duration,
	pkg.SessionRecordProjector,
	error,
) {
	heartbeat, records, window, err := a.addSessionSurfaces(ctx, router, deps)
	if err != nil {
		return nil, nil, libtime.Duration(0), nil, err
	}
	projector := pkg.NewSessionRecordProjector(libtime.NewCurrentDateTime(), window)
	a.attachSessionRecordsToLiveness(liveness, records, projector)
	return heartbeat, records, window, projector, nil
}

// attachSessionRecordsToLiveness gives the liveness checker the session records
// so its read is served from them. A checker that does not accept records (the
// always-live cluster checker) is left as it is.
func (a *application) attachSessionRecordsToLiveness(
	checker pkg.SessionLivenessChecker,
	records pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) {
	setter, ok := checker.(interface {
		SetSessionRecords(pkg.SessionRecordStore, pkg.SessionRecordProjector)
	})
	if ok {
		setter.SetSessionRecords(records, projector)
	}
}

// newChildTokenRegistry loads the child-token bindings a previous process
// persisted, so a restart does not orphan the children that survived it.
func newChildTokenRegistry(
	ctx context.Context,
	db libkv.DB,
) (*handler.ChildTokenRegistry, error) {
	registry, err := handler.NewChildTokenRegistry(ctx, db)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "load child token registry failed")
	}
	return registry, nil
}

// createSessionRecordStoreOnly builds the session-record store before the
// attention store, so first-target routing and producer-kind resolution read
// the record rather than the ledger or vault pages. Its routes are registered
// later by addSessionSurfaces on the board router.
func (a *application) createSessionRecordStoreOnly(
	ctx context.Context,
	attentionNotifier pkg.AttentionChangeNotifier,
) (pkg.SessionRecordService, pkg.AttentionChangeNotifier, error) {
	retention, err := parseSessionHeartbeatRetention(ctx, a.SessionHeartbeatRetention)
	if err != nil {
		return nil, nil, err
	}
	notifier := pkg.NewAttentionChangeNotifier()
	// A record write wakes the board stream too, so a card served from the
	// record updates without waiting for an attention-store write.
	storeNotifier := pkg.NewFanoutAttentionChangeNotifier(notifier, attentionNotifier)
	store := pkg.NewSessionRecordStore(
		filepath.Join(a.DataDir, "session-record"),
		libtime.NewCurrentDateTime(),
		*retention,
		storeNotifier,
	)
	return store, notifier, nil
}

// addSessionRecordJobs registers the record store's own jobs: its watcher, and
// the reconciler that closes a card whose question the record no longer holds
// open.
//
// ⚠️ Both read the same store, so they register together: a host that serves
// records but never reconciles would leave every card to the hook event's own
// close line, which is the gap the reconciler exists to cover.
//
// ⚠️ Probe mode skips both: they read the supervisor's live store on this host,
// and an isolated probe must read nothing outside its own datadir. The routes
// still serve, from an empty snapshot.
func (a *application) addSessionRecordJobs(
	ctx context.Context,
	runner run.ConcurrentRunner,
	attention pkg.AttentionStore,
	store pkg.SessionRecordService,
	liveness pkg.SessionLivenessChecker,
	notifier pkg.AttentionChangeNotifier,
) error {
	if !a.ProbeMode {
		runner.Add(ctx, store.Run)
	}
	return a.addQuestionReconcile(ctx, runner, attention, store, liveness, notifier)
}
