// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// Internal specs for the reconciler's record-question arm: a session record's
// open question that the transcript proves over wakes the board so its record
// card leaves even when no store item exists to close.

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("questionReconcileJob record questions", func() {
	var ctx context.Context
	var store *recordingReconcileStore
	var records SessionRecordStore
	var clock libtime.CurrentDateTime
	var window libtime.Duration
	var notifier AttentionChangeNotifier

	const sessionID = "22222222-2222-4222-8222-222222222222"

	BeforeEach(func() {
		ctx = context.Background()
		store = &recordingReconcileStore{}
		clock = libtime.NewCurrentDateTime()
		window = libtime.Duration(60 * time.Second)
		notifier = NewAttentionChangeNotifier()
		records = NewSessionRecordStore(
			tempRecordDir(),
			clock,
			libtime.Duration(time.Hour),
			NewAttentionChangeNotifier(),
		)
	})

	job := func(checker QuestionEndedChecker) *questionReconcileJob {
		return &questionReconcileJob{
			store:         store,
			records:       records,
			projector:     NewSessionRecordProjector(clock, window),
			questionEnded: checker,
			clock:         clock,
			interval:      QuestionReconcileDefaultInterval,
			grace:         window,
			notifier:      notifier,
		}
	}

	// choiceRecord writes an operator-routed session record whose open question
	// is a choice prompt with the given text and open time.
	choiceRecord := func(questionID, text, openedAt string) {
		parsed, err := time.Parse(time.RFC3339, openedAt)
		Expect(err).To(BeNil())
		opened := libtime.DateTime(parsed)
		_, err = records.WriteObserved(ctx, SessionRecord{
			SessionID:   sessionID,
			Role:        WorkerSessionRecordRole,
			Owner:       "operator",
			SessionType: TabSessionRecordSessionType,
			Activity:    BusySessionRecordActivity,
			Question: &SessionRecordQuestion{
				ID:       questionID,
				Kind:     ChoiceSessionRecordQuestionKind,
				Text:     text,
				Channel:  PaneSessionRecordQuestionChannel,
				OpenedAt: &opened,
			},
		})
		Expect(err).To(BeNil())
	}

	It("wakes the board when a record question's menu was cancelled", func() {
		checker := installSynthetic(
			sessionID,
			`{"type": "assistant", "timestamp": "2026-11-03T14:10:00.000Z", "message": {"content": [{"type": "tool_use", "id": "toolu_syn_01", "name": "AskUserQuestion", "input": {"questions": [{"question": "Pick a color?", "header": "Color", "multiSelect": false, "options": [{"label": "Red", "description": "Red"}]}]}}]}}`+"\n"+
				`{"type": "user", "timestamp": "2026-11-03T14:10:00.195Z", "message": {"content": [{"type": "tool_result", "tool_use_id": "toolu_syn_01", "is_error": true, "content": "The user doesn't want to proceed with this tool use."}]}}`+"\n",
			true,
		)
		choiceRecord("q-cancelled", "Pick a color?", "2026-11-03T14:10:01Z")

		before := notifier.Generation()
		job(checker).cycle(ctx)

		Expect(notifier.Generation()).To(Equal(before+1),
			"the record card's question ended, so the board must re-read and drop it")
	})

	It("wakes once per record question, not every cycle", func() {
		checker := installSynthetic(
			sessionID,
			`{"type": "assistant", "timestamp": "2026-11-03T14:10:00.000Z", "message": {"content": [{"type": "tool_use", "id": "toolu_syn_01", "name": "AskUserQuestion", "input": {"questions": [{"question": "Pick a color?", "header": "Color", "multiSelect": false, "options": [{"label": "Red", "description": "Red"}]}]}}]}}`+"\n"+
				`{"type": "user", "timestamp": "2026-11-03T14:10:00.195Z", "message": {"content": [{"type": "tool_result", "tool_use_id": "toolu_syn_01", "is_error": true, "content": "The user doesn't want to proceed with this tool use."}]}}`+"\n",
			true,
		)
		choiceRecord("q-cancelled", "Pick a color?", "2026-11-03T14:10:01Z")

		j := job(checker)
		j.cycle(ctx)
		j.cycle(ctx)

		Expect(notifier.Generation()).To(Equal(uint64(1)),
			"the record keeps its question open until the next question, so one wake is enough")
	})

	It("does not wake the board for a still-open record question", func() {
		checker := installSynthetic(
			sessionID,
			`{"type": "assistant", "timestamp": "2026-11-03T14:40:00.000Z", "message": {"content": [{"type": "tool_use", "id": "toolu_syn_open", "name": "AskUserQuestion", "input": {"questions": [{"question": "Pick a color?", "header": "Color", "multiSelect": false, "options": [{"label": "Red", "description": "Red"}]}]}}]}}`+"\n",
			true,
		)
		choiceRecord("q-open", "Pick a color?", "2026-11-03T14:40:01Z")

		job(checker).cycle(ctx)

		Expect(notifier.Generation()).To(Equal(uint64(0)),
			"an open question must stay on the board")
	})

	It("does not wake the board for a record question with an empty id", func() {
		// The text-and-time join would find the ended menu, but with no question
		// id the record cannot be tied to that tool_result — the card stays.
		checker := installSynthetic(
			sessionID,
			`{"type": "assistant", "timestamp": "2026-11-03T14:10:00.000Z", "message": {"content": [{"type": "tool_use", "id": "toolu_syn_01", "name": "AskUserQuestion", "input": {"questions": [{"question": "Pick a color?", "header": "Color", "multiSelect": false, "options": [{"label": "Red", "description": "Red"}]}]}}]}}`+"\n"+
				`{"type": "user", "timestamp": "2026-11-03T14:10:00.195Z", "message": {"content": [{"type": "tool_result", "tool_use_id": "toolu_syn_01", "is_error": true, "content": "The user doesn't want to proceed with this tool use."}]}}`+"\n",
			true,
		)
		choiceRecord("", "Pick a color?", "2026-11-03T14:10:01Z")

		job(checker).cycle(ctx)

		Expect(notifier.Generation()).To(Equal(uint64(0)),
			"a question with no id cannot be tied to a tool_result and keeps its card")
	})

	It("does not wake the board when only the old session id reads dead", func() {
		// A session continued under a new id reads its old id as gone while the
		// question is still open: the session-gone arm is not evidence about THIS
		// question, so the card stays.
		checker := installSynthetic(
			sessionID,
			`{"type": "assistant", "timestamp": "2026-11-03T14:40:00.000Z", "message": {"content": [{"type": "tool_use", "id": "toolu_syn_open", "name": "AskUserQuestion", "input": {"questions": [{"question": "Pick a color?", "header": "Color", "multiSelect": false, "options": [{"label": "Red", "description": "Red"}]}]}}]}}`+"\n",
			false,
		)
		choiceRecord("q-open", "Pick a color?", "2026-11-03T14:40:01Z")

		job(checker).cycle(ctx)

		Expect(notifier.Generation()).To(Equal(uint64(0)),
			"an open question in a continued session stays on the board")
	})
})
