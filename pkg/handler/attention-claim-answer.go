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
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewAttentionClaimAnswerHandler creates the handler for
// POST /api/1.0/attention/<item-id>/claim-answer.
//
// It is the producer's claim on the item's current answer generation: a
// successful claim returns a lease token and the answer content, and the
// producer then consumes it through /consume-answer. It is distinct from the
// permission hook's live-invocation claim at /claim, which is unchanged.
func NewAttentionClaimAnswerHandler(store pkg.AttentionStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleAttentionClaimAnswer(ctx, resp, req, store)
			},
		),
	)
}

func handleAttentionClaimAnswer(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	store pkg.AttentionStore,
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
		AnswerID  pkg.AnswerID `json:"answer_id"`
		SessionID string       `json:"session_id"`
	}
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "decode request failed"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "request body is not valid JSON"},
		)
	}
	if request.AnswerID == "" {
		return libhttp.WrapWithDetails(
			errors.New(ctx, "answer_id is empty"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "answer_id is required"},
		)
	}
	if request.SessionID == "" {
		return libhttp.WrapWithDetails(
			errors.New(ctx, "session_id is empty"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "session_id is required"},
		)
	}
	// ⚠️ The grant carries the lease AND the answer content read in the same
	// store transaction. Reading the item again here in a second transaction
	// could pair a lease for generation G with the content of a revision G+1
	// committed in between.
	grant, err := store.ClaimAnswer(ctx, itemID, request.AnswerID, request.SessionID)
	if err != nil {
		return wrapClaimAnswerError(ctx, err, itemID)
	}
	body := struct {
		ItemID         pkg.ItemID        `json:"item_id"`
		AnswerID       pkg.AnswerID      `json:"answer_id"`
		SessionID      string            `json:"session_id"`
		ClaimToken     string            `json:"claim_token"`
		ClaimedAt      libtime.DateTime  `json:"claimed_at"`
		LeaseExpiresAt libtime.DateTime  `json:"lease_expires_at"`
		Answer         *pkg.Answer       `json:"answer,omitempty"`
		Answers        pkg.Answers       `json:"answers,omitempty"`
		Decision       pkg.Decision      `json:"decision,omitempty"`
		AnsweredAt     *libtime.DateTime `json:"answered_at,omitempty"`
	}{
		ItemID:         grant.Claim.ItemID,
		AnswerID:       grant.Claim.AnswerID,
		SessionID:      grant.Claim.SessionID,
		ClaimToken:     grant.Claim.ClaimToken,
		ClaimedAt:      grant.Claim.ClaimedAt,
		LeaseExpiresAt: grant.Claim.LeaseExpiresAt,
		Answer:         grant.Answer,
		Answers:        grant.Answers,
		Decision:       grant.Decision,
		AnsweredAt:     grant.AnsweredAt,
	}
	if err := libhttp.SendJSONResponse(ctx, resp, body, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}

// wrapClaimAnswerError maps the claim refusals to their HTTP status codes.
func wrapClaimAnswerError(ctx context.Context, err error, itemID pkg.ItemID) error {
	switch {
	case errors.Is(err, pkg.ErrItemNotFound):
		return libhttp.WrapWithCode(err, libhttp.ErrorCodeNotFound, http.StatusNotFound)
	case errors.Is(err, pkg.ErrAnswerNotFound),
		errors.Is(err, pkg.ErrAnswerSuperseded),
		errors.Is(err, pkg.ErrAnswerClaimHeld),
		errors.Is(err, pkg.ErrAnswerClaimSession):
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "claim answer failed"),
			libhttp.ErrorCodeValidation,
			http.StatusConflict,
			map[string]any{"reason": err.Error(), "item_id": string(itemID)},
		)
	default:
		return errors.Wrap(ctx, err, "claim answer failed")
	}
}
