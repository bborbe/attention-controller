// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewAttentionAttemptGetHandler creates an HTTP handler that answers "did this
// item's answer reach the session?" in one query.
//
// It returns the DERIVED status, never the raw record. `never_attempted` and
// `pre_trail_unknown` are stored nowhere, and a caller should not have to know
// the epoch rule to read an answer's fate.
func NewAttentionAttemptGetHandler(store pkg.AttentionStore) http.Handler {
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
				report, err := store.Delivery(ctx, itemID)
				if err != nil {
					return wrapAttemptError(ctx, err, itemID)
				}
				if err := libhttp.SendJSONResponse(ctx, resp, report, http.StatusOK); err != nil {
					return errors.Wrap(ctx, err, "send response failed")
				}
				return nil
			},
		),
	)
}

// NewAttentionAttemptRecordHandler creates an HTTP handler the attempting arm
// calls to record what it observed.
//
// ⚠️ The caller is the arm that ATTEMPTS delivery, never the arm that records
// the answer. The answering script resolves a target and delivers nothing, so
// a caller that posted here at answer time would make every answer read as
// attempted — which is the defect this record exists to close.
func NewAttentionAttemptRecordHandler(store pkg.AttentionStore) http.Handler {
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
				var request attemptRecordRequest
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
					return libhttp.WrapWithDetails(
						errors.Wrap(ctx, err, "decode request failed"),
						libhttp.ErrorCodeValidation,
						http.StatusBadRequest,
						map[string]any{"reason": "request body is not valid JSON"},
					)
				}
				if request.Carrier == "" {
					return libhttp.WrapWithDetails(
						errors.New(ctx, "carrier is empty"),
						libhttp.ErrorCodeValidation,
						http.StatusBadRequest,
						map[string]any{
							"reason": "carrier is required and must name the arm that attempted delivery",
						},
					)
				}
				// Validated here as well as in the store, so a caller learns its
				// outcome is rejected from the response rather than from a record
				// it cannot read back.
				if err := request.Outcome.Validate(ctx); err != nil {
					return libhttp.WrapWithDetails(
						errors.Wrap(ctx, err, "invalid outcome"),
						libhttp.ErrorCodeValidation,
						http.StatusBadRequest,
						map[string]any{
							"reason": "outcome must be one of delivered, failed, held",
						},
					)
				}
				attempt, err := recordAttemptForRequest(ctx, store, itemID, request)
				if err != nil {
					return wrapAttemptError(ctx, err, itemID)
				}
				// Confirm the compare-and-set was enforced, so a helper talking to an
				// older board (which ignores expected_answered_at) can tell the two
				// apart and fail closed.
				if request.ExpectedAnsweredAt != nil {
					resp.Header().Set(pkg.ConditionalReceiptHeader, pkg.ConditionalReceiptHonored)
				}
				if err := libhttp.SendJSONResponse(ctx, resp, attempt, http.StatusOK); err != nil {
					return errors.Wrap(ctx, err, "send response failed")
				}
				return nil
			},
		),
	)
}

// attemptRecordRequest is the body of an attempt-record POST.
type attemptRecordRequest struct {
	Carrier       string              `json:"carrier"`
	Outcome       pkg.DeliveryOutcome `json:"outcome"`
	Reason        string              `json:"reason"`
	TargetSession string              `json:"target_session"`
	// ExecutedBy is the session that consumed the answer when it is not the one
	// that asked. Omitted by every pane-typing arm, and ignored by a board that
	// predates it — which is safe: the target is still the asker, so an older
	// board records the correct delivery and only loses the executor annotation.
	ExecutedBy string `json:"executed_by"`
	// ExpectedAnsweredAt, when set, binds the receipt to the answer the caller
	// read. A card reopened since then refuses it with ErrAnswerSuperseded rather
	// than settling a stale answer.
	ExpectedAnsweredAt *libtime.DateTime `json:"expected_answered_at"`
}

// recordAttemptForRequest writes the receipt, using the conditional write when
// the caller named the answer it read.
func recordAttemptForRequest(
	ctx context.Context,
	store pkg.AttentionStore,
	itemID pkg.ItemID,
	request attemptRecordRequest,
) (*pkg.DeliveryAttempt, error) {
	// ⚠️ The store refuses a `failed` attempt with no reason, but an external arm
	// that omits one must not lose its failure record: the item would then read
	// `never_attempted`, hiding the failure entirely. Name the carrier instead, so
	// the board points at the arm that has to start saying why — the supervisor's
	// message delivery posts `failed` with no reason (2026-12-07).
	if request.Outcome == pkg.FailedOutcome && strings.TrimSpace(request.Reason) == "" {
		request.Reason = "carrier " + request.Carrier + " reported failed without a reason"
	}
	// ⚠️ ONE call for both paths, with a nil expectedAnsweredAt meaning "no
	// compare-and-set" — the store treats the two identically. Branching on it
	// here used to send the unconditional case through RecordAttemptWithReason,
	// which carries no executor, so an arm that posted `executed_by` without
	// binding it to an answer had the field silently dropped. A field the route
	// accepts must never be dropped in silence: an absent `executed_by` means
	// "nobody acted beyond the asker", and a lost one reads exactly the same.
	return store.RecordAttemptForAnswerWithExecutor(
		ctx,
		itemID,
		request.Carrier,
		request.Outcome,
		request.Reason,
		request.TargetSession,
		request.ExecutedBy,
		request.ExpectedAnsweredAt,
	)
}

// wrapAttemptError maps the store's failures onto distinct responses, so a
// caller can tell a missing item from a rejected declaration.
func wrapAttemptError(ctx context.Context, err error, itemID pkg.ItemID) error {
	if errors.Is(err, pkg.ErrItemNotFound) {
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "attempt failed"),
			libhttp.ErrorCodeNotFound,
			http.StatusNotFound,
			map[string]any{"item_id": itemID.String()},
		)
	}
	// ⚠️ A superseded receipt is a CONFLICT, not a malformed body: the caller's
	// request was well-formed, but the answer it named is gone. It must not retry.
	if errors.Is(err, pkg.ErrAnswerSuperseded) {
		details := map[string]any{"item_id": itemID.String()}
		// ⚠️ The attempt id is the refused write's OWN id, generated before the
		// guard. It is what lets the caller log which attempt lost, and it matches
		// the refusal record the attempt report carries — so a 409 and the trail
		// read back later name the same thing.
		if attemptID, ok := errors.DataFromError(err)["attempt_id"].(string); ok &&
			attemptID != "" {
			details["attempt_id"] = attemptID
		}
		return libhttp.WrapWithDetails(
			errors.Wrap(ctx, err, "attempt failed"),
			libhttp.ErrorCodeValidation,
			http.StatusConflict,
			details,
		)
	}
	return libhttp.WrapWithDetails(
		errors.Wrap(ctx, err, "attempt failed"),
		libhttp.ErrorCodeValidation,
		http.StatusBadRequest,
		map[string]any{"item_id": itemID.String()},
	)
}
