// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// WithQuestionEndedChecker attaches the transcript evidence the store consults
// at answer time: when the question is already over, the answer is not
// delivered, the card closes failed_closed, and the attempt record carries the
// refusal.
func WithQuestionEndedChecker(checker QuestionEndedChecker) AttentionStoreOption {
	return questionEndedCheckerOption{checker: checker}
}

type questionEndedCheckerOption struct {
	checker QuestionEndedChecker
}

func (o questionEndedCheckerOption) applyAttentionStoreOption(store *attentionStore) {
	if store.questionEndedChecker == nil {
		store.questionEndedChecker = o.checker
	}
}

// questionEndedReasonAtAnswer runs the question-ended check before Answer
// accepts the write. It returns "" when no check is wired, the card is not an
// unanswered AskUserQuestion card, or the question is still open.
//
// Time-of-check/time-of-use: the transcript check runs BEFORE the answer
// transaction, so a question can end (or another arm can answer the card)
// between this read and the commit. That window is accepted rather than closed
// by a second check inside the transaction: the transaction's own
// answerTransitionAllowed guard refuses an already-answered or closed card
// (the second answer never overwrites the first), and a question that ends
// just after the check is handled by the existing delivery path (the arm sees
// the menu gone and records the failed/held outcome). A second transcript read
// inside the Bolt transaction would put file I/O and the scanner lock on the
// store's write path for a race whose worst case is one answer that the
// delivery arm reports as not delivered.
func (a *attentionStore) questionEndedReasonAtAnswer(
	ctx context.Context,
	itemID ItemID,
) CloseReason {
	if a.questionEndedChecker == nil {
		return ""
	}
	existing, err := a.Get(ctx, itemID)
	if err != nil || existing.State != OpenState || existing.AnsweredAt != nil ||
		existing.AskTool != AskUserQuestionTool {
		return ""
	}
	reason, ended := a.questionEndedChecker.QuestionEnded(ctx, *existing)
	if !ended {
		return ""
	}
	return reason
}

// finishAnsweredItem writes the post-answer delivery state: an already-ended
// question closes failed_closed with the refused attempt instead of queueing
// delivery. An answer still being delivered also settles any twin card for the
// same question: unanswered twins close as duplicates, and when a twin already
// holds an answer this card closes as the duplicate and starts no delivery
// (see closeDuplicateQuestionCards), so one question keeps one answer and never
// gets two deliveries. It returns a non-nil duplicateOf when this card closed as
// a duplicate, carrying the answer of the twin that counts.
func (a *attentionStore) finishAnsweredItem(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	now libtime.DateTime,
	firstWrite bool,
	questionEndedReason CloseReason,
) (*string, error) {
	if questionEndedReason != "" {
		return nil, a.applyQuestionEndedClose(
			ctx, tx, item, questionEndedReason, AnswerQuestionEndedCarrier, "", false,
		)
	}
	answeredElsewhere, twinAnswer, err := a.closeDuplicateQuestionCards(ctx, tx, *item, now)
	if err != nil {
		return nil, err
	}
	if answeredElsewhere {
		if err := a.closeDuplicateAnsweredItem(ctx, tx, item, now); err != nil {
			return nil, err
		}
		return &twinAnswer, nil
	}
	if err := a.writePendingDeliveryForAnswer(ctx, tx, *item, now, firstWrite); err != nil {
		return nil, err
	}
	return nil, nil
}
