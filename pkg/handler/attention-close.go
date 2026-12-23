// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewAttentionCloseHandler creates an HTTP handler that applies open -> closed
// or answered -> closed.
//
// `closed` is terminal: reopening is a new item with a new item_id, not a state
// change, so an item's history is never rewritten. Closing an item that is
// already closed is rejected as an illegal transition rather than treated as a
// no-op, because the schema's table has no `closed -> closed` row.
func NewAttentionCloseHandler(store pkg.AttentionStore) http.Handler {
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
				// The body is optional, and an empty one is the shape every
				// caller of this route used before the field existed: a close
				// with no arm — a producer withdrawing its own item, or the
				// store on a producer-exit sweep — carries none. A body that is
				// present but malformed is still rejected.
				var request struct {
					// AnsweredBy names the arm that caused the close. It is
					// recorded on the open -> closed row only, so an `ack`
					// item acknowledged from the board reads back with
					// answered_by set and answered_at unset.
					AnsweredBy string `json:"answered_by"`
					// Automation is the page's own navigator.webdriver reading,
					// and it is the only member of the answered client the body
					// may carry: user_agent and remote_addr are read from the
					// request itself, so a body carrying either has nowhere to
					// land and is ignored rather than honoured.
					//
					// It is a pointer so an omitted hint is absent rather than a
					// positive claim that the client was not automated. Optional,
					// exactly as AnsweredBy is.
					Automation *bool `json:"automation"`
					// Reason names the close path. The route accepts ONLY the
					// fixed wrapper reason `worker_exited`; every other value
					// (unknown or another legal reason) is refused, so an HTTP
					// caller cannot bypass the manager-tier or liveness guards
					// by naming e.g. `question_closed`. When absent the route
					// keeps its original arm-less Close, so an old caller is
					// unchanged.
					Reason string `json:"reason"`
				}
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil &&
					!errors.Is(err, io.EOF) {
					return libhttp.WrapWithDetails(
						errors.Wrap(ctx, err, "decode request failed"),
						libhttp.ErrorCodeValidation,
						http.StatusBadRequest,
						map[string]any{"reason": "request body is not valid JSON"},
					)
				}
				// A reason-bearing close goes through CloseWithReason (idempotent,
				// arm-less, validated); an empty body keeps the original Close
				// shape every caller used before the field existed.
				var item *pkg.Item
				var err error
				if request.Reason != "" {
					if pkg.CloseReason(request.Reason) != pkg.WorkerExitedCloseReason {
						return libhttp.WrapWithDetails(
							errors.Errorf(
								ctx,
								"close reason %q is not accepted by the close route",
								request.Reason,
							),
							libhttp.ErrorCodeValidation,
							http.StatusConflict,
							map[string]any{"item_id": itemID.String()},
						)
					}
					item, err = store.CloseWithReason(ctx, itemID, pkg.CloseReason(request.Reason))
					if err == nil && item == nil {
						// CloseWithReason is idempotent: an already-closed card
						// returns no item. Answer with the stored record so the
						// caller reads the closed card rather than null.
						item, err = store.Get(ctx, itemID)
					}
				} else {
					// Composed here rather than accepted from the body, for the
					// same reason the answer route composes it: the two derived
					// members come from the request itself. The store writes it on
					// the arm-caused open -> closed row only.
					item, err = store.Close(
						ctx,
						itemID,
						request.AnsweredBy,
						answeredClientFromRequest(req, request.Automation),
					)
				}
				if err != nil {
					return wrapItemError(ctx, err, itemID, "close failed")
				}
				if err := libhttp.SendJSONResponse(ctx, resp, item, http.StatusOK); err != nil {
					return errors.Wrap(ctx, err, "send response failed")
				}
				return nil
			},
		),
	)
}

// wrapItemError maps the store's failures onto responses, so an illegal move, a
// missing item and an unavailable peer are distinguishable by the caller.
//
// ⚠️ `what` names the operation the CALLER asked for, and the caller is the only
// layer that knows it: this helper is reached from Get (attention-get.go,
// attention-jump.go) as well as from Close, and the store client beneath it
// cannot tell which one is calling. Hardcoding "close failed" here — which this
// did — put the word "close" into the body of a GET's error, and that mislabel
// is what let an earlier investigation read a GET's failure as "this store's own
// Close".
func wrapItemError(ctx context.Context, err error, itemID pkg.ItemID, what string) error {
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
	case errors.Is(err, pkg.ErrPermissionCloseWithoutDecision):
		return wrapItemResponse(
			ctx,
			err,
			what,
			pkg.ErrorCodePermissionCloseWithoutDecision,
			http.StatusConflict,
			itemID,
		)
	case errors.Is(err, pkg.ErrOperatorTierLowerArm):
		// The card is open and operator-tier; the arm that named itself may not
		// settle it. The fix is to leave it to the operator, not to correct a
		// body — so this is not ErrorCodeValidation.
		return wrapItemResponse(
			ctx,
			err,
			what,
			pkg.ErrorCodeOperatorTierLowerArm,
			http.StatusConflict,
			itemID,
		)
	case errors.Is(err, pkg.ErrHeldCardCloseNeedsArm):
		// The card is open and holds an answer the delivery arm has not carried
		// yet. A caller that names its arm (the board's corner X names
		// `attention-board`) may still close it; a close naming no arm is a
		// producer-side clear, and it is refused rather than allowed to abandon
		// the answer silently.
		return wrapItemResponse(
			ctx, err, what, pkg.ErrorCodeHeldCardCloseNeedsArm, http.StatusConflict, itemID,
		)
	case errors.Is(err, pkg.ErrHeldCardNeverAttempted):
		// The card is open, holds an answer, and NO delivery arm has looked at it
		// yet. Naming an arm is not enough here: retiring it would abandon an
		// answer nothing has seen and `countLostAnswer` would count it as lost
		// from the trail's absence alone. The caller's fix is to wait for the
		// delivery arm's first record, not to correct a body.
		return wrapItemResponse(
			ctx, err, what, pkg.ErrorCodeHeldCardNeverAttempted, http.StatusConflict, itemID,
		)
	case errors.Is(err, pkg.ErrUnansweredQuestionClose):
		// The card is open, unanswered and carries options: it is a live question
		// put to the operator, and a non-operator arm may not retire it. The fix
		// is to leave it to the operator (or withdraw it naming no arm), not to
		// correct a body — so this is its own code, not ErrorCodeValidation.
		return wrapItemResponse(
			ctx, err, what, pkg.ErrorCodeUnansweredQuestionClose, http.StatusConflict, itemID,
		)
	case errors.Is(err, pkg.ErrParkCardCloseWhileParked):
		// The card reports a prompt in another session's pane. It closes when
		// that prompt resolves, so the fix is to answer in the pane.
		return wrapItemResponse(
			ctx, err, what, pkg.ErrorCodeParkCardCloseWhileParked, http.StatusConflict, itemID,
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

// wrapItemResponse composes one store-failure response. The close and flag
// routes both answer with the same `{error: {code, message, details}}` shape and
// differ only in the code and status, so the shape is built here once rather
// than repeated per case in both routes.
func wrapItemResponse(
	ctx context.Context,
	err error,
	what string,
	code string,
	status int,
	itemID pkg.ItemID,
) error {
	return libhttp.WrapWithDetails(
		errors.Wrap(ctx, err, what),
		code,
		status,
		map[string]any{"item_id": itemID.String()},
	)
}
