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

// NewAttentionHideHandler creates an HTTP handler that takes an item off the
// operator's board without answering or closing it.
//
// The route takes no body: the store stamps HiddenAt from its own clock, so a
// caller-supplied time would be a claim rather than a fact. The write is a field
// write on an open item — the item stays open, answerable and closeable, and the
// park card it usually targets keeps suppressing its re-post. It is NOT a close
// and NOT a flag; see pkg.Hide.
func NewAttentionHideHandler(store pkg.AttentionStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleAttentionHide(ctx, resp, req, store)
			},
		),
	)
}

func handleAttentionHide(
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
	item, err := store.Hide(ctx, itemID)
	if err != nil {
		return wrapHideError(ctx, err, itemID, "hide failed")
	}
	if err := libhttp.SendJSONResponse(ctx, resp, item, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}

// NewAttentionUnhideHandler creates an HTTP handler that puts a hidden item back
// on the operator's board.
//
// The route takes no body, and unhiding is reversible and idempotent: an item
// that carries no stamp is already in the requested state, so the call succeeds
// as a no-op rather than refusing.
func NewAttentionUnhideHandler(store pkg.AttentionStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleAttentionUnhide(ctx, resp, req, store)
			},
		),
	)
}

func handleAttentionUnhide(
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
	item, err := store.Unhide(ctx, itemID)
	if err != nil {
		return wrapHideError(ctx, err, itemID, "unhide failed")
	}
	if err := libhttp.SendJSONResponse(ctx, resp, item, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}

// wrapHideError maps the store's hide and unhide failures onto responses, so a
// missing item and an item that left the queue are distinguishable by the caller.
//
// ⚠️ `what` names the operation the CALLER asked for, because this helper has
// two callers — hardcoding one verb here would put "hide failed" into the body
// of a failed unhide, the same mislabel wrapFlagError documents.
func wrapHideError(ctx context.Context, err error, itemID pkg.ItemID, what string) error {
	switch {
	case errors.Is(err, pkg.ErrItemNotFound):
		return wrapItemResponse(
			ctx,
			err,
			what,
			libhttp.ErrorCodeNotFound,
			http.StatusNotFound,
			itemID,
		)
	case errors.Is(err, pkg.ErrItemNotOpen):
		return wrapItemResponse(
			ctx,
			err,
			what,
			pkg.ErrorCodeItemNotOpen,
			http.StatusConflict,
			itemID,
		)
	default:
		return wrapItemResponse(
			ctx,
			err,
			what,
			libhttp.ErrorCodeValidation,
			http.StatusConflict,
			itemID,
		)
	}
}
