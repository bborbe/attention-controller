// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// menuQuestionsOf returns the card's menu question units.
func menuQuestionsOf(card Item) []MenuQuestion {
	questions, ok := MenuQuestionsOf(context.Background(), card)
	Expect(ok).To(BeTrue())
	return questions
}

// socketMultiQuestionItem builds an answered two-question menu card.
func socketMultiQuestionItem() Item {
	card := Item{
		ItemID:          "item-1",
		ProducerID:      "sid-1",
		ProvenanceClass: HookProvenanceClass,
		LivenessRef:     LivenessRef("session:sid-1"),
		Payload:         Payload("Pick a color?\nPick a size?"),
		AnswerMechanism: MessageAnswerMechanism,
		AskTool:         AskUserQuestionTool,
		Questions: Questions{
			{
				Tab:     "Color",
				Payload: "Pick a color?",
				Options: AnswerOptions{{Label: "red"}, {Label: "green"}},
			},
			{
				Tab:     "Size",
				Payload: "Pick a size?",
				Options: AnswerOptions{{Label: "small"}, {Label: "large"}},
			},
		},
	}
	card.Answers = Answers{
		{Question: "Color", Answer: Answer{Kind: OptionAnswerKind, Value: "green"}},
		{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
	}
	return card
}

var multiQuestionColorLines = []string{
	"  ← ☐ Color ☐ Size ✔ Submit →",
	"",
	"  Pick a color?",
	"  ❯ 1. red",
	"       Choose red",
	"    2. green",
	"       Choose green",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · enter to select · esc to cancel",
}

var multiQuestionSizeLines = []string{
	"  ← ✔ Color ☐ Size ✔ Submit →",
	"",
	"  Pick a size?",
	"  ❯ 1. small",
	"    2. large",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · enter to select · esc to cancel",
}

var multiQuestionReviewLines = []string{
	"  Review your answers",
	"  1. Color: green",
	"  2. Size: large",
	"  3. Submit answers",
	"  ↑/↓ to navigate · enter to confirm · esc to cancel",
}

var multiQuestionBareReviewLines = []string{
	"  Review your answers",
	"  1. Color: green",
	"  2. Size: large",
	"  ❯    Submit",
	"  ↑/↓ to navigate · enter to confirm · esc to cancel",
}

var multiQuestionSkippedReviewLines = []string{
	"  Review your answers",
	"  1. Color: (skipped)",
	"  2. Size: large",
	"  ❯    Submit",
	"  ↑/↓ to navigate · enter to confirm · esc to cancel",
}

// liveMultiQuestionColourLines is the Claude Code 2.1.358 screen for the
// first tab of a two-question menu: the strip carries no checkbox or arrow
// glyphs — "Ask" labels the dialog, the tabs are space-separated and the
// active tab is only reverse video.
var liveMultiQuestionColourLines = []string{
	"  Ask  Run2A   Run2B   Submit",
	"",
	"  TEST run 2 — pick a colour?",
	"  ❯ 1. TEST red",
	"       probe option",
	"    2. TEST green",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var liveMultiQuestionSizeLines = []string{
	"  Ask  Run2A   Run2B   Submit",
	"",
	"  TEST run 2 — pick a size?",
	"  ❯ 1. TEST small",
	"       probe option",
	"    2. TEST large",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var liveMultiQuestionSizeTickedLines = []string{
	"  Ask  Run2A ✔   Run2B   Submit",
	"",
	"  TEST run 2 — pick a size?",
	"  ❯ 1. TEST small",
	"       probe option",
	"    2. TEST large",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var liveMultiQuestionReviewLines = []string{
	"  Review your answers",
	"  1. Run2A: TEST green",
	"  2. Run2B: TEST large",
	"  3. Submit answers",
	"  ↑/↓ to navigate · enter to confirm · esc to cancel",
}

// socketLiveMultiQuestionItem builds an answered live-shape two-question card.
func socketLiveMultiQuestionItem() Item {
	card := Item{
		ItemID:          "item-1",
		ProducerID:      "sid-1",
		ProvenanceClass: HookProvenanceClass,
		LivenessRef:     LivenessRef("session:sid-1"),
		Payload:         Payload("TEST run 2 — pick a colour?\nTEST run 2 — pick a size?"),
		AnswerMechanism: MessageAnswerMechanism,
		AskTool:         AskUserQuestionTool,
		Questions: Questions{
			{
				Tab:     "Run2A",
				Payload: "TEST run 2 — pick a colour?",
				Options: AnswerOptions{{Label: "TEST red"}, {Label: "TEST green"}},
			},
			{
				Tab:     "Run2B",
				Payload: "TEST run 2 — pick a size?",
				Options: AnswerOptions{{Label: "TEST small"}, {Label: "TEST large"}},
			},
		},
	}
	card.Answers = Answers{
		{Question: "Run2A", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST green"}},
		{Question: "Run2B", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST large"}},
	}
	return card
}

// The live3* fixtures are the Claude Code 2.1.358 screens of a three-question
// menu (Run3A, Run3B single-select; "TEST Long Tab" multi-select) as captured
// from a real session, with the status bar and transcript lines removed.
var live3InitialLines = []string{
	"  Ask  Run3A   Run3B   TEST Long Tab   Submit",
	"",
	"  TEST run 3 — pick a colour?",
	"  ❯ 1. TEST red",
	"       probe option",
	"    2. TEST green",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3FirstTickedLines = []string{
	"  Ask  Run3A ✔   Run3B   TEST Long Tab   Submit",
	"",
	"  TEST run 3 — pick a size?",
	"  ❯ 1. TEST small",
	"       probe option",
	"    2. TEST large",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3SecondTickedLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab   Submit",
	"",
	"  TEST run 3 — pick toppings?",
	"  ❯ 1. [ ] TEST cheese",
	"       probe option",
	"    2. [ ] TEST ham",
	"       probe option",
	"    3. [ ] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"       Next",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel",
}

var live3ToggledLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  TEST run 3 — pick toppings?",
	"  ❯ 1. [✔] TEST cheese",
	"       probe option",
	"    2. [ ] TEST ham",
	"       probe option",
	"    3. [✔] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"       Next",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel",
}

var live3NextCursorLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  TEST run 3 — pick toppings?",
	"    1. [✔] TEST cheese",
	"       probe option",
	"    2. [ ] TEST ham",
	"       probe option",
	"    3. [✔] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"  ❯    Next",
	"",
	"  ↑/↓ to navigate · enter to confirm · esc to cancel",
}

var live3CommaToppingsLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab   Submit",
	"",
	"  TEST run 3 — pick toppings?",
	"  ❯ 1. [ ] TEST cheese, brie",
	"       probe option",
	"    2. [ ] TEST ham",
	"       probe option",
	"    3. [ ] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"       Next",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel",
}

var live3CommaToggledLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  TEST run 3 — pick toppings?",
	"  ❯ 1. [✔] TEST cheese, brie",
	"       probe option",
	"    2. [ ] TEST ham",
	"       probe option",
	"    3. [✔] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"       Next",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel",
}

var live3TwoCommaToppingsLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab   Submit",
	"",
	"  TEST run 3 — pick toppings?",
	"  ❯ 1. [ ] TEST cheese, brie",
	"       probe option",
	"    2. [ ] TEST ham, salami",
	"       probe option",
	"    3. [ ] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"       Next",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel",
}

var live3TwoCommaToggledLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  TEST run 3 — pick toppings?",
	"  ❯ 1. [✔] TEST cheese, brie",
	"       probe option",
	"    2. [✔] TEST ham, salami",
	"       probe option",
	"    3. [ ] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"       Next",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel",
}

var live3CommaColourLines = []string{
	"  Ask  Run3A   Run3B   TEST Long Tab   Submit",
	"",
	"  TEST run 3 — pick a colour?",
	"  ❯ 1. TEST red, blue",
	"       probe option",
	"    2. TEST green",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

// The live 2.1.358 review screen draws a multi-select label that contains a
// comma in double quotes (`"TEST cheese, brie", TEST olives`), while a
// single-select comma label is drawn as it is (`TEST red, blue`): measured
// live on a two-question menu (pkg test fixture live5ReviewLines).
var live3CommaReviewLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  Run3A:          TEST red, blue",
	"  Run3B:          TEST large",
	"  TEST Long Tab:  \"TEST cheese, brie\", TEST olives",
	"",
	"  ❯ 1. Submit answers",
	"    2. Cancel",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3TwoCommaReviewLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  Run3A:          TEST red, blue",
	"  Run3B:          TEST large",
	"  TEST Long Tab:  \"TEST cheese, brie\", \"TEST ham, salami\"",
	"",
	"  ❯ 1. Submit answers",
	"    2. Cancel",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3ExtraCommaReviewLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  Run3A:          TEST red, blue, TEST green",
	"  Run3B:          TEST large",
	"  TEST Long Tab:  \"TEST cheese, brie\", TEST olives",
	"",
	"  ❯ 1. Submit answers",
	"    2. Cancel",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3AnsweredColourLines = []string{
	"  Ask  Run3A ✔   Run3B   TEST Long Tab   Submit",
	"",
	"  TEST run 3 — pick a colour?",
	"    1. TEST red",
	"       probe option",
	"  ❯ 2. TEST green ✔",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3ForeignAnsweredLines = []string{
	"  Ask  Run3A ✔   Run3B   TEST Long Tab   Submit",
	"",
	"  TEST run 3 — pick a colour?",
	"  ❯ 1. TEST red ✔",
	"       probe option",
	"    2. TEST green",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3ReviewLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  Run3A:          TEST green",
	"  Run3B:          TEST large",
	"  TEST Long Tab:  TEST cheese, TEST olives",
	"",
	"  ❯ 1. Submit answers",
	"    2. Cancel",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3HalfReviewLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  Run3A:          TEST green",
	"  Run3B:          TEST small",
	"  TEST Long Tab:  TEST cheese, TEST olives",
	"",
	"  ❯ 1. Submit answers",
	"    2. Cancel",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3UnknownRowReviewLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  Run3A:          TEST green",
	"  Run3B:          TEST large",
	"  Run3X:          TEST red",
	"  TEST Long Tab:  TEST cheese, TEST olives",
	"",
	"  ❯ 1. Submit answers",
	"    2. Cancel",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

var live3OptionRowReviewLines = []string{
	"  Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit",
	"",
	"  Run3A:          TEST green",
	"  Run3B:          TEST large",
	"  TEST Long Tab:  TEST cheese, TEST olives",
	"",
	"  ❯ 1. TEST red",
	"    2. Submit answers",
	"    3. Cancel",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

// live5ReviewLines is the real review screen captured live from Claude Code
// 2.1.358 on 2026-12-29 for a two-question menu (Run5A single-select, "TEST
// Long Tab" multi-select): the single-select answer "TEST green, light" is
// drawn as it is, commas included, and the multi-select answer quotes the
// label that contains a comma ("TEST cheese, aged") while the plain label
// (TEST olives) stays unquoted.
var live5ReviewLines = []string{
	"  Ask  Run5A ✔   TEST Long Tab ✔   Submit",
	"",
	"  Run5A:          TEST green, light",
	"  TEST Long Tab:  \"TEST cheese, aged\", TEST olives",
	"",
	"  ❯ 1. Submit answers",
	"    2. Cancel",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

// live5ShadeLines is the real first screen captured live for the same menu
// (the option list draws the comma labels unquoted).
var live5ShadeLines = []string{
	"  Ask  Run5A   TEST Long Tab   Submit",
	"",
	"  TEST run 5 — pick a shade?",
	"  ❯ 1. TEST red, dark",
	"       probe option",
	"    2. TEST green, light",
	"       probe option",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
}

// live5TickedLines, live5ToppingsLines and live5ToggledLines follow the live
// layout for the tabs after the shade is picked (the question screens of the
// multi-select tab were not captured live; the option list is unquoted as
// measured on the shade screen).
var live5TickedLines = []string{
	"  Ask  Run5A ✔   TEST Long Tab   Submit",
	"",
	"  TEST run 5 — pick toppings?",
	"  ❯ 1. [ ] TEST cheese, aged",
	"       probe option",
	"    2. [ ] TEST ham",
	"       probe option",
	"    3. [ ] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"       Next",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel",
}

var live5ToggledLines = []string{
	"  Ask  Run5A ✔   TEST Long Tab ✔   Submit",
	"",
	"  TEST run 5 — pick toppings?",
	"  ❯ 1. [✔] TEST cheese, aged",
	"       probe option",
	"    2. [ ] TEST ham",
	"       probe option",
	"    3. [✔] TEST olives",
	"       probe option",
	"    4. [ ] Type something else",
	"       Next",
	"",
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel",
}

// socketLive5Item builds the Run 5 card: a single-select comma label and a
// multi-select answer whose first label contains a comma.
func socketLive5Item() Item {
	return Item{
		ItemID:          "item-1",
		ProducerID:      "sid-1",
		ProvenanceClass: HookProvenanceClass,
		LivenessRef:     LivenessRef("session:sid-1"),
		Payload: Payload(
			"TEST run 5 — pick a shade?\nTEST run 5 — pick toppings?",
		),
		AnswerMechanism: MessageAnswerMechanism,
		AskTool:         AskUserQuestionTool,
		Questions: Questions{
			{
				Tab:     "Run5A",
				Payload: "TEST run 5 — pick a shade?",
				Options: AnswerOptions{{Label: "TEST red, dark"}, {Label: "TEST green, light"}},
			},
			{
				Tab:         "TEST Long Tab",
				Payload:     "TEST run 5 — pick toppings?",
				Options:     AnswerOptions{{Label: "TEST cheese, aged"}, {Label: "TEST ham"}, {Label: "TEST olives"}},
				Cardinality: MultipleAnswerCardinality,
			},
		},
		Answers: Answers{
			{Question: "Run5A", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST green, light"}},
			{Question: "TEST Long Tab", Answer: Answer{Kind: OptionAnswerKind, Values: []string{"TEST cheese, aged", "TEST olives"}}},
		},
	}
}

// reviewLinesWithRow builds a live review screen whose multi-select row is
// row, for the Run 5 card.
func reviewLinesWithRow(row string) []string {
	return []string{
		"  Ask  Run5A ✔   TEST Long Tab ✔   Submit",
		"",
		"  Run5A:          TEST green, light",
		"  TEST Long Tab:  " + row,
		"",
		"  ❯ 1. Submit answers",
		"    2. Cancel",
		"",
		"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel",
	}
}

// socketLive3Item builds the answered three-question live-shape card.
func socketLive3Item() Item {
	card := Item{
		ItemID:          "item-1",
		ProducerID:      "sid-1",
		ProvenanceClass: HookProvenanceClass,
		LivenessRef:     LivenessRef("session:sid-1"),
		Payload: Payload(
			"TEST run 3 — pick a colour?\nTEST run 3 — pick a size?\nTEST run 3 — pick toppings?",
		),
		AnswerMechanism: MessageAnswerMechanism,
		AskTool:         AskUserQuestionTool,
		Questions: Questions{
			{
				Tab:     "Run3A",
				Payload: "TEST run 3 — pick a colour?",
				Options: AnswerOptions{{Label: "TEST red"}, {Label: "TEST green"}},
			},
			{
				Tab:     "Run3B",
				Payload: "TEST run 3 — pick a size?",
				Options: AnswerOptions{{Label: "TEST small"}, {Label: "TEST large"}},
			},
			{
				Tab:         "TEST Long Tab",
				Payload:     "TEST run 3 — pick toppings?",
				Options:     AnswerOptions{{Label: "TEST cheese"}, {Label: "TEST ham"}, {Label: "TEST olives"}},
				Cardinality: MultipleAnswerCardinality,
			},
		},
	}
	card.Answers = Answers{
		{Question: "Run3A", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST green"}},
		{Question: "Run3B", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST large"}},
		{Question: "TEST Long Tab", Answer: Answer{Kind: OptionAnswerKind, Values: []string{"TEST cheese", "TEST olives"}}},
	}
	return card
}

var _ = Describe("menuSocketDeliverer multi-question", func() {
	It("delivers every answered tab, submits the review screen once and closes the menu", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("menu closed"))
		Expect(sent).To(Equal([]string{"2", "2", "3"}))
	})

	It("tabs past a question the operator left unanswered", func() {
		card := socketMultiQuestionItem()
		card.Answers = Answers{
			{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionSkippedReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, _ := deliverer.Deliver(context.Background(), card, menuQuestionsOf(card))
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(sent).To(Equal([]string{"\t", "2", "\r"}))
	})

	It("tabs past an explicitly skipped question and submits the bare Submit row", func() {
		card := socketMultiQuestionItem()
		card.Answers = Answers{
			{Question: "Color", Answer: Answer{Kind: SkipAnswerKind}},
			{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionSkippedReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"\t", "2", "\r"}))
	})

	It("refuses a multi-question answer whose every question was left unanswered", func() {
		card := socketMultiQuestionItem()
		card.Answers = nil
		screens := []MenuScreen{ParseMenuScreen(multiQuestionColorLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("every question was skipped or left unanswered"))
		Expect(sent).To(BeEmpty())
	})

	It("toggles a multi-select tab's boxes and tabs out to the next question", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Cardinality = MultipleAnswerCardinality
		card.Questions[0].Options = AnswerOptions{
			{Label: "red"}, {Label: "green"}, {Label: "blue"},
		}
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Values: []string{"red", "blue"}},
		}
		colorLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. [ ] red",
			"    2. [ ] green",
			"    3. [ ] blue",
			"    4. [ ] Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		toggledLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		reviewLines := []string{
			"  Review your answers",
			"  1. Color: red, blue",
			"  2. Size: large",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(colorLines),
			ParseMenuScreen(toggledLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(reviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"1", "3", "\t", "2", "3"}))
	})

	It("never submits the review screen twice on a retry", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 4
		capturer.err = errors.New("capture after submit failed")

		_, first, _ := deliverer.Deliver(context.Background(), card, menuQuestionsOf(card))
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(Equal([]string{"2", "2", "3"}))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(second).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("menu closed after submit"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen showing another question and sends zero keys", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a colour?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu shows question"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen showing other options and sends zero keys", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. yellow",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu option 2"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen whose tab strip is not the card's tabs and sends zero keys", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  ← ☐ Color ☐ Shape ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("card has tabs"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen that does not show the card's answers", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  Review your answers",
			"  1. Color: red",
			"  2. Size: small",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("review screen does not show"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses when no menu is showing and sends zero keys", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{{Open: false, Lines: []string{"❯ "}}}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("shows no open menu"))
		Expect(sent).To(BeEmpty())
	})

	It("stops typing and names the answered tabs when the menu changes halfway", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a colour?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(other),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring(`already answered tabs "Color"`))
		Expect(sent).To(Equal([]string{"2"}))
	})

	It("retries when the menu stays on the answered tab instead of advancing", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionColorLines),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("still on it"))
		Expect(sent).To(Equal([]string{"2"}))
	})

	It("cleans only the current step's stray digit when the menu closes mid-flow", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			{Open: false, Lines: []string{"❯ 2"}},
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring(`stray "2" removed from the prompt`))
		Expect(sent).To(Equal([]string{"2", "2", "\x7f"}))
		_, err := os.Stat(filepath.Join(deliverer.stateDir, "sid-1.stray"))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("refuses a tab strip whose tab only contains the card's tab name", func() {
		card := socketMultiQuestionItem()
		lines := []string{
			"  ← ☐ Colorful ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("card has tabs"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a tab strip carrying an extra tab", func() {
		card := socketMultiQuestionItem()
		lines := []string{
			"  ← ☐ Color ☐ Size ☐ Extra ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("card has tabs"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen whose question text two card questions share", func() {
		card := socketMultiQuestionItem()
		card.Questions[1].Payload = "Pick a color?"
		lines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu shows question"))
		Expect(sent).To(BeEmpty())
	})

	It("sends the digit the verified screen draws, not the option's position", func() {
		card := socketMultiQuestionItem()
		colorLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 5. red",
			"    6. green",
			"    7. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(colorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"6", "2", "3"}))
	})

	It("stops before the next tab when the context is cancelled", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{ParseMenuScreen(multiQuestionColorLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, verdict, reason := deliverer.Deliver(ctx, card, menuQuestionsOf(card))
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("context cancelled"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen that only contains the answer label inside another word", func() {
		card := socketMultiQuestionItem()
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "red"},
		}
		other := []string{
			"  Review your answers",
			"  1. Color: colored",
			"  2. Size: large",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("review screen does not show"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a single-select question whose footer lacks the select hint", func() {
		card := socketMultiQuestionItem()
		lines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu footer is unexpected"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses an unkeyable answer on a later tab before typing on the first", func() {
		card := socketMultiQuestionItem()
		card.Answers[1] = QuestionAnswer{
			Question: "Size",
			Answer:   Answer{Kind: TextAnswerKind, Value: "huge"},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("Size"))
		Expect(reason).To(ContainSubstring("text"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses an option label a later tab does not offer before typing on the first", func() {
		card := socketMultiQuestionItem()
		card.Answers[1] = QuestionAnswer{
			Question: "Size",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "huge"},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("Size"))
		Expect(reason).To(ContainSubstring("huge"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen with the review title but a question footer", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Cardinality = MultipleAnswerCardinality
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Values: []string{"green"}},
		}
		lines := []string{
			"  Review your answers",
			"  Pick a color?",
			"  ❯ 1. [ ] red",
			"    2. [✔] green",
			"    3. Size: large",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(lines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("not the review screen's"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen whose answer matches only a footer word", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Options = AnswerOptions{{Label: "cancel"}, {Label: "green"}}
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "cancel"},
		}
		lines := []string{
			"  Review your answers",
			"  1. Color: (not shown)",
			"  2. Size: large",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(lines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("review screen does not show"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen that shows an answer for a skipped question", func() {
		card := socketMultiQuestionItem()
		card.Answers = Answers{
			{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionBareReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("skipped"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen whose answer row belongs to another question", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Options = AnswerOptions{{Label: "same"}, {Label: "green"}}
		card.Questions[1].Options = AnswerOptions{{Label: "same"}, {Label: "large"}}
		card.Answers = Answers{
			{Question: "Color", Answer: Answer{Kind: OptionAnswerKind, Value: "same"}},
			{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "same"}},
		}
		lines := []string{
			"  Review your answers",
			"  1. Color: green",
			"  2. Size: same",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(lines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("review screen does not show"))
		Expect(reason).To(ContainSubstring("Color"))
		Expect(sent).To(BeEmpty())
	})

	It("accepts a skipped question whose label another question's answer shares", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Options = AnswerOptions{{Label: "large"}, {Label: "green"}}
		card.Answers = Answers{
			{Question: "Color", Answer: Answer{Kind: SkipAnswerKind}},
			{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
		}
		colorLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. large",
			"    2. green",
			"    3. Type something else",
			"",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(colorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionSkippedReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"\t", "2", "\r"}))
	})

	It("refuses a multi-select row digit outside 1-9 before typing", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Cardinality = MultipleAnswerCardinality
		card.Questions[0].Options = AnswerOptions{{Label: "red"}, {Label: "green"}}
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Values: []string{"red"}},
		}
		lines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 0. [ ] red",
			"    1. [ ] green",
			"    2. [ ] Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("outside 1-9"))
		Expect(sent).To(BeEmpty())
	})

	It("skips a multi-select box already ticked and toggles only the missing ones", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Cardinality = MultipleAnswerCardinality
		card.Questions[0].Options = AnswerOptions{
			{Label: "red"}, {Label: "green"}, {Label: "blue"},
		}
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Values: []string{"red", "blue"}},
		}
		colorLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. [ ] red",
			"    2. [ ] green",
			"    3. [ ] blue",
			"    4. [ ] Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		toggledLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		reviewLines := []string{
			"  Review your answers",
			"  1. Color: red, blue",
			"  2. Size: large",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(colorLines),
			ParseMenuScreen(toggledLines),
			ParseMenuScreen(toggledLines),
			ParseMenuScreen(toggledLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(reviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 3
		capturer.err = errors.New("capture after tab failed")

		_, first, _ := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(Equal([]string{"1", "3", "\t"}))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(second).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"\t", "2", "3"}))
	})

	It("retries a review screen still open after submit without submitting twice", func() {
		card := socketMultiQuestionItem()
		review := ParseMenuScreen(multiQuestionReviewLines)
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			review,
			review,
			review,
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, first, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("still open"))
		Expect(sent).To(Equal([]string{"2", "2", "3"}))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(second).To(Equal(DeliveryOK), reason)
		Expect(sent).To(BeEmpty())
	})

	It("parses the live 2.1.358 tab strip without glyphs", func() {
		screen := ParseMenuScreen(liveMultiQuestionColourLines)
		Expect(screen.Open).To(BeTrue())
		Expect(screen.TabStrip).To(Equal("Ask  Run2A   Run2B   Submit"))
		Expect(screen.Question).To(Equal("TEST run 2 — pick a colour?"))
		Expect(screen.Options).To(HaveLen(3))
	})

	It("delivers a live 2.1.358 menu whose strip carries Ask and Submit tabs", func() {
		card := socketLiveMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(liveMultiQuestionColourLines),
			ParseMenuScreen(liveMultiQuestionSizeLines),
			ParseMenuScreen(liveMultiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"2", "2", "3"}))
	})

	It("refuses a live strip whose tabs are not the card's tabs", func() {
		card := socketLiveMultiQuestionItem()
		card.Questions[1].Tab = "Run2C"
		screens := []MenuScreen{ParseMenuScreen(liveMultiQuestionColourLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, _ := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(sent).To(BeEmpty())
	})

	It("retries when a capture returns a repaint with no menu and no prompt", func() {
		card := socketLiveMultiQuestionItem()
		blank := ParseMenuScreen(VTLines([]byte("\x1b[39A"), 40, 99))
		screens := []MenuScreen{
			blank,
			ParseMenuScreen(liveMultiQuestionColourLines),
			ParseMenuScreen(liveMultiQuestionSizeLines),
			ParseMenuScreen(liveMultiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, first, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(first).To(Equal(DeliveryRetry), reason)
		Expect(sent).To(BeEmpty())

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(second).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"2", "2", "3"}))
	})

	It("refuses a closed menu that shows the prompt and no menu", func() {
		card := socketLiveMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen([]string{"❯ ", "  done"}),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("shows no open menu"))
		Expect(sent).To(BeEmpty())
	})

	It("parses a live strip whose answered tab carries a check mark", func() {
		screen := ParseMenuScreen(liveMultiQuestionSizeTickedLines)
		Expect(screen.Open).To(BeTrue())
		Expect(screen.TabStrip).To(Equal("Ask  Run2A ✔   Run2B   Submit"))
		Expect(screen.Question).To(Equal("TEST run 2 — pick a size?"))
	})

	It("delivers the second tab when the live strip marks the answered first tab", func() {
		card := socketLiveMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(liveMultiQuestionColourLines),
			ParseMenuScreen(liveMultiQuestionSizeTickedLines),
			ParseMenuScreen(liveMultiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"2", "2", "3"}))
	})

	It("delivers the live 2.1.358 three-question menu with a multi-select tab", func() {
		card := socketLive3Item()
		screens := []MenuScreen{
			ParseMenuScreen(live3InitialLines),
			ParseMenuScreen(live3FirstTickedLines),
			ParseMenuScreen(live3SecondTickedLines),
			ParseMenuScreen(live3ToggledLines),
			ParseMenuScreen(live3ReviewLines),
			{Open: false, Lines: []string{"❯ ", "  TEST DONE"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"2", "2", "1", "3", "\t", "1"}))
	})

	It("continues from the next tab when a retry starts after an earlier tab was answered", func() {
		card := socketLive3Item()
		screens := []MenuScreen{
			ParseMenuScreen(live3InitialLines),
			ParseMenuScreen(live3FirstTickedLines), // unused: call 2 errors
			ParseMenuScreen(live3FirstTickedLines),
			ParseMenuScreen(live3SecondTickedLines),
			ParseMenuScreen(live3ToggledLines),
			ParseMenuScreen(live3ReviewLines),
			{Open: false, Lines: []string{"❯ ", "  TEST DONE"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 2
		capturer.err = errors.New("capture after first tab failed")

		_, first, _ := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(Equal([]string{"2"}))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(second).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"2", "1", "3", "\t", "1"}))
	})

	It("refuses a review screen whose answer row does not match the card as half answered", func() {
		card := socketLive3Item()
		screens := []MenuScreen{ParseMenuScreen(live3HalfReviewLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen carrying an answer row for a tab that is not the card's", func() {
		card := socketLive3Item()
		screens := []MenuScreen{ParseMenuScreen(live3UnknownRowReviewLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("unexpected content"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen carrying a question option row", func() {
		card := socketLive3Item()
		screens := []MenuScreen{ParseMenuScreen(live3OptionRowReviewLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("question option row"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a half-answered question tab this attempt did not answer", func() {
		card := socketLive3Item()
		screens := []MenuScreen{ParseMenuScreen(live3ToggledLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("scrolls the captured terminal on a line feed at its bottom row", func() {
		raw := "\x1b[H\x1b[J"
		for i := 0; i < 42; i++ {
			if i > 0 {
				raw += "\r\r\n"
			}
			raw += fmt.Sprintf("L%02d", i)
		}
		lines := VTLines([]byte(raw), 10, 40)
		Expect(strings.TrimSpace(lines[0])).To(Equal("L32"))
		Expect(strings.TrimSpace(lines[9])).To(Equal("L41"))
	})

	It("re-attaches when a capture repaint carries no visible text", func() {
		raw := "\x1b[H\x1b[J" + strings.Join(live3InitialLines, "\r\r\n")
		calls := 0
		capturer := &winchCapturer{
			stateDir: GinkgoT().TempDir(),
			sizeFn: func(context.Context, string) (int, int) {
				return 40, 100
			},
			attachFn: func(
				_ context.Context,
				_ string,
				_, _, _ int,
				_ time.Duration,
			) ([]byte, error) {
				calls++
				if calls == 1 {
					return []byte("\x1b[H\x1b[J"), nil
				}
				return []byte(raw), nil
			},
		}

		screen, err := capturer.Capture(
			context.Background(), "sid-1", "/tmp/cc-test.sock", "",
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal(2))
		Expect(screen.Open).To(BeTrue())
		Expect(screen.TabStrip).To(Equal("Ask  Run3A   Run3B   TEST Long Tab   Submit"))
	})

	It("parses the live Next-cursor screen with its enter-to-confirm footer", func() {
		screen := ParseMenuScreen(live3NextCursorLines)
		Expect(screen.Open).To(BeTrue())
		Expect(screen.Footer).To(ContainSubstring("enter to confirm"))
		Expect(screen.Options).To(HaveLen(4))
		Expect(screen.TabStrip).To(Equal("Ask  Run3A ✔   Run3B ✔   TEST Long Tab ✔   Submit"))
	})

	It("parses the live single-select check mark as a ticked option", func() {
		screen := ParseMenuScreen(live3AnsweredColourLines)
		Expect(screen.Open).To(BeTrue())
		Expect(screen.Options).To(HaveLen(3))
		Expect(screen.Options[1].Label).To(Equal("TEST green"))
		Expect(screen.Options[1].Ticked).To(BeTrue())
		Expect(screen.Cursor).To(Equal(1))
	})

	It("advances an already answered single-select tab this route answered and submits the rest", func() {
		card := socketLive3Item()
		screens := []MenuScreen{
			ParseMenuScreen(live3InitialLines),
			ParseMenuScreen(live3InitialLines), // unused: call 2 errors
			ParseMenuScreen(live3AnsweredColourLines),
			ParseMenuScreen(live3FirstTickedLines),
			ParseMenuScreen(live3SecondTickedLines),
			ParseMenuScreen(live3ToggledLines),
			ParseMenuScreen(live3ReviewLines),
			{Open: false, Lines: []string{"❯ ", "  TEST DONE"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 2
		capturer.err = errors.New("capture after first tab failed")

		_, first, _ := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(Equal([]string{"2"}))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(second).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"\t", "2", "1", "3", "\t", "1"}))
	})

	It("refuses a single-select tab already answered with a different answer as half answered", func() {
		card := socketLive3Item()
		screens := []MenuScreen{ParseMenuScreen(live3ForeignAnsweredLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("delivers a single-select label that contains a comma", func() {
		card := socketLive3Item()
		card.Questions[0].Options = AnswerOptions{{Label: "TEST red, blue"}, {Label: "TEST green"}}
		card.Answers[0] = QuestionAnswer{Question: "Run3A", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST red, blue"}}
		card.Questions[2].Options = AnswerOptions{{Label: "TEST cheese, brie"}, {Label: "TEST ham"}, {Label: "TEST olives"}}
		card.Answers[2] = QuestionAnswer{Question: "TEST Long Tab", Answer: Answer{Kind: OptionAnswerKind, Values: []string{"TEST cheese, brie", "TEST olives"}}}
		screens := []MenuScreen{
			ParseMenuScreen(live3CommaColourLines),
			ParseMenuScreen(live3FirstTickedLines),
			ParseMenuScreen(live3CommaToppingsLines),
			ParseMenuScreen(live3CommaToggledLines),
			ParseMenuScreen(live3CommaReviewLines),
			{Open: false, Lines: []string{"❯ ", "  TEST DONE"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"1", "2", "1", "3", "\t", "1"}))
	})

	It("delivers a multi-select answer whose two labels each contain a comma", func() {
		card := socketLive3Item()
		card.Questions[0].Options = AnswerOptions{{Label: "TEST red, blue"}, {Label: "TEST green"}}
		card.Answers[0] = QuestionAnswer{Question: "Run3A", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST red, blue"}}
		card.Questions[2].Options = AnswerOptions{{Label: "TEST cheese, brie"}, {Label: "TEST ham, salami"}, {Label: "TEST olives"}}
		card.Answers[2] = QuestionAnswer{Question: "TEST Long Tab", Answer: Answer{Kind: OptionAnswerKind, Values: []string{"TEST cheese, brie", "TEST ham, salami"}}}
		screens := []MenuScreen{
			ParseMenuScreen(live3CommaColourLines),
			ParseMenuScreen(live3FirstTickedLines),
			ParseMenuScreen(live3TwoCommaToppingsLines),
			ParseMenuScreen(live3TwoCommaToggledLines),
			ParseMenuScreen(live3TwoCommaReviewLines),
			{Open: false, Lines: []string{"❯ ", "  TEST DONE"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
	})

	It("still refuses a half-answered comma label row", func() {
		card := socketLive3Item()
		card.Questions[0].Options = AnswerOptions{{Label: "TEST red, blue"}, {Label: "TEST green"}}
		card.Answers[0] = QuestionAnswer{Question: "Run3A", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST red, blue"}}
		card.Questions[2].Options = AnswerOptions{{Label: "TEST cheese, brie"}, {Label: "TEST ham"}, {Label: "TEST olives"}}
		card.Answers[2] = QuestionAnswer{Question: "TEST Long Tab", Answer: Answer{Kind: OptionAnswerKind, Values: []string{"TEST cheese, brie", "TEST olives"}}}
		screens := []MenuScreen{ParseMenuScreen(live3ExtraCommaReviewLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("delivers the live Run 5 menu whose review screen quotes the comma label of a multi-select answer", func() {
		card := socketLive5Item()
		screens := []MenuScreen{
			ParseMenuScreen(live5ShadeLines),
			ParseMenuScreen(live5TickedLines),
			ParseMenuScreen(live5ToggledLines),
			ParseMenuScreen(live5ReviewLines),
			{Open: false, Lines: []string{"❯ ", "  TEST DONE"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"2", "1", "3", "\t", "1"}))
	})

	It("refuses the live review screen when the card answers another multi-select option", func() {
		card := socketLive5Item()
		card.Answers[1] = QuestionAnswer{Question: "TEST Long Tab", Answer: Answer{Kind: OptionAnswerKind, Values: []string{"TEST cheese, aged", "TEST ham"}}}
		screens := []MenuScreen{ParseMenuScreen(live5ReviewLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses the live review screen when the card answers fewer multi-select options than the row shows", func() {
		card := socketLive5Item()
		card.Answers[1] = QuestionAnswer{Question: "TEST Long Tab", Answer: Answer{Kind: OptionAnswerKind, Values: []string{"TEST cheese, aged"}}}
		screens := []MenuScreen{ParseMenuScreen(live5ReviewLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses the live review screen when the single-select row shows another option", func() {
		card := socketLive5Item()
		card.Answers[0] = QuestionAnswer{Question: "Run5A", Answer: Answer{Kind: OptionAnswerKind, Value: "TEST red, dark"}}
		screens := []MenuScreen{ParseMenuScreen(live5ReviewLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses the unquoted comma row the live review screen does not draw", func() {
		card := socketLive5Item()
		screens := []MenuScreen{
			ParseMenuScreen(reviewLinesWithRow("TEST cheese, aged, TEST olives")),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review row with an unterminated quote", func() {
		card := socketLive5Item()
		screens := []MenuScreen{
			ParseMenuScreen(reviewLinesWithRow(`"TEST cheese, aged, TEST olives`)),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is half answered"))
		Expect(sent).To(BeEmpty())
	})

	It("keeps one comma label and two labels apart on the review row", func() {
		matcher := NewQuestionScreenMatcher()
		cases := []struct {
			row     string
			answers []string
			ok      bool
		}{
			{`"a, b"`, []string{"a, b"}, true},
			{`"a, b"`, []string{"a", "b"}, false},
			{`a, b`, []string{"a, b"}, false},
			{`a, b`, []string{"a", "b"}, true},
		}
		for _, tc := range cases {
			card := socketLive5Item()
			card.Questions[1].Options = AnswerOptions{{Label: "a, b"}, {Label: "a"}, {Label: "b"}}
			card.Answers[1] = QuestionAnswer{Question: "TEST Long Tab", Answer: Answer{Kind: OptionAnswerKind, Values: tc.answers}}
			questions := menuQuestionsOf(card)
			units := menuUnits(questions, card.Answers, nil)
			reason := matcher.VerifyReviewScreen(
				ParseMenuScreen(reviewLinesWithRow(tc.row)), questions, units,
			)
			if tc.ok {
				Expect(reason).To(BeEmpty(), "row %q answers %v", tc.row, tc.answers)
			} else {
				Expect(reason).To(ContainSubstring("menu is half answered"), "row %q answers %v", tc.row, tc.answers)
			}
		}
	})

	It("returns a capture error instead of a closed menu when every repaint is blank", func() {
		capturer := &winchCapturer{
			stateDir: GinkgoT().TempDir(),
			sizeFn: func(context.Context, string) (int, int) {
				return 40, 100
			},
			attachFn: func(
				_ context.Context,
				_ string,
				_, _, _ int,
				_ time.Duration,
			) ([]byte, error) {
				return []byte("\x1b[H\x1b[J"), nil
			},
		}

		_, err := capturer.Capture(
			context.Background(), "sid-1", "/tmp/cc-test.sock", "",
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no visible text"))
	})
})
