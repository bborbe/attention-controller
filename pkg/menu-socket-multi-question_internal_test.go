// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"os"
	"path/filepath"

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
})
