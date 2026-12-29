// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The review row of a multi-select answer: the live screen joins the labels
// with ", " and wraps a label that contains a comma in double quotes. These
// specs cover the comma and quoted label rows; the helpers and fixtures they
// use live in menu-socket-multi-question_internal_test.go.
var _ = Describe("menuSocketDeliverer multi-question comma and quoted review rows", func() {
	It("delivers a single-select label that contains a comma", func() {
		card := socketLive3Item()
		card.Questions[0].Options = AnswerOptions{{Label: "TEST red, blue"}, {Label: "TEST green"}}
		card.Answers[0] = QuestionAnswer{
			Question: "Run3A",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "TEST red, blue"},
		}
		card.Questions[2].Options = AnswerOptions{
			{Label: "TEST cheese, brie"},
			{Label: "TEST ham"},
			{Label: "TEST olives"},
		}
		card.Answers[2] = QuestionAnswer{
			Question: "TEST Long Tab",
			Answer: Answer{
				Kind:   OptionAnswerKind,
				Values: []string{"TEST cheese, brie", "TEST olives"},
			},
		}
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
		card.Answers[0] = QuestionAnswer{
			Question: "Run3A",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "TEST red, blue"},
		}
		card.Questions[2].Options = AnswerOptions{
			{Label: "TEST cheese, brie"},
			{Label: "TEST ham, salami"},
			{Label: "TEST olives"},
		}
		card.Answers[2] = QuestionAnswer{
			Question: "TEST Long Tab",
			Answer: Answer{
				Kind:   OptionAnswerKind,
				Values: []string{"TEST cheese, brie", "TEST ham, salami"},
			},
		}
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
		card.Answers[0] = QuestionAnswer{
			Question: "Run3A",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "TEST red, blue"},
		}
		card.Questions[2].Options = AnswerOptions{
			{Label: "TEST cheese, brie"},
			{Label: "TEST ham"},
			{Label: "TEST olives"},
		}
		card.Answers[2] = QuestionAnswer{
			Question: "TEST Long Tab",
			Answer: Answer{
				Kind:   OptionAnswerKind,
				Values: []string{"TEST cheese, brie", "TEST olives"},
			},
		}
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

	It(
		"delivers the live Run 5 menu whose review screen quotes the comma label of a multi-select answer",
		func() {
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
		},
	)

	It("refuses the live review screen when the card answers another multi-select option", func() {
		card := socketLive5Item()
		card.Answers[1] = QuestionAnswer{
			Question: "TEST Long Tab",
			Answer: Answer{
				Kind:   OptionAnswerKind,
				Values: []string{"TEST cheese, aged", "TEST ham"},
			},
		}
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

	It(
		"refuses the live review screen when the card answers fewer multi-select options than the row shows",
		func() {
			card := socketLive5Item()
			card.Answers[1] = QuestionAnswer{
				Question: "TEST Long Tab",
				Answer:   Answer{Kind: OptionAnswerKind, Values: []string{"TEST cheese, aged"}},
			}
			screens := []MenuScreen{ParseMenuScreen(live5ReviewLines)}
			sent := []string{}
			deliverer := newSocketDeliverer(screens, &sent, true)

			_, verdict, reason := deliverer.Deliver(
				context.Background(), card, menuQuestionsOf(card),
			)
			Expect(verdict).To(Equal(DeliveryRefuse))
			Expect(reason).To(ContainSubstring("menu is half answered"))
			Expect(sent).To(BeEmpty())
		},
	)

	It("refuses the live review screen when the single-select row shows another option", func() {
		card := socketLive5Item()
		card.Answers[0] = QuestionAnswer{
			Question: "Run5A",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "TEST red, dark"},
		}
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
			card.Answers[1] = QuestionAnswer{
				Question: "TEST Long Tab",
				Answer:   Answer{Kind: OptionAnswerKind, Values: tc.answers},
			}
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

	It("matches a multi-select label that contains a double quote", func() {
		// ⚠️ The live screen's treatment of a double quote inside a label is not
		// proven: the row is accepted only when exactly one distinct set of the
		// question's option labels produces it under the possible drawings
		// (unchanged, backslash-escaped, whole label quoted), and that set is
		// the answer's. Anything another selection could also have drawn, or
		// that cannot be checked, is refused.
		matcher := NewQuestionScreenMatcher()
		cases := []struct {
			row     string
			options []string
			answers []string
			ok      bool
		}{
			{ // one quote label alone, drawn unchanged
				row:     `TEST "red"`,
				options: []string{`TEST "red"`, "TEST green"},
				answers: []string{`TEST "red"`},
				ok:      true,
			},
			{ // the same label drawn backslash-escaped or quoted-escaped
				row:     `TEST \"red\"`,
				options: []string{`TEST "red"`, "TEST green"},
				answers: []string{`TEST "red"`},
				ok:      true,
			},
			{
				row:     `"TEST \"red\""`,
				options: []string{`TEST "red"`, "TEST green"},
				answers: []string{`TEST "red"`},
				ok:      true,
			},
			{ // quote label beside a comma label
				row:     `TEST "red", "TEST cheese, aged"`,
				options: []string{`TEST "red"`, "TEST cheese, aged", "TEST olives"},
				answers: []string{`TEST "red"`, "TEST cheese, aged"},
				ok:      true,
			},
			{ // the same two answers in the other order
				row:     `"TEST cheese, aged", TEST "red"`,
				options: []string{`TEST "red"`, "TEST cheese, aged", "TEST olives"},
				answers: []string{`TEST "red"`, "TEST cheese, aged"},
				ok:      true,
			},
			{ // two quote labels
				row:     `TEST "red", TEST "blue"`,
				options: []string{`TEST "red"`, `TEST "blue"`, "TEST green"},
				answers: []string{`TEST "red"`, `TEST "blue"`},
				ok:      true,
			},
			{ // a label carrying both a quote and a comma, quoted unchanged
				row:     `"TEST "x", y"`,
				options: []string{`TEST "x", y`, "TEST olives"},
				answers: []string{`TEST "x", y`},
				ok:      true,
			},
			{ // the same label, quoted and escaped
				row:     `"TEST \"x\", y"`,
				options: []string{`TEST "x", y`, "TEST olives"},
				answers: []string{`TEST "x", y`},
				ok:      true,
			},
			{ // two different selections draw the same row: `x, y` quoted, or `"x` + `y"` unchanged
				row:     `"x, y"`,
				options: []string{`x, y`, `"x`, `y"`},
				answers: []string{`x, y`},
				ok:      false,
			},
			{ // a row showing an extra option
				row:     `TEST "red", TEST green`,
				options: []string{`TEST "red"`, "TEST green", "TEST blue"},
				answers: []string{`TEST "red"`},
				ok:      false,
			},
			{ // duplicate option labels cannot be told apart
				row:     `a`,
				options: []string{"a", "a"},
				answers: []string{"a"},
				ok:      false,
			},
			{ // a row the answer's labels do not produce
				row:     `TEST "red"`,
				options: []string{`TEST "blue"`, "TEST green"},
				answers: []string{`TEST "blue"`},
				ok:      false,
			},
			{ // a quoted row for a label the screen draws unquoted
				row:     `"TEST red"`,
				options: []string{"TEST red", "TEST green"},
				answers: []string{"TEST red"},
				ok:      false,
			},
			{ // the answer names two labels, the row shows one
				row:     `TEST "red"`,
				options: []string{`TEST "red"`, "TEST green"},
				answers: []string{`TEST "red"`, "TEST green"},
				ok:      false,
			},
			{ // the combination search exceeds its step limit: refused
				row: `aaaaaaaaaaaaaa`,
				options: []string{
					"a", "aa", "aaa", "aaaa", "aaaaa",
					"aaaaaa", "aaaaaaa", "aaaaaaaa", "aaaaaaaaa", "aaaaaaaaaa",
				},
				answers: []string{"a", "aa"},
				ok:      false,
			},
		}
		for _, tc := range cases {
			card := socketLive5Item()
			options := make(AnswerOptions, 0, len(tc.options))
			for _, label := range tc.options {
				options = append(options, AnswerOption{Label: label})
			}
			card.Questions[1].Options = options
			card.Answers[1] = QuestionAnswer{
				Question: "TEST Long Tab",
				Answer:   Answer{Kind: OptionAnswerKind, Values: tc.answers},
			}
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
})
