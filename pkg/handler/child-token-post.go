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
)

// NewChildTokenPostHandler creates the handler a spawner calls to bind a token
// to the child session it just created.
//
// The spawner mints the token and registers the binding here, then passes both
// values to the child. The controller never mints it: the spawner is the only
// party that knows the child's session id at the moment the child exists, and a
// token minted anywhere else would have to be transported to the spawner before
// it could be used.
func NewChildTokenPostHandler(registry *ChildTokenRegistry) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleChildTokenPost(ctx, resp, req, registry)
			},
		),
	)
}

func handleChildTokenPost(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	registry *ChildTokenRegistry,
) error {
	var request struct {
		SessionID string `json:"session_id"`
		Token     string `json:"token"`
	}
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "decode request failed"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "request body is not valid JSON"},
		)
	}
	// Both halves are required. A binding with an empty session would be a
	// wildcard entry, and one with an empty token would verify any caller that
	// names that session — either would defeat the check rather than tighten it.
	if request.SessionID == "" || request.Token == "" {
		return libhttp.WrapWithDetails(
			errors.New(ctx, "session_id and token are both required"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{
				"session_id_present": request.SessionID != "",
				"token_present":      request.Token != "",
			},
		)
	}
	registry.Register(request.SessionID, request.Token)
	return libhttp.SendJSONResponse(
		ctx,
		resp,
		map[string]any{"status": "registered"},
		http.StatusOK,
	)
}
