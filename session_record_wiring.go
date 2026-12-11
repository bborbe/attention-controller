// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"net/http"
	"path/filepath"

	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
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
		Handler(factory.CreateSessionRecordPostHandler(store, tokens))
}

// addSessionRecordSurface builds the session-record store, registers its
// endpoints and starts its watcher.
//
// ⚠️ It lives in this file rather than in createHTTPServer because that function
// is at the linter's length bound and main.go is at its file-length bound. The
// split is structural, not cosmetic: the store's construction, its routes and its
// watcher registration are one concern, and keeping them together is what lets
// `main` hand the SAME store to both the router and the runner.
//
// ⚠️ The freshness window is the HEARTBEAT's, deliberately. The contract states
// the record's window "matches today's shipped SESSION_HEARTBEAT_WINDOW (default
// 60s)", so stage 1 changes no reader's timing and a second config field would be
// a second number that could drift from the first.
func (a *application) addSessionRecordSurface(
	ctx context.Context,
	router *mux.Router,
	runner run.ConcurrentRunner,
	window libtime.Duration,
	tokens *handler.ChildTokenRegistry,
) error {
	notifier := pkg.NewAttentionChangeNotifier()
	retention, err := parseSessionHeartbeatRetention(ctx, a.SessionHeartbeatRetention)
	if err != nil {
		return err
	}
	store := pkg.NewSessionRecordStore(
		filepath.Join(a.DataDir, "session-record"),
		libtime.NewCurrentDateTime(),
		*retention,
		notifier,
	)
	registerSessionRecordRoutes(
		router,
		store,
		notifier,
		pkg.NewSessionRecordProjector(libtime.NewCurrentDateTime(), window),
		tokens,
	)
	// ⚠️ Probe mode skips the watcher: it reads the supervisor's live store on this
	// host, and an isolated probe must read nothing outside its own datadir. The
	// routes still serve, from an empty snapshot.
	if !a.ProbeMode {
		runner.Add(ctx, store.Run)
	}
	return nil
}
