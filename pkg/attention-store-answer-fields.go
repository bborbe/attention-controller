// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	libtime "github.com/bborbe/time"
)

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
	now libtime.DateTime,
) bool {
	// A re-answer of a parked awaiting_evidence card is a FRESH answer
	// generation: it gets a new answered_at and a new pending-delivery entry,
	// like a first answer. The delivery arm's release write on an answered
	// permission card is not — it keeps the stored generation.
	firstWrite := item.AnsweredAt == nil || priorState == AwaitingEvidenceState
	if firstWrite {
		item.AnsweredAt = &now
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
