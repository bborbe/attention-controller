// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
)

// NewAttentionRetryDeliveryHandler creates the handler for
// POST /api/1.0/attention/<item-id>/retry-delivery.
//
// It re-evaluates the session and resets the retry schedule for the current
// answer generation — it never re-posts the answer, never records a second
// answer, and never writes `answer`, `answered_at` or `decision`. wake, when
// non-nil, asks the delivery arm to run a cycle now; a nil wake is allowed
// because the store write itself notifies the arm and the next sweep delivers.
func NewAttentionRetryDeliveryHandler(
	store pkg.AttentionStore,
	wake func(),
	now libtime.CurrentDateTimeGetter,
) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				return handleAttentionRetryDelivery(ctx, resp, req, store, wake, now)
			},
		),
	)
}

func handleAttentionRetryDelivery(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
	store pkg.AttentionStore,
	wake func(),
	nowGetter libtime.CurrentDateTimeGetter,
) error {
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
		if errors.Is(err, pkg.ErrItemNotFound) {
			return libhttp.WrapWithCode(
				err, libhttp.ErrorCodeNotFound, http.StatusNotFound,
			)
		}
		return errors.Wrap(ctx, err, "get item failed")
	}
	if item.AnsweredAt == nil {
		return retryRefusal(ctx, "item has no answer")
	}
	report, err := store.Delivery(ctx, itemID)
	if err != nil && !errors.Is(err, pkg.ErrItemNotFound) {
		return errors.Wrap(ctx, err, "read delivery failed")
	}
	if refusal := retryRefusalReason(item, report); refusal != "" {
		return retryRefusal(ctx, refusal)
	}
	pending, err := store.PendingDeliveryFor(ctx, itemID)
	if err != nil {
		return errors.Wrap(ctx, err, "read pending delivery failed")
	}
	if pending == nil {
		return retryRefusal(ctx, "no pending delivery for this item")
	}
	now := nowGetter.Now()
	if refusal := pendingRetryRefusalReason(item, pending, report, now); refusal != "" {
		return retryRefusal(ctx, refusal)
	}
	if err := store.SetPendingDeliveryWaiting(
		ctx, itemID, pkg.PendingReasonDelivering, "", &now,
	); err != nil {
		if errors.Is(err, pkg.ErrPendingDeliveryNotWaiting) {
			return retryRefusal(ctx, "pending delivery is no longer waiting")
		}
		return errors.Wrap(ctx, err, "reset pending delivery failed")
	}
	if wake != nil {
		wake()
	}
	if err := libhttp.SendJSONResponse(ctx, resp, item, http.StatusOK); err != nil {
		return errors.Wrap(ctx, err, "send response failed")
	}
	return nil
}

// reportForCurrentGeneration returns the delivery report only when it belongs
// to the item's CURRENT answer generation. A report attempted before the
// current answered_at (a reopen followed by a re-answer) describes an earlier
// answer and must not refuse a retry of this one.
func reportForCurrentGeneration(item *pkg.Item, report *pkg.DeliveryReport) *pkg.DeliveryReport {
	if report == nil {
		return nil
	}
	if item.AnsweredAt != nil && report.AttemptedAt != nil &&
		report.AttemptedAt.Time().Before(item.AnsweredAt.Time()) {
		return nil
	}
	return report
}

// retryRefusalReason returns a refusal reason when the item's delivery report
// shows a receipt, an uncertain submission, or a non-recoverable blocker.
func retryRefusalReason(item *pkg.Item, report *pkg.DeliveryReport) string {
	if item.AnswerDelivery == pkg.DeliveredAnswerDelivery ||
		item.AnswerDelivery == pkg.SentUnrecordedAnswerDelivery {
		return "answer already delivered or uncertain"
	}
	report = reportForCurrentGeneration(item, report)
	if report == nil {
		return ""
	}
	if report.Status == pkg.DeliveredStatus || report.Status == pkg.AcceptedStatus ||
		report.Accepted != nil {
		return "answer already has a receipt"
	}
	if report.Status == pkg.FailedStatus && !pkg.IsWaitingReason(report.Reason) {
		return "previous attempt ended on a non-recoverable blocker"
	}
	return ""
}

// pendingRetryRefusalReason returns a refusal reason when the pending-delivery
// record is not waiting on a recoverable blocker: expired, held, superseded.
func pendingRetryRefusalReason(
	item *pkg.Item,
	pending *pkg.PendingDelivery,
	report *pkg.DeliveryReport,
	now libtime.DateTime,
) string {
	if pending.Status == pkg.PendingExpiredBeforeDelivery {
		return "answer expired"
	}
	if pending.Status != pkg.PendingWaiting {
		return "pending delivery is not waiting"
	}
	// ⚠️ The deadline is checked directly, not only through the swept status:
	// the expiry sweep runs on the watcher tick, so a deadline that passed
	// between two ticks would otherwise get a 200 and a reset schedule for an
	// answer that can never be delivered.
	if pending.ExpiresAt != nil && !now.Time().Before(pending.ExpiresAt.Time()) {
		return "answer expired"
	}
	if pkg.TimeSensitiveAnswer(*item) && item.ExpiresAt != nil &&
		!now.Time().Before(item.ExpiresAt.Time()) {
		return "answer expired"
	}
	currentReport := reportForCurrentGeneration(item, report)
	if pending.ReasonCode == pkg.PendingReasonOperatorHold ||
		pending.ReasonCode == pkg.PendingReasonHoldUnverifiable ||
		(currentReport != nil && currentReport.Status == pkg.HeldStatus) {
		return "operator hold active"
	}
	// ⚠️ The durable reason code is checked too: a submission-uncertain entry
	// must be reconciled before any resend, even when the item's
	// answer_delivery marker is not set yet.
	if pending.ReasonCode == pkg.PendingReasonSubmissionUncertain {
		return "delivery confirmation pending — reconcile before resend"
	}
	if pending.AnsweredAt != nil && item.AnsweredAt != nil &&
		!pending.AnsweredAt.Time().Equal(item.AnsweredAt.Time()) {
		return "answer generation superseded"
	}
	return ""
}

// retryRefusal returns a 409 conflict with the refusal reason in the body.
func retryRefusal(ctx context.Context, reason string) error {
	return libhttp.WrapWithDetails(
		errors.New(ctx, reason),
		libhttp.ErrorCodeValidation,
		http.StatusConflict,
		map[string]any{"reason": reason},
	)
}
