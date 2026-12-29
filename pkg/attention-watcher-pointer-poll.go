// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
)

// PointerPollCarrier names the delivered attempt the arm records when the
// session already read the answer through the Stop-hook pointer's
// `attention-ask poll <id>`: the poll's ANSWERED result in the transcript is
// the delivery proof for that route, so nothing is typed.
const PointerPollCarrier = "watcher:pointer-poll"

// settlePointerPoll settles a held answer on the transcript's poll ANSWERED
// result and reports whether it did — no typed copy follows.
//
// ⚠️ The session may already have READ this answer through the Stop-hook
// pointer's `attention-ask poll <id>`: the poll's ANSWERED result in the
// transcript is the delivery proof for that route (SC1). A typed copy would
// deliver an answer the session has already used (observed live: the session
// polled ANSWERED and the typed arm retried once the 2-minute claim lease
// lapsed).
func (j *attentionWatcherJob) settlePointerPoll(
	ctx context.Context,
	item Item,
	sessionID string,
) bool {
	if !j.pointerPollAnswered(item, sessionID) {
		return false
	}
	j.recordAttemptAs(ctx, item, PointerPollCarrier, DeliveredOutcome, "", sessionID)
	j.settleAnswer(ctx, item)
	if j.signaller != nil {
		j.signaller.Signal(ctx, sessionID, item)
	}
	j.clearPark(ctx, item)
	j.forget(item.ItemID)
	return true
}

// pointerPollAnswered reports whether the session's transcript already holds
// the Stop-hook pointer's poll ANSWERED result for this answer generation.
//
// ⚠️ The answer generation is the check: the poll result must be recorded at
// or after the card's answered_at, so a poll for an earlier answer cannot
// settle a reopened card. Without a transcript reader or an answer id the
// check stays off (the typed arm keeps its old path).
func (j *attentionWatcherJob) pointerPollAnswered(item Item, sessionID string) bool {
	if j.transcripts == nil || item.AnsweredAt == nil || item.AnswerID == "" {
		return false
	}
	// The poll ANSWERED result may sit in the transcript of a session that
	// continued the asker: the proof follows the `continued-in` chain.
	if reader, ok := j.transcripts.(continuationProofReader); ok {
		return reader.PollAnsweredAcrossContinuation(
			sessionID, item.ItemID.String(), item.AnsweredAt.Time(),
		)
	}
	reader, ok := j.transcripts.(pollAnsweredReader)
	if !ok {
		return false
	}
	return reader.PollAnswered(sessionID, item.ItemID.String(), item.AnsweredAt.Time())
}
