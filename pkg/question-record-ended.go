// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// RecordQuestionEndedByTranscript reports whether a session record's open
// question is provably over by the transcript evidence: the session's transcript
// holds a tool_result for the AskUserQuestion call that raised it.
//
// ⚠️ It is the record-card sibling of the store reconciler's transcript arm.
// The board renders a card from the session record whenever the record still
// holds the question open, and the record's question is retired only by a hook
// event or a newer question — a menu cancelled, refused or timed out emits no
// hook event, so the record keeps it open until the next question. Without this
// check the card stays on the board with every click refused, long after the
// store item (if one was ever created) closed with question_cancelled.
//
// ⚠️ Only the transcript arm counts. The session-gone arm is NOT evidence about
// this question: a session continued under a new id reads its old id as gone
// while the question is still open and answerable, so a record card is omitted
// only on a tool_result for the question itself. An unreadable transcript, a
// record with no question id, or a nil checker proves nothing and keeps the card
// (the record card is also the safety net when no store item exists).
//
// ⚠️ An EMPTY question id fails open BEFORE any transcript lookup: the lookup
// would fall back to matching the question text and ask time, which proves a
// menu with that text ended — not that THIS question did. A record with no id
// cannot be tied to a tool_result, so its card stays.
func RecordQuestionEndedByTranscript(
	ctx context.Context,
	checker QuestionEndedChecker,
	read SessionRecordRead,
) bool {
	if checker == nil || read.Question == nil || !read.Question.IsOpen() {
		return false
	}
	if read.Question.ID == "" {
		return false
	}
	if read.Question.Kind != ChoiceSessionRecordQuestionKind {
		return false
	}
	reason, ended := checker.QuestionEnded(ctx, recordQuestionCheckItem(read))
	if !ended {
		return false
	}
	return reason != QuestionSessionEndedCloseReason
}

// recordQuestionCheckItem builds the question card the transcript check reads
// from a session record's open choice question. It carries the same fields the
// board's record card and the record-backing push carry — the question id, the
// question text and the ask time — plus the AskUserQuestion tool the check
// requires, so the text-and-time join finds the tool_use that raised the menu.
func recordQuestionCheckItem(read SessionRecordRead) Item {
	question := read.Question
	item := Item{
		ItemID:      ItemID(question.ID),
		QuestionID:  question.ID,
		ProducerID:  ProducerID(read.SessionID),
		LivenessRef: LivenessRef("session:" + read.SessionID),
		Payload:     Payload(question.Text),
		AskTool:     AskUserQuestionTool,
		State:       OpenState,
	}
	if question.OpenedAt != nil {
		askedAt := *question.OpenedAt
		item.AskedAt = &askedAt
	}
	return item
}
