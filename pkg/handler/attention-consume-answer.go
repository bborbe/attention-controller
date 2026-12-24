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
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewAttentionConsumeAnswerHandler creates the handler for
// POST /api/1.0/attention/<item-id>/consume-answer.
//
// It records the durable consumption receipt for the claimed answer and
// settles the card in one store transaction. A repeat with the same claim
// returns the previous receipt; a stale token, an expired lease, a missing
// claim or a superseded answer id is refused.
func NewAttentionConsumeAnswerHandler(store pkg.AttentionStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleAttentionConsumeAnswer(ctx, resp, req, store)
			},
		),
	)
}

func handleAttentionConsumeAnswer(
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
		AnswerID   pkg.AnswerID `json:"answer_id"`
		ClaimToken string       `json:"claim_token"`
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
	if request.ClaimToken == "" {
		return libhttp.WrapWithDetails(
			errors.New(ctx, "claim_token is empty"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
			map[string]any{"reason": "claim_token is required"},
		)
	}
	receipt, err := store.ConsumeAnswer(ctx, itemID, request.AnswerID, request.ClaimToken)
	if err != nil {
		return wrapConsumeAnswerError(ctx, err, itemID)
	}
	if err := libhttp.SendJSONResponse(ctx, resp, receipt, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}

// wrapConsumeAnswerError maps the consume refusals to their HTTP status codes.
func wrapConsumeAnswerError(ctx context.Context, err error, itemID pkg.ItemID) error {
	switch {
	case errors.Is(err, pkg.ErrItemNotFound):
		return libhttp.WrapWithCode(err, libhttp.ErrorCodeNotFound, http.StatusNotFound)
	case errors.Is(err, pkg.ErrAnswerNotFound),
		errors.Is(err, pkg.ErrAnswerSuperseded),
		errors.Is(err, pkg.ErrAnswerClaimMissing),
		errors.Is(err, pkg.ErrAnswerClaimMismatch),
		errors.Is(err, pkg.ErrAnswerClaimExpired):
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "consume answer failed"),
			libhttp.ErrorCodeValidation,
			http.StatusConflict,
			map[string]any{"reason": err.Error(), "item_id": string(itemID)},
		)
	default:
		return errors.Wrap(ctx, err, "consume answer failed")
	}
}
