// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/windows"
)

// claimTTL is how long a claim stays live without a release. It is the hook's
// own window plus its two graces (10 s each) — DERIVED from windows.Default, so
// a claim never outlives the wait it represents when the hook's deadline moves.
var claimTTL = windows.Default.TabHook() + 20*time.Second

// maxClaimTTL bounds a caller-supplied ttl so a claim cannot be parked for days.
const maxClaimTTL = time.Hour

// NewAttentionClaimHandler creates the handler that registers one live
// permission-answer invocation against an item.
//
// It is the hook's registration, and it is what lets the store bind a board
// answer to the invocation that is waiting: with a live claim the answer carries
// the claim's resolver, and an invocation-named answer that names no live claim
// is refused (see docs/permission-answer-path.md, including the claimless
// residual).
func NewAttentionClaimHandler(claims pkg.ClaimStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleAttentionClaim(ctx, resp, req, claims)
			},
		),
	)
}

func handleAttentionClaim(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	claims pkg.ClaimStore,
) error {
	itemID := pkg.ItemID(mux.Vars(req)["itemID"])
	if itemID == "" {
		return libhttp.WrapWithCode(
			errors.New(ctx, "itemID is empty"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
		)
	}
	var request struct {
		InvocationID string `json:"invocation_id"`
		ProducerID   string `json:"producer_id"`
		ExpectDigest string `json:"expect_digest"`
		// TTLSeconds bounds the claim. Optional: an omitted value uses the hook's
		// own window, which is the only caller this route has.
		TTLSeconds int `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "decode request failed"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "request body is not valid JSON"},
		)
	}
	if request.InvocationID == "" {
		return libhttp.WrapWithDetails(
			errors.New(ctx, "invocation_id is empty"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "invocation_id is required"},
		)
	}
	ttl := claimTTL
	if request.TTLSeconds > 0 {
		ttl = time.Duration(request.TTLSeconds) * time.Second
		if ttl > maxClaimTTL {
			ttl = maxClaimTTL
		}
	}
	now := libtime.NewCurrentDateTime().Now()
	claim, err := claims.Claim(ctx, pkg.Claim{
		ItemID:       itemID,
		InvocationID: request.InvocationID,
		ProducerID:   pkg.ProducerID(request.ProducerID),
		ExpectDigest: request.ExpectDigest,
		StartedAt:    now,
		ExpiresAt:    now.Add(libtime.Duration(ttl)),
	})
	if err != nil {
		if errors.Is(err, pkg.ErrClaimHeld) {
			return libhttp.WrapWithDetails(
				errors.Wrap(ctx, err, "claim failed"),
				libhttp.ErrorCodeValidation,
				http.StatusConflict,
				map[string]any{"reason": "another invocation already holds this item"},
			)
		}
		return errors.Wrap(ctx, err, "claim failed")
	}
	if err := libhttp.SendJSONResponse(ctx, resp, claim, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}

// NewAttentionClaimReleaseHandler creates the handler that ends a claim.
//
// Release is idempotent and owner-checked: releasing a claim another invocation
// holds is a no-op, because ending someone else's wait would leave their prompt
// unreleasable.
func NewAttentionClaimReleaseHandler(claims pkg.ClaimStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				itemID := pkg.ItemID(mux.Vars(req)["itemID"])
				if itemID == "" {
					return libhttp.WrapWithCode(
						errors.New(ctx, "itemID is empty"),
						libhttp.ErrorCodeValidation,
						http.StatusBadRequest,
					)
				}
				if err := claims.Release(ctx, itemID, req.URL.Query().Get("invocation_id")); err != nil {
					return errors.Wrap(ctx, err, "release claim failed")
				}
				resp.WriteHeader(http.StatusNoContent)
				return nil
			},
		),
	)
}
