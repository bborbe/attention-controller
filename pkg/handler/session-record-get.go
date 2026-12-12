// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewSessionRecordGetHandler creates the handler that answers one session's
// record.
//
// ⚠️ It reports three outcomes and keeping them distinct is the whole point: a
// record inside the window answers 200 with `live: true`, a record outside it
// answers 200 with `live: false` and `activity: unknown`, and NO RECORD AT ALL
// answers 404. Collapsing `absent` onto `stale` would make a never-seen id and a
// killed session read the same, and `absent` is the only answer that authorises
// a caller to resume onto a session.
func NewSessionRecordGetHandler(
	store pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleSessionRecordGet(ctx, resp, req, store, projector)
			},
		),
	)
}

func handleSessionRecordGet(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	store pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) error {
	sessionID := mux.Vars(req)["sessionID"]
	record, found, err := store.Get(ctx, sessionID)
	if err != nil {
		// ⚠️ A MALFORMED id is the CLIENT's error and must not be folded into the
		// store-failure branch: reporting 500 would blame the server for the
		// caller's input, and routing it there would blur the guarantee this file
		// states — an unreadable STORE is a failure, never `absent`.
		if errors.Is(err, pkg.ErrInvalidSessionID) {
			return libhttp.WrapWithDetails(
				errors.Wrap(ctx, err, "invalid session id"),
				libhttp.ErrorCodeValidation,
				http.StatusBadRequest,
				map[string]any{"session_id": sessionID},
			)
		}
		return libhttp.WrapWithCode(
			errors.Wrap(ctx, err, "get session record failed"),
			libhttp.ErrorCodeInternal,
			http.StatusInternalServerError,
		)
	}
	if !found {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, pkg.ErrSessionRecordNotFound, "session record not found"),
			libhttp.ErrorCodeNotFound,
			http.StatusNotFound,
			map[string]any{"session_id": sessionID},
		)
	}
	if err := libhttp.SendJSONResponse(
		ctx, resp, projector.Project(record), http.StatusOK,
	); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}

// NewSessionRecordListHandler creates the handler that answers every session's
// record at once.
//
// ⚠️ It returns STALE records too, each carrying its own `live` flag, rather than
// filtering to the fresh ones. A caller that needs a count of live sessions
// filters on `live`; a caller that needs to know a session recently died needs
// the stale record to still be there. The contract states the same rule for the
// collection read: "Every record as a JSON array, each with `age_seconds` and
// `live`, live and stale alike."
func NewSessionRecordListHandler(
	store pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleSessionRecordList(ctx, resp, store, projector)
			},
		),
	)
}

func handleSessionRecordList(
	ctx context.Context,
	resp http.ResponseWriter,
	store pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) error {
	records, err := store.List(ctx)
	if err != nil {
		return libhttp.WrapWithCode(
			errors.Wrap(ctx, err, "list session records failed"),
			libhttp.ErrorCodeInternal,
			http.StatusInternalServerError,
		)
	}
	// ⚠️ An empty array, never null: a consumer that ranges over the body must not
	// have to special-case "no records yet" as a null.
	views := make([]pkg.SessionRecordRead, 0, len(records))
	for _, record := range records {
		views = append(views, projector.Project(record))
	}
	if err := libhttp.SendJSONResponse(ctx, resp, views, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}
