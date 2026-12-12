// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	"github.com/golang/glog"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewSessionRecordPostHandler creates the handler a session's own writer calls
// to store the observed half of its record.
//
// ⚠️ **The writer check runs BEFORE the body is read.** The contract is explicit
// that a refusal is a 403 and not a 400: the body may be perfectly well formed
// and still be the wrong writer's. Reading the body first would let a stranger
// learn whether a payload is well formed, and would report a malformed body from
// a non-owner as the caller's validation error rather than as the refusal it
// actually is.
func NewSessionRecordPostHandler(
	store pkg.SessionRecordStore,
	tokens *ChildTokenRegistry,
) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleSessionRecordPost(ctx, resp, req, store, tokens)
			},
		),
	)
}

func handleSessionRecordPost(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	store pkg.SessionRecordStore,
	tokens *ChildTokenRegistry,
) error {
	sessionID := mux.Vars(req)["sessionID"]
	token := req.Header.Get(ChildTokenHeader)
	if !tokens.Verify(sessionID, token) {
		// ⚠️ One log line naming the refused writer and the session, as the
		// contract requires. It names whether a token was SUPPLIED, never the
		// token itself: this line is served to whoever reads the service log, and
		// the token is a credential.
		glog.Warningf(
			"session-record write refused: no token matched session %s (token supplied: %t)",
			sessionID,
			token != "",
		)
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, pkg.ErrSessionRecordRefused, "writer is not the session's own"),
			libhttp.ErrorCodeForbidden,
			http.StatusForbidden,
			map[string]any{"session_id": sessionID},
		)
	}

	var record pkg.SessionRecord
	if err := json.NewDecoder(req.Body).Decode(&record); err != nil {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "decode request failed"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "request body is not valid JSON"},
		)
	}
	// The path is the record's identity, and the body may omit it. A body naming
	// a DIFFERENT session is refused rather than overwritten: the token was minted
	// for the path's id, so accepting a mismatched body would let one writer
	// address another session's record.
	if record.SessionID == "" {
		record.SessionID = sessionID
	}
	if record.SessionID != sessionID {
		return libhttp.WrapWithDetails(
			errors.Wrapf(
				ctx, pkg.ErrInvalidSessionID,
				"body names session '%s' but the path names '%s'",
				record.SessionID, sessionID,
			),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"session_id": sessionID},
		)
	}
	if err := record.Validate(ctx); err != nil {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "validate session record failed"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"session_id": sessionID},
		)
	}
	stored, err := store.WriteObserved(ctx, record)
	if err != nil {
		// ⚠️ A malformed id is the CALLER's error and answers 400; a disk or
		// rename failure is the SERVER's and answers 500. Reporting the second as
		// 400 tells an operator to fix a request that was perfectly well formed.
		if errors.Is(err, pkg.ErrInvalidSessionID) {
			return libhttp.WrapWithDetails(
				errors.Wrap(ctx, err, "invalid session id"),
				libhttp.ErrorCodeValidation,
				http.StatusBadRequest,
				map[string]any{"session_id": sessionID},
			)
		}
		return libhttp.WrapWithCode(
			errors.Wrap(ctx, err, "write session record failed"),
			libhttp.ErrorCodeInternal,
			http.StatusInternalServerError,
		)
	}
	// Read back rather than echo the request: the stored record carries the
	// store's own `observed_at`, and a caller that saw its own stamp echoed would
	// have no way to tell whether the stamp was applied.
	if err := libhttp.SendJSONResponse(ctx, resp, stored, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}
