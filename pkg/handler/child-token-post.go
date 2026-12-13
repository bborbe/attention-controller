// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
)

// SpawnerTokenHeader carries the credential the spawner presents when binding a
// token to a child.
//
// ⚠️ The binding IS the trust decision, so it must be authorised. Without this,
// any party that can reach the board listener — including a spawned child, the
// very party this feature authenticates — could bind its own token to another
// child's session id and then be recorded as verified for that child. The child
// identity would be self-asserted rather than proven.
const SpawnerTokenHeader = "X-Spawner-Token" //nolint:gosec // a header name, not a credential

// NewChildTokenPostHandler creates the handler a spawner calls to bind a token
// to the child session it just created.
//
// The spawner mints the token and registers the binding here, then passes both
// values to the child. The controller never mints it: the spawner is the only
// party that knows the child's session id at the moment the child exists, and a
// token minted anywhere else would have to be transported to the spawner before
// it could be used.
//
// An empty spawnerToken disables registration entirely rather than leaving it
// open — fail closed, because the failure mode of the open variant is a forged
// identity rather than a missing one.
func NewChildTokenPostHandler(registry *ChildTokenRegistry, spawnerToken string) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleChildTokenPost(ctx, resp, req, registry, spawnerToken)
			},
		),
	)
}

func handleChildTokenPost(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	registry *ChildTokenRegistry,
	spawnerToken string,
) error {
	if spawnerToken == "" {
		return libhttp.WrapWithDetails(
			errors.New(ctx, "child token registration is disabled"),
			libhttp.ErrorCodeValidation,
			http.StatusServiceUnavailable,
			map[string]any{"reason": "no spawner token is configured"},
		)
	}
	if subtle.ConstantTimeCompare(
		[]byte(req.Header.Get(SpawnerTokenHeader)),
		[]byte(spawnerToken),
	) != 1 {
		return libhttp.WrapWithDetails(
			errors.New(ctx, "spawner token does not match"),
			libhttp.ErrorCodeValidation,
			http.StatusUnauthorized,
			map[string]any{"reason": "registration requires the spawner token"},
		)
	}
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
	// A registration that cannot be persisted is a 500, not a success: the token
	// would verify in this process and vanish on the next restart, which is the
	// defect the bucket exists to remove.
	if err := registry.Register(ctx, request.SessionID, request.Token); err != nil {
		return libhttp.WrapWithCode(
			errors.Wrap(ctx, err, "register child token failed"),
			libhttp.ErrorCodeInternal,
			http.StatusInternalServerError,
		)
	}
	return libhttp.SendJSONResponse(
		ctx,
		resp,
		map[string]any{"status": "registered"},
		http.StatusOK,
	)
}
