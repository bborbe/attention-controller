// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	"github.com/golang/glog"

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
//
// ⚠️ This is the ARMS' read, not the board's. It returns every OPEN item
// whatever its target — operator, fleet, or a `goal:`/`topic:` manager — so a
// consumer acting on the store sees the whole open set. It excludes `answered`
// items on purpose: an arm must not be offered a question that already has an
// answer. The operator board's population is NewAttentionBoardReadHandler
// (`GET /api/1.0/attention/board`); the two endpoints are not interchangeable
// and neither is "the board" on its own. See docs/attention-board.md.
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
				// ⚠️ The Stop-hook pointer route reads this endpoint and only
				// points at an item carrying `pointer_ready: true`.
				items = pkg.MarkPointerReady(items)
				if err := libhttp.SendJSONResponse(ctx, resp, items, http.StatusOK); err != nil {
					return errors.Wrap(ctx, err, "send response failed")
				}
				return nil
			},
		),
	)
}

// NewAttentionBoardReadHandler creates the handler the operator board page
// reads: the OPERATOR-TARGETED open items plus the answered records it renders
// dimmed, each with its server-derived render data.
//
// ⚠️ It is NOT the store's open set, and its name is the trap this contract
// exists to close. ReadBoard keeps open + answered but drops a synthetic probe
// and a re-raise whose twin was already answered; boardItemsOf then filters to
// operator-targeted rows. So this endpoint can carry FEWER open rows than
// NewAttentionReadHandler, which is the arms' read of every open item. It is
// also the ONLY population the SPA fetches: the page reads
// `GET /api/1.0/attention/board` and treats `GET /api/1.0/attention/stream` as
// a change signal to re-read it; it never reads `GET /api/1.0/attention`. See
// docs/attention-board.md.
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
	if options.vaultName != "" {
		vaultName = options.vaultName
	}
	// ⚠️ One cache per handler, and the handler is built once per process
	// (factory.CreateAttentionBoardReadHandler is called from
	// registerBoardRoutes), so every board read shares it. A row whose inputs
	// did not change is carried over instead of being rebuilt; the input is
	// compared on every read, so a changed item, session, provenance state or
	// answered card still rebuilds its row on the next read.
	cache := newBoardRowCache()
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
				var recordCards map[pkg.ItemID]recordCardInfo
				if options.records != nil && options.recordProjector != nil {
					recordItems, cards, recordErr := recordBoardItems(
						ctx, store, items, options.records, options.recordProjector,
						options.questionEnded,
					)
					if recordErr != nil {
						// An unreadable record store degrades to the attention
						// store's items rather than emptying the board.
						glog.Warningf("board session-record read failed: %v", recordErr)
					} else {
						items = recordItems
						recordCards = cards
					}
				}
				board := cache.itemsOfWithRecords(
					ctx,
					store,
					claims,
					provenance,
					items,
					recordCards,
					speakEnabled,
					vaultName,
					options.subjectLookup,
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
