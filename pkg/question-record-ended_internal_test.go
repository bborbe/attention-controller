// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("RecordQuestionEndedByTranscript", func() {
	const sessionID = "55555555-5555-4555-8555-555555555555"

	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	// endedTranscript is a transcript holding an AskUserQuestion call for
	// "Pick a color?" with its rejected tool_result — the menu is over.
	endedTranscript := func() QuestionEndedChecker {
		return installSynthetic(
			sessionID,
			`{"type": "assistant", "timestamp": "2026-11-03T14:10:00.000Z", "message": {"content": [{"type": "tool_use", "id": "toolu_syn_01", "name": "AskUserQuestion", "input": {"questions": [{"question": "Pick a color?", "header": "Color", "multiSelect": false, "options": [{"label": "Red", "description": "Red"}]}]}}]}}`+"\n"+
				`{"type": "user", "timestamp": "2026-11-03T14:10:00.195Z", "message": {"content": [{"type": "tool_result", "tool_use_id": "toolu_syn_01", "is_error": true, "content": "The user doesn't want to proceed with this tool use."}]}}`+"\n",
			true,
		)
	}

	choiceRead := func(questionID string) SessionRecordRead {
		opened, err := time.Parse(time.RFC3339, "2026-11-03T14:10:01Z")
		Expect(err).To(BeNil())
		openedAt := libtime.DateTime(opened)
		return SessionRecordRead{
			SessionRecord: SessionRecord{
				SessionID: sessionID,
				Role:      WorkerSessionRecordRole,
				Owner:     "operator",
				Question: &SessionRecordQuestion{
					ID:       questionID,
					Kind:     ChoiceSessionRecordQuestionKind,
					Text:     "Pick a color?",
					Channel:  PaneSessionRecordQuestionChannel,
					OpenedAt: &openedAt,
				},
			},
			Live: true,
		}
	}

	It("does not treat a record question with an empty id as ended", func() {
		// The text-and-time join would find the ended menu, but with no question id
		// the record cannot be tied to that tool_result — the card stays.
		Expect(RecordQuestionEndedByTranscript(ctx, endedTranscript(), choiceRead(""))).
			To(BeFalse())
	})

	It(
		"treats a record question with its own id as ended when the transcript has the result",
		func() {
			Expect(RecordQuestionEndedByTranscript(ctx, endedTranscript(), choiceRead("q-ended"))).
				To(BeTrue())
		},
	)
})
