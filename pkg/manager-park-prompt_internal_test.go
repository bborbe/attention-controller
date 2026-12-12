// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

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

	Describe("managerPendingPrompt", func() {
		It("names an AskUserQuestion's question and no option lines", func() {
			// ⚠️ Inverted 2026-12-12. The card carries no answer control, so the
			// numbered option lines read as a menu the operator cannot click.
			text := managerPendingPrompt(PendingToolInput{Name: "AskUserQuestion", Input: askInput})

			Expect(text).To(Equal("Question: Which fix ships first?"))
			Expect(text).NotTo(ContainSubstring("1. Hook (Recommended)"))
		})

		It("names a permission park's tool and command", func() {
			text := managerPendingPrompt(PendingToolInput{
				Name:  "Bash",
				Input: json.RawMessage(`{"command":"git push origin fix/x","description":"push"}`),
			})

			Expect(text).To(Equal("Pending: Bash\ngit push origin fix/x"))
		})

		It("names the tool when the input does not decode", func() {
			text := managerPendingPrompt(
				PendingToolInput{Name: "Edit", Input: json.RawMessage(`[]`)},
			)

			Expect(text).To(Equal("Pending: Edit"))
		})

		It("bounds a pathological input", func() {
			long := make([]byte, 0, 5000)
			for range 5000 {
				long = append(long, 'x')
			}
			input, err := json.Marshal(map[string]string{"command": string(long)})
			Expect(err).To(BeNil())

			text := managerPendingPrompt(PendingToolInput{Name: "Bash", Input: input})

			Expect([]rune(text)).To(HaveLen(managerPendingPromptMax + 1))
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
						Prompt: "Question: Which fix ships first?",
					}},
					Open:     &ManagerOpenView{},
					Answered: &ManagerAnswerView{},
					Reasons:  map[string]string{"4046cac2": reason},
				})

				Expect(requests).To(HaveLen(1))
				Expect(requests[0].AnswerMechanism).To(Equal(AckAnswerMechanism))
				Expect(string(requests[0].Payload)).To(ContainSubstring("Which fix ships first?"))
				// The card must not read as answerable: no numbered option lines.
				Expect(string(requests[0].Payload)).NotTo(ContainSubstring("1. Hook (Recommended)"))
			})
		}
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
