// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	stderrors "errors"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"

	"github.com/bborbe/attention-controller/pkg"
)

// wrapStoreAnswerError routes a store answer error to its response mapping,
// giving the question-ended refusal its own envelope.
func wrapStoreAnswerError(
	ctx context.Context,
	err error,
	itemID pkg.ItemID,
	store pkg.AttentionStore,
) error {
	if errors.Is(err, pkg.ErrQuestionEnded) {
		return wrapQuestionEndedAnswerError(ctx, err, itemID)
	}
	return wrapAnswerError(ctx, err, itemID, store)
}

// wrapQuestionEndedAnswerError maps an answer refused because its question
// already ended. The store closed the card failed_closed and recorded the
// refused attempt; the response names the close reason so the board can tell
// the operator the click was not delivered.
func wrapQuestionEndedAnswerError(ctx context.Context, err error, itemID pkg.ItemID) error {
	reason := ""
	var endedErr *pkg.QuestionEndedError
	if stderrors.As(err, &endedErr) {
		reason = endedErr.Reason.String()
	}
	return libhttp.WrapWithDetails(
		errors.Wrap(ctx, err, "answer failed"),
		pkg.ErrorCodeQuestionEnded,
		http.StatusConflict,
		map[string]any{
			"item_id":      itemID.String(),
			"reason":       reason,
			"close_reason": reason,
		},
	)
}
