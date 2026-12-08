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

// itemResponse is the single-item read: the stored item plus the two facts only
// a live claim can supply.
//
// ⚠️ Additive by EMBEDDING, never by rewriting: every field the item carries
// keeps its name and meaning, so a caller that predates these two reads exactly
// what it did before. They exist because the board is not the only arm that
// answers a `permission` card. The board reads `can_release`/`invocation_id`
// from its row and sends the invocation back, which is what binds the answer to
// the live claim; an arm reading the item alone had no way to name that
// invocation, so it posted its own session as `resolved_by` and the claim guard
// refused it `409` — measured 2026-12-06: 102 of 110 woken tier-manager gates
// closed unanswered, and a closed permission gate is a deny to the worker.
type itemResponse struct {
	pkg.Item
	// CanRelease reports that this card's answer can reach the prompt: it is an
	// open, unanswered `permission` card whose hook invocation is live.
	CanRelease bool `json:"can_release"`
	// InvocationID is the live hook invocation holding this card, and it is what
	// an answering arm sends back so the answer settles THIS prompt and never a
	// replacement. Empty when no claim is live.
	InvocationID string `json:"invocation_id"`
}

// NewAttentionGetHandler creates an HTTP handler that returns a single item by
// id, whatever its state.
//
// This is deliberately not the read path. `Read` answers "what should an arm
// render", which is open items only; this answers "what is this item's state",
// which is what a caller needs after a rejected transition and what the race
// loser needs when it reads back to report already-answered. Collapsing the two
// would either leak answered items into the render path or leave a transition's
// outcome unobservable.
func NewAttentionGetHandler(store pkg.AttentionStore, claims pkg.ClaimStore) http.Handler {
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
				item, err := store.Get(ctx, itemID)
				if err != nil {
					return wrapItemError(ctx, err, itemID, "get failed")
				}
				body := itemResponse{Item: *item}
				if claim := liveClaimFor(ctx, claims, item); claim != nil {
					body.CanRelease = true
					body.InvocationID = claim.InvocationID
				}
				if err := libhttp.SendJSONResponse(ctx, resp, body, http.StatusOK); err != nil {
					return errors.Wrap(ctx, err, "send response failed")
				}
				return nil
			},
		),
	)
}
