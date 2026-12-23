// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Close reasons for question cards whose AskUserQuestion menu ended without a
// hook event (refusal, cancel, timeout) or whose session is gone.

const (
	// QuestionRefusedCloseReason is a question card whose AskUserQuestion call
	// was refused before display — a PreToolUse hook denied the menu.
	QuestionRefusedCloseReason CloseReason = "question_refused"
	// QuestionCancelledCloseReason is a question card whose AskUserQuestion menu
	// was interrupted or cancelled (Esc, Ctrl+C) before it was answered.
	QuestionCancelledCloseReason CloseReason = "question_cancelled"
	// QuestionTimedOutCloseReason is a question card whose gate timed out without
	// an answer.
	QuestionTimedOutCloseReason CloseReason = "question_timed_out"
	// QuestionAnsweredElsewhereCloseReason is a question card answered through
	// another channel (a manager or operator answer delivered via supervisor).
	QuestionAnsweredElsewhereCloseReason CloseReason = "question_answered_elsewhere"
	// QuestionSessionEndedCloseReason is a question card whose asking session is
	// positively gone (SessionEnd or a hard kill with no SessionEnd hook).
	QuestionSessionEndedCloseReason CloseReason = "question_session_ended"
	// QuestionEndedCloseReason is a question card whose question provably ended
	// without a recognisable outcome text.
	QuestionEndedCloseReason CloseReason = "question_ended"
)

func init() {
	AvailableCloseReasons = append(
		AvailableCloseReasons,
		QuestionRefusedCloseReason,
		QuestionCancelledCloseReason,
		QuestionTimedOutCloseReason,
		QuestionAnsweredElsewhereCloseReason,
		QuestionSessionEndedCloseReason,
		QuestionEndedCloseReason,
	)
}
