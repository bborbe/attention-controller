// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"net/http"

	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/factory"
)

// createLiveSessionIDProvider builds the registry ∪ heartbeat set the ledger
// list's window keeps a row by.
//
// ⚠️ **The sessions dir must be RESOLVED, not the raw config value.** An unset
// `SESSIONS_DIR` is the normal deployment, and passing "" silently drops the
// registry half of the union — the provider would then answer from the
// heartbeat alone, and the join would look wired while half of it never ran.
// Same resolution as sessionLivenessChecker.
//
// ⚠️ **The heartbeat window is what turns a heartbeat ROW into a LIVENESS
// answer.** The store retains rows for 168h, so presence alone would count a
// session that last spoke days ago as alive.
func (a *application) createLiveSessionIDProvider(
	ctx context.Context,
	heartbeat pkg.SessionHeartbeatStore,
) (pkg.LiveSessionIDProvider, error) {
	sessionsDir := a.SessionsDir
	if sessionsDir == "" {
		resolved, err := defaultSessionsDir(ctx)
		if err != nil {
			return nil, err
		}
		sessionsDir = resolved
	}
	heartbeatWindow, err := parseSessionHeartbeatWindow(ctx, a.SessionHeartbeatWindow)
	if err != nil {
		return nil, err
	}
	return pkg.NewLiveSessionIDProvider(
		heartbeat,
		sessionsDir,
		libtime.NewCurrentDateTime(),
		heartbeatWindow,
	), nil
}

// registerSessionLedger builds the join provider and wires the ledger routes.
// It exists so the caller in main.go stays a three-line call: createHTTPServer
// is at its funlen ceiling, and the wiring is one concern.
func (a *application) registerSessionLedger(
	ctx context.Context,
	router *mux.Router,
	store pkg.SessionLedgerStore,
	heartbeat pkg.SessionHeartbeatStore,
	counter pkg.LedgerProjectionCounter,
) error {
	liveIDs, err := a.createLiveSessionIDProvider(ctx, heartbeat)
	if err != nil {
		return err
	}
	registerSessionLedgerRoutes(router, store, counter, liveIDs)
	return nil
}

// registerSessionLedgerRoutes wires the spawn-ledger endpoints under
// /api/1.0/.
//
// ⚠️ **It shares the heartbeat's two-route shape, and for the same reason.** The
// bare path lists every row while the /{sessionID} path answers one and returns
// 404 for a row that does not exist — a caller that read the 404 as "not live"
// would collapse `never spawned` onto `ended`, which is the distinction a
// manager deciding whether to resume a worker has to make.
//
// ⚠️ **The third route, PATCH, is what makes the ledger writable by a server that
// did not spawn the row.** The worker a manager stops is often the one it did NOT
// spawn, and until PATCH existed that stop had nowhere to land: POST replaces a
// whole row, so an adopting server's write would have blanked the owner's fields,
// and the supervisor's single-writer guard refused it rather than lose them.
//
// ⚠️ The two stores remain SEPARATE endpoints — identity from the ledger,
// liveness from the heartbeat — and neither is folded into the other. What the
// LIST does now is narrower: its retention window keeps a row whose session id is
// in the registry ∪ heartbeat set, so a session that never closed no longer falls
// out of the list while the heartbeat still reports it alive. `Get` is untouched,
// and `List` stays unbounded for its three internal consumers.
func registerSessionLedgerRoutes(router *mux.Router, store pkg.SessionLedgerStore,
	counter pkg.LedgerProjectionCounter, liveIDs pkg.LiveSessionIDProvider) {
	router.Path("/api/1.0/session-ledger").
		Methods(http.MethodPost).
		Handler(factory.CreateSessionLedgerPostHandler(store))
	router.Path("/api/1.0/session-ledger").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionLedgerListHandler(store, counter, liveIDs))
	router.Path("/api/1.0/session-ledger/{sessionID}").
		Methods(http.MethodGet).
		Handler(factory.CreateSessionLedgerGetHandler(store))
	// ⚠️ PATCH is the one write that is NOT a whole row, and it is what lets a
	// supervisor that adopted a row record a field on it. POST stays a full
	// replace: its callers hold the whole spawn record, and relaxing it would make
	// every existing writer's payload ambiguous.
	router.Path("/api/1.0/session-ledger/{sessionID}").
		Methods(http.MethodPatch).
		Handler(factory.CreateSessionLedgerPatchHandler(store))
}
