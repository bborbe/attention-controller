// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// parkPromptSessionRecordStore scripts the session record the transcript source
// reads the pending question's id from.
type parkPromptSessionRecordStore struct {
	record SessionRecord
	found  bool
}

func (s *parkPromptSessionRecordStore) WriteObserved(
	context.Context,
	SessionRecord,
) (SessionRecord, error) {
	return SessionRecord{}, nil
}

func (s *parkPromptSessionRecordStore) Get(
	context.Context,
	string,
) (SessionRecord, bool, error) {
	return s.record, s.found, nil
}

func (s *parkPromptSessionRecordStore) List(context.Context) (SessionRecords, error) {
	return nil, nil
}

// The park card names what the parked pane is waiting on, so the operator can
// decide from the board without opening the pane. Measured 2026-12-10: four
// goal managers' AskUserQuestion modals produced park cards that said only
// "parked on a prompt in its own pane".
var _ = Describe("manager park prompt", func() {
	askInput := json.RawMessage(`{"questions":[{"question":"Which fix ships first?",` +
		`"header":"Fix","multiSelect":false,"options":[` +
		`{"label":"Hook (Recommended)","description":"blocks the modal"},` +
		`{"label":"Card text","description":"names the question"}]}]}`)

	Describe("pendingToolInputFromTail", func() {
		It("returns the pending call's name and input", func() {
			tail := []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use",` +
				`"id":"tu-1","name":"AskUserQuestion","input":` + string(askInput) + `}]}}` + "\n")

			pending, ok := pendingToolInputFromTail(tail)

			Expect(ok).To(BeTrue())
			Expect(pending.Name).To(Equal("AskUserQuestion"))
			Expect(string(pending.Input)).To(Equal(string(askInput)))
		})

		It("clears the slot on the matching result and keeps a newer pending call", func() {
			tail := []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use",` +
				`"id":"tu-1","name":"Bash","input":{"command":"ls"}}]}}` + "\n" +
				`{"type":"assistant","message":{"content":[{"type":"tool_use",` +
				`"id":"tu-2","name":"AskUserQuestion","input":` + string(askInput) + `}]}}` + "\n" +
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-1"}]}}` + "\n")

			pending, ok := pendingToolInputFromTail(tail)

			Expect(ok).To(BeTrue())
			Expect(pending.Name).To(Equal("AskUserQuestion"))

			answered := append(tail, []byte(
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-2"}]}}`+"\n",
			)...)
			_, ok = pendingToolInputFromTail(answered)
			Expect(ok).To(BeFalse())
		})
	})

	Describe("managerPendingContent", func() {
		It("names the question alone when the board renders the labels as controls", func() {
			content := managerPendingContent(
				PendingToolInput{Name: "AskUserQuestion", Input: askInput},
			)

			Expect(content.Prompt).To(Equal("Question: Which fix ships first?"))
			Expect(content.Prompt).ToNot(ContainSubstring("1. Hook (Recommended)"))
			Expect(content.Prompt).ToNot(ContainSubstring("2. Card text"))
		})

		It("carries the option labels and the ask tool so the board can answer it", func() {
			content := managerPendingContent(
				PendingToolInput{Name: "AskUserQuestion", Input: askInput},
			)

			Expect(content.AskTool).To(Equal(AskUserQuestionTool))
			Expect(content.Options).To(HaveLen(2))
			Expect(content.Options[0].Label).To(Equal("Hook (Recommended)"))
			Expect(content.Options[1].Label).To(Equal("Card text"))
		})

		It("carries the cardinality of a multiSelect ask so the menu arm submits", func() {
			multi := json.RawMessage(`{"questions":[{"question":"Which?","multiSelect":true,` +
				`"options":[{"label":"A"},{"label":"B"}]}]}`)

			content := managerPendingContent(
				PendingToolInput{Name: "AskUserQuestion", Input: multi},
			)

			Expect(content.AskTool).To(Equal(AskUserQuestionTool))
			Expect(content.Options).To(HaveLen(2))
			Expect(content.Cardinality).To(Equal(MultipleAnswerCardinality))
		})

		It("leaves the cardinality empty for a single-pick ask", func() {
			content := managerPendingContent(
				PendingToolInput{Name: "AskUserQuestion", Input: askInput},
			)

			Expect(content.Cardinality).To(BeEmpty())
		})

		It("offers no options for a multi-question ask", func() {
			multi := json.RawMessage(`{"questions":[` +
				`{"question":"Q1","options":[{"label":"A"}]},` +
				`{"question":"Q2","options":[{"label":"B"}]}]}`)

			content := managerPendingContent(
				PendingToolInput{Name: "AskUserQuestion", Input: multi},
			)

			Expect(content.Prompt).To(ContainSubstring("Q1"))
			Expect(content.AskTool).To(BeEmpty())
			Expect(content.Options).To(BeEmpty())
			// No controls are offered here, so the numbered labels are the ONLY
			// rendering of the choices. A future change to the single-question
			// gate that strips them everywhere would leave this card with no
			// way to show what it is asking.
			Expect(content.Prompt).To(ContainSubstring("1. A"))
			Expect(content.Prompt).To(ContainSubstring("1. B"))
		})

		It("names a permission park's tool and command", func() {
			content := managerPendingContent(PendingToolInput{
				Name:  "Bash",
				Input: json.RawMessage(`{"command":"git push origin fix/x","description":"push"}`),
			})

			Expect(content.Prompt).To(Equal("Pending: Bash\ngit push origin fix/x"))
			Expect(content.AskTool).To(BeEmpty())
			Expect(content.Options).To(BeEmpty())
		})

		It("names the tool when the input does not decode", func() {
			content := managerPendingContent(
				PendingToolInput{Name: "Edit", Input: json.RawMessage(`[]`)},
			)

			Expect(content.Prompt).To(Equal("Pending: Edit"))
		})

		It("bounds a pathological input", func() {
			long := make([]byte, 0, 5000)
			for range 5000 {
				long = append(long, 'x')
			}
			input, err := json.Marshal(map[string]string{"command": string(long)})
			Expect(err).To(BeNil())

			content := managerPendingContent(PendingToolInput{Name: "Bash", Input: input})

			Expect([]rune(content.Prompt)).To(HaveLen(managerPendingPromptMax + 1))
		})
	})

	// The park card carries the same question id the hook card for the same
	// question carries, so the store can close the twin when one card is
	// answered — but only when the record's open question is provably the
	// pending AskUserQuestion (same session, exact question text).
	Describe("parkPrompt question id", func() {
		parkPrompt := func(record SessionRecord) managerParkContent {
			transcripts := &fakeTranscriptReader{
				pathBySess: map[string]string{"s1": "/tmp/s1.jsonl"},
				pendingToolInput: map[string]PendingToolInput{
					"s1": {Name: AskUserQuestionTool, Input: askInput},
				},
			}
			records := &parkPromptSessionRecordStore{record: record, found: true}
			source := &managerTranscriptSource{
				transcripts:    transcripts,
				sessionRecords: records,
			}
			return source.parkPrompt(
				context.Background(),
				"/tmp/s1.jsonl",
				"s1",
				ManagerGateGated,
				"registry:waiting",
				map[string]struct{}{},
			)
		}

		It("stamps the session record's open question id when the text matches exactly", func() {
			content := parkPrompt(SessionRecord{
				SessionID: "s1",
				Question: &SessionRecordQuestion{
					ID:   "question-1",
					Kind: ChoiceSessionRecordQuestionKind,
					Text: "Which fix ships first?",
				},
			})

			Expect(content.AskTool).To(Equal(AskUserQuestionTool))
			Expect(content.QuestionID).To(Equal("question-1"))
		})

		It("leaves the question id empty when the record's question text differs", func() {
			content := parkPrompt(SessionRecord{
				SessionID: "s1",
				Question: &SessionRecordQuestion{
					ID:   "question-1",
					Kind: ChoiceSessionRecordQuestionKind,
					Text: "A different question",
				},
			})

			Expect(content.AskTool).To(Equal(AskUserQuestionTool))
			Expect(content.QuestionID).To(BeEmpty(),
				"a wrong id would close a card of a different question")
		})

		It("leaves the question id empty when the record belongs to another session", func() {
			content := parkPrompt(SessionRecord{
				SessionID: "other-session",
				Question: &SessionRecordQuestion{
					ID:   "question-1",
					Kind: ChoiceSessionRecordQuestionKind,
					Text: "Which fix ships first?",
				},
			})

			Expect(content.AskTool).To(Equal(AskUserQuestionTool))
			Expect(content.QuestionID).To(BeEmpty())
		})

		It("leaves the question id empty when the record names no open question", func() {
			content := parkPrompt(SessionRecord{SessionID: "s1"})

			Expect(content.AskTool).To(Equal(AskUserQuestionTool))
			Expect(content.QuestionID).To(BeEmpty())
		})
	})

	Describe("ack park card payload", func() {
		for _, reason := range []string{"busy+parked-modal", "registry:waiting"} {
			It("carries the prompt for "+reason, func() {
				requests := managerRepostPlan(managerRepostInput{
					Parked: []string{"4046cac2"},
					Entries: map[string]managerTrackedEntry{"4046cac2": {
						FullID: "4046cac2-0000-0000-0000-000000000000",
						Label:  "goal manager",
						Prompt: "Question: Which fix ships first?\n1. Hook (Recommended)\n2. Card text",
					}},
					Open:     &ManagerOpenView{},
					Answered: &ManagerAnswerView{},
					Reasons:  map[string]string{"4046cac2": reason},
				})

				Expect(requests).To(HaveLen(1))
				Expect(requests[0].AnswerMechanism).To(Equal(AckAnswerMechanism))
				Expect(string(requests[0].Payload)).To(ContainSubstring("Which fix ships first?"))
				Expect(string(requests[0].Payload)).To(ContainSubstring("1. Hook (Recommended)"))
				Expect(string(requests[0].Payload)).To(ContainSubstring("2. Card text"))
			})
		}
	})

	// A question park is answerable from the board: the card carries the pending
	// question's own options and the ask tool the menu arm requires, and it
	// declares hook provenance so `MenuQuestionsOf` admits it.
	Describe("question park card", func() {
		It("renders a message card with the question's options and the ask tool", func() {
			requests := managerRepostPlan(managerRepostInput{
				Parked: []string{"4046cac2"},
				Entries: map[string]managerTrackedEntry{"4046cac2": {
					FullID:  "4046cac2-0000-0000-0000-000000000000",
					Label:   "goal manager",
					Prompt:  "Question: Which fix ships first?\n1. Hook (Recommended)\n2. Card text",
					AskTool: AskUserQuestionTool,
					Options: AnswerOptions{
						{Label: "Hook (Recommended)"},
						{Label: "Card text"},
					},
					QuestionID: "question-1",
				}},
				Open:     &ManagerOpenView{},
				Answered: &ManagerAnswerView{},
				Reasons:  map[string]string{"4046cac2": "busy+parked-modal"},
			})

			Expect(requests).To(HaveLen(1))
			Expect(requests[0].AnswerMechanism).To(Equal(MessageAnswerMechanism))
			Expect(requests[0].AskTool).To(Equal(AskUserQuestionTool))
			Expect(requests[0].Options).To(HaveLen(2))
			Expect(string(requests[0].Payload)).To(ContainSubstring("Which fix ships first?"))

			push := managerRepostPushRequest(requests[0], managerGateHistoryStart)
			Expect(push.ProvenanceClass).To(Equal(HookProvenanceClass))
			Expect(push.AskTool).To(Equal(AskUserQuestionTool))
			Expect(push.Options).To(HaveLen(2))
			Expect(push.AnswerMechanism).To(Equal(MessageAnswerMechanism))
			Expect(push.QuestionID).To(Equal("question-1"))
		})

		It("keeps the ack shape for a permission park under the same reason", func() {
			requests := managerRepostPlan(managerRepostInput{
				Parked: []string{"4046cac2"},
				Entries: map[string]managerTrackedEntry{"4046cac2": {
					FullID: "4046cac2-0000-0000-0000-000000000000",
					Label:  "goal manager",
					Prompt: "Pending: Bash\ngit push origin fix/x",
				}},
				Open:     &ManagerOpenView{},
				Answered: &ManagerAnswerView{},
				Reasons:  map[string]string{"4046cac2": "busy+parked-modal"},
			})

			Expect(requests).To(HaveLen(1))
			Expect(requests[0].AnswerMechanism).To(Equal(AckAnswerMechanism))
			Expect(requests[0].AskTool).To(BeEmpty())

			push := managerRepostPushRequest(requests[0], managerGateHistoryStart)
			Expect(push.ProvenanceClass).To(Equal(ExplicitProvenanceClass))
		})
	})

	// SC3 regression guard: the retract leg still closes a park card once its
	// session stops being parked.
	Describe("retract leg", func() {
		It("retracts the open park card of a tracked session that is no longer parked", func() {
			retracts := managerObserveRetracts(ManagerGateObserveInput{
				States: ManagerGateStates{{SessionID: "4046cac2-0000-0000-0000-000000000000"}},
				Open: &ManagerOpenView{
					ParkItems: map[string]ItemID{"park:4046cac2": "item-1"},
				},
			}, nil)

			Expect(retracts).To(HaveLen(1))
			Expect(retracts[0].ItemID).To(Equal(ItemID("item-1")))
		})
	})
})
