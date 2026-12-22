// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"

	"github.com/bborbe/attention-controller/pkg"
)

// NewSessionLedgerListHandler creates the handler that answers the spawn ledger:
// the whole array by default, or the identity projection when the caller asks
// for it with `?fields=`.
//
// ⚠️ **This is the endpoint that replaces the frozen roster.** The defect it
// closes is not a missing row and not a colliding key: the supervisor builds
// its roster ONCE, at process import, from the ledger gated on liveness at that
// instant, and its only later mutation can DELETE but never INSERT — so a
// session that was not live when the server started stays invisible to that
// process for its whole life, however live it becomes. A read here happens at
// REQUEST time and therefore cannot freeze, which is the property a boot-time
// adoption block cannot have. (Measured 2026-10-13: 4 of 35 live-and-ledgered
// sessions were absent from a live roster, this session's own id among them.)
//
// ⚠️ Both shapes are bounded by the list's retention window — the window
// bounds the BODY, not the store, so `GET …/{sessionID}` still answers for a
// row outside it and `absent` and `ended` stay different answers. The
// projection applies the same window as the whole array, so a caller comparing
// the two populations sees one a subset of the other.
//
// ⚠️ It returns EVERY row in both shapes, with no liveness filter — unlike the
// heartbeat list beside it, which carries a window because its rows expire. A
// ledger row is permanent by contract: 1480 of the legacy rows still say
// `running` for workers long dead, and filtering on that would silently drop
// most of the fleet. The caller joins liveness from the heartbeat store.
func NewSessionLedgerListHandler(
	store pkg.SessionLedgerStore,
	counter pkg.LedgerProjectionCounter,
	liveIDs ...pkg.LiveSessionIDProvider,
) http.Handler {
	var provider pkg.LiveSessionIDProvider
	if len(liveIDs) > 0 {
		provider = liveIDs[0]
	}
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleSessionLedgerList(ctx, resp, req, store, counter, provider)
			},
		),
	)
}

// handleSessionLedgerList answers the whole ledger, or its identity projection.
//
// ⚠️ **It takes a `*http.Request` now, and the parameter has the criterion the
// earlier comment demanded.** That comment refused the parameter because it
// would "invite a filter to be added here without a criterion for it" — this
// adds one *with* a criterion: a caller that counts five dimensions needs six
// fields, not twenty-six. An empty or absent `?fields=` serves the whole array
// byte for byte, so the original behaviour is unchanged for every caller that
// does not ask.
func handleSessionLedgerList(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	store pkg.SessionLedgerStore,
	counter pkg.LedgerProjectionCounter,
	liveIDs pkg.LiveSessionIDProvider,
) error {
	projection, err := pkg.ParseSessionLedgerProjection(ctx, req.URL.Query().Get("fields"))
	if err != nil {
		return libhttp.WrapWithCode(err, libhttp.ErrorCodeValidation, http.StatusBadRequest)
	}
	// ⚠️ The join set is read at REQUEST time, never held by the store: the window
	// cannot see liveness, so a row with a null `ended_at` and an old spawn falls
	// out of the list while the heartbeat still reports that session alive. A nil
	// provider keeps the window-only behaviour, which is what a test or a caller
	// that has no registry wired wants.
	var join pkg.SessionIDSet
	if liveIDs != nil {
		join, err = liveIDs.LiveSessionIDs(ctx)
		if err != nil {
			return libhttp.WrapWithCode(
				errors.Wrap(ctx, err, "read live session ids failed"),
				libhttp.ErrorCodeInternal,
				http.StatusInternalServerError,
			)
		}
	}
	// ⚠️ It streams from the store's per-row caches rather than buffering a body:
	// the endpoint is polled two to three times a second and each response is
	// ~22 MB, so building a fresh buffer per poll was most of the process's
	// allocation (see ledgerListCache). Both ListJSON methods do all fallible
	// work — listing and marshaling uncached rows — before the first write, so a
	// store failure still reaches the error handler as a 500 rather than a
	// truncated 200.
	resp.Header().Set(libhttp.ContentTypeHeaderName, libhttp.ApplicationJSONContentType)
	if projection != pkg.SessionLedgerProjectionNone {
		// Counted before the body is written: the counter answers "was the route
		// asked for", and a request that fails mid-stream was still a request.
		counter.LedgerProjectionRequestsTotalCounterInc()
		var listErr error
		switch projection {
		case pkg.SessionLedgerProjectionTick:
			listErr = store.ListJSONTick(ctx, resp, join)
		default:
			listErr = store.ListJSONIdentity(ctx, resp, join)
		}
		if listErr != nil {
			return libhttp.WrapWithCode(
				errors.Wrap(ctx, listErr, "list session ledger projected entries failed"),
				libhttp.ErrorCodeInternal,
				http.StatusInternalServerError,
			)
		}
		return nil
	}
	if err := store.ListJSON(ctx, resp, join); err != nil {
		return libhttp.WrapWithCode(
			errors.Wrap(ctx, err, "list session ledger entries failed"),
			libhttp.ErrorCodeInternal,
			http.StatusInternalServerError,
		)
	}
	return nil
}
