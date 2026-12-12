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
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// NewAttentionReadHandler creates an HTTP handler that returns the items an arm
// should render.
//
// ⚠️ The read removes only EXPIRED items, and only as a side effect of the read.
// It used to be the read path's liveness half — an item whose session producer
// had exited and that the producer *asked* was omitted and removed — and that is
// gone: a dead liveness subject no longer removes anything, so a reaped session's
// question and its answer survive until `expires_at` passes. See [[Attention Item
// Schema]] § Expiry.
func NewAttentionReadHandler(store pkg.AttentionStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				items, err := store.Read(ctx)
				if err != nil {
					return libhttp.WrapWithCode(
						errors.Wrap(ctx, err, "read failed"),
						libhttp.ErrorCodeInternal,
						http.StatusInternalServerError,
					)
				}
				if err := libhttp.SendJSONResponse(ctx, resp, items, http.StatusOK); err != nil {
					return errors.Wrap(ctx, err, "send response failed")
				}
				return nil
			},
		),
	)
}

// NewAttentionBoardReadHandler creates the handler the board page reads: the
// open items plus the answered ones it renders as dimmed records. It is
// distinct from NewAttentionReadHandler, which returns only the open items an
// arm should act on — the board must show what was answered, an arm must not.
//
// Each entry is the item, flat, plus a `board` object carrying the render data
// the server-rendered page computed per row — the jump target, the uncovered
// marker, the navigation line, the timeline and the delivery outcome — built by
// boardItemsOf from the same row builder the page and the stream use. The
// provenance resolver, the speak flag and the vault directory are the page
// handler's own parameters, for the same reason.
//
// claims is the live-invocation store. It is what lets a permission card offer
// Allow/Deny only while a hook is actually waiting for the answer, so the board
// never shows a decision that cannot reach the pane.
func NewAttentionBoardReadHandler(
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
	provenance pkg.ProvenanceResolver,
	speakEnabled bool,
	vaultDir string,
	opts ...Option,
) http.Handler {
	options := applyOptions(opts)
	vaultName := vaultNameFromDir(vaultDir)
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				items, err := store.ReadBoard(ctx)
				if err != nil {
					return libhttp.WrapWithCode(
						errors.Wrap(ctx, err, "read board failed"),
						libhttp.ErrorCodeInternal,
						http.StatusInternalServerError,
					)
				}
				board := boardItemsOf(
					ctx,
					store,
					claims,
					provenance,
					items,
					speakEnabled,
					vaultName,
					vaultDir,
					pkg.NewSessionPageIndex(ctx, options.pages),
				)
				// ⚠️ The degraded marker is set after the rows are built rather
				// than threaded through boardItemsOf: it is one value for the
				// whole response, and every row that carries a goal or topic link
				// is derived from the same snapshot.
				if vaultStale(options.pages, provenance) {
					for i := range board {
						board[i].Board.VaultStale = true
					}
				}
				if err := libhttp.SendJSONResponse(ctx, resp, board, http.StatusOK); err != nil {
					return errors.Wrap(ctx, err, "send response failed")
				}
				return nil
			},
		),
	)
}

// vaultStale reports whether the vault picture the board is built from is
// degraded, so every row can be marked rather than served as if current.
//
// ⚠️ It ORs two independent reads, and both are needed. The goal/topic snapshot
// can be stale while the task list is fresh, and the task list can be stale while
// the snapshot is fresh — one failing does not imply the other. The task index's
// bit is read by type assertion so a resolver without a vault (a mock, a
// host with no configured vault) reports fresh rather than needing a stub method.
func vaultStale(pages *vaultapi.Pages, provenance pkg.ProvenanceResolver) bool {
	if pages != nil && pages.Stale() {
		return true
	}
	if stale, ok := provenance.(interface{ VaultStale() bool }); ok {
		return stale.VaultStale()
	}
	return false
}
