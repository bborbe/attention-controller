// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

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
