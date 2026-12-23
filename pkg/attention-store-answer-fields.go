// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// answerIDFor returns the immutable answer id for this write: a fresh id for a
// fresh answer generation (a first answer, a re-answer of a parked
// awaiting_evidence card, or a re-answer after a reopen), or the stored id for
// the delivery arm's non-first write on an answered permission card.
//
// Extracted from Answer to keep that function inside the gocognit ceiling.
func (a *attentionStore) answerIDFor(
	ctx context.Context,
	item *Item,
	priorState State,
) (AnswerID, error) {
	if item.AnsweredAt != nil && priorState != AwaitingEvidenceState {
		return item.AnswerID, nil
	}
	generated, err := a.itemIDGenerator.Generate(ctx)
	if err != nil {
		return "", errors.Wrap(ctx, err, "generate answer id failed")
	}
	return AnswerID(generated), nil
}

// stampAnswerFields stamps the caller's answer onto the item inside the answer
// transaction and returns whether this was the first answer write.
//
// Extracted from Answer to keep that function inside the gocognit ceiling; the
// field order and every guard are unchanged.
func stampAnswerFields(
	item *Item,
	answeredBy string,
	resolvedBy string,
	decision Decision,
	answer *Answer,
	answers Answers,
	answeredClient *AnsweredClient,
	answerRoute AnswerRoute,
	priorState State,
	answerID AnswerID,
	now libtime.DateTime,
) bool {
	// A re-answer of a parked awaiting_evidence card is a FRESH answer
	// generation: it gets a new answered_at and a new pending-delivery entry,
	// like a first answer. The delivery arm's release write on an answered
	// permission card is not — it keeps the stored generation.
	firstWrite := item.AnsweredAt == nil || priorState == AwaitingEvidenceState
	if firstWrite {
		item.AnsweredAt = &now
		// ⚠️ The answer id belongs to the GENERATION, like AnsweredAt: a fresh
		// generation gets a new id, while a non-first write (the delivery arm's
		// release write) keeps the stored one.
		item.AnswerID = answerID
	}
	if firstWrite {
		item.AnsweredBy = answeredBy
	}
	// ⚠️ A fresh answer CLEARS the reopen's failure record. The card is being
	// answered again, so it is no longer `failed_returned` and the previous
	// failure's reason no longer describes it.
	item.AnswerDelivery = ""
	item.FailedAnswer = nil
	item.ResolvedBy = resolvedBy
	item.stampAnswerRoute(answerRoute)
	// ⚠️ A verdict already recorded on a `permission` item is the OPERATOR's and
	// is not overwritten by the arm's second write.
	if item.Decision == "" {
		item.Decision = decision
	}
	item.Answer = answer
	item.Answers = answers
	item.AnsweredClient = answeredClient
	return firstWrite
}
