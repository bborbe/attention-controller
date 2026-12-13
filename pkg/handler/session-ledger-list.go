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

// NewSessionLedgerListHandler creates the handler that answers the bounded
// spawn-ledger list — every row inside the list window, in one body.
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
// ⚠️ It returns every row **inside the list window** — the window bounds the
// BODY, not the store, so `GET …/{sessionID}` still answers for a row outside it
// and `absent` and `ended` stay different answers. The window is the row's last
// activity (`spawned_at`, or `ended_at` when set, because a resumed session keeps
// its original spawn time) against `--session-ledger-retention`, default 336h.
//
// There is deliberately no liveness filter: a ledger row is permanent, 1480 of
// the legacy rows still say `running` for workers long dead, and filtering on
// that would silently drop most of the fleet. The caller joins liveness from the
// heartbeat store.
func NewSessionLedgerListHandler(store pkg.SessionLedgerStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, _ *http.Request) error {
				return handleSessionLedgerList(ctx, resp, store)
			},
		),
	)
}

// ⚠️ It takes no `*http.Request`: the bounded list is the answer, so there is
// nothing to read off the request — no path variable and no query. The
// parameter is omitted rather than accepted-and-ignored, which is what the
// linter refuses and what would otherwise invite a filter to be added here
// without a criterion for it.
func handleSessionLedgerList(
	ctx context.Context,
	resp http.ResponseWriter,
	store pkg.SessionLedgerStore,
) error {
	// ⚠️ It streams from the store's per-row cache rather than buffering a body:
	// the endpoint is polled two to three times a second and each response is
	// ~19 MB, so building a fresh buffer per poll was most of the process's
	// allocation (see ledgerListCache). ListJSON does all fallible work — listing
	// and marshaling uncached rows — before the first write, so a store failure
	// still reaches the error handler as a 500 rather than a truncated 200.
	resp.Header().Set(libhttp.ContentTypeHeaderName, libhttp.ApplicationJSONContentType)
	if err := store.ListJSON(ctx, resp); err != nil {
		return libhttp.WrapWithCode(
			errors.Wrap(ctx, err, "list session ledger entries failed"),
			libhttp.ErrorCodeInternal,
			http.StatusInternalServerError,
		)
	}
	return nil
}
