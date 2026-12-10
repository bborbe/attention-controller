// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// fakeMenuWriter is a scripted PaneTextWriter: `Text` replays a queue (the last
// entry repeats) and `SendText` records every key.
type fakeMenuWriter struct {
	texts []string
	index int
	sent  []string
	// unreadableAfter is the Text-call index from which the pane reports
	// unreadable; -1 means never.
	unreadableAfter int
}

func (w *fakeMenuWriter) Activate(_ context.Context, _ string) error { return nil }

func (w *fakeMenuWriter) SendText(_ context.Context, _ int, text string) error {
	w.sent = append(w.sent, text)
	return nil
}

func (w *fakeMenuWriter) ComposerState(_ context.Context, _ int) pkg.ComposerState {
	return pkg.ComposerUnknown
}

func (w *fakeMenuWriter) ObserveComposer(
	_ context.Context,
	_ int,
) pkg.ComposerObservation {
	return pkg.ComposerObservation{State: pkg.ComposerUnknown}
}

func (w *fakeMenuWriter) Text(_ context.Context, _ int) (string, bool) {
	if w.unreadableAfter >= 0 && w.index >= w.unreadableAfter {
		return "", false
	}
	if len(w.texts) == 0 {
		return "", true
	}
	text := w.texts[w.index]
	if w.index < len(w.texts)-1 {
		w.index++
	}
	return text, true
}

func (w *fakeMenuWriter) PaneTTY(_ context.Context, _ int) string { return "" }

func (w *fakeMenuWriter) ListPanes(_ context.Context) (map[int]pkg.Pane, error) {
	return map[int]pkg.Pane{}, nil
}

func (w *fakeMenuWriter) SessionTTY(_ context.Context, _ string) string { return "" }

func (w *fakeMenuWriter) SessionEntry(_ context.Context, _ string) (pkg.SessionEntry, bool) {
	return pkg.SessionEntry{}, false
}

// fakeLocator is a scripted PaneLocator.
type fakeLocator struct {
	verdict pkg.DeliveryVerdict
	pane    int
	reason  string
}

func (l *fakeLocator) Locate(
	_ context.Context,
	_ *pkg.PaneDelivery,
) (pkg.DeliveryVerdict, int, string) {
	return l.verdict, l.pane, l.reason
}

// answeredMenuItem builds an answered hook menu card.
func answeredMenuItem(id string, questions pkg.Questions) pkg.Item {
	answeredAt := libtime.NewCurrentDateTime().Now()
	return pkg.Item{
		ItemID:          pkg.ItemID(id),
		LivenessRef:     pkg.LivenessRef("session:11111111-2222-3333-4444-555555555555"),
		ProvenanceClass: pkg.HookProvenanceClass,
		AnswerMechanism: pkg.MessageAnswerMechanism,
		// A real menu card names the tool that opened it; without this the item
		// is indistinguishable from a `Stop` closer carrying options for
		// rendering, and MenuQuestionsOf (correctly) sends it to the prose arm.
		AskTool:    pkg.AskUserQuestionTool,
		Questions:  questions,
		State:      pkg.AnsweredState,
		AnsweredAt: &answeredAt,
		AnsweredBy: "operator",
	}
}

var _ = Describe("menu answer job", func() {
	var (
		store   *mocks.AttentionStore
		locator *fakeLocator
		writer  *fakeMenuWriter
		job     pkg.MenuAnswerJob
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		locator = &fakeLocator{verdict: pkg.DeliveryOK, pane: 42}
		writer = &fakeMenuWriter{unreadableAfter: -1}
		// Zero every sleep and shorten the retry allowance: the loop shape is
		// what these specs pin, not its pace.
		job = pkg.NewMenuAnswerJob(
			store, locator, writer, time.Hour,
			pkg.WithMenuAnswerTimings(0, 2),
			pkg.WithMenuAnswerMaxCycles(2),
		)
	})

	It("picks the option and records delivered once the menu closes", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{
			"pick one\nEnter to select", // the open menu
			"working\n",                 // the menu closed
		}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1"}))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, itemID, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(itemID).To(Equal(pkg.ItemID("item-1")))
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("picks the option when the footer is drawn in lower case", func() {
		// ⚠️ Claude Code 2.1.341 (2026-12-09) began drawing the footer as
		// `↑/↓ to navigate · enter to select · esc to cancel`. A verbatim match on
		// `Enter to select` then read every open menu as absent: 0 menu deliveries
		// in 17 h and 10 answers lost on the board (2026-12-10). The footer's case
		// is the harness's, not ours — match it case-insensitively.
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{
			"pick one\n↑/↓ to navigate · enter to select · esc to cancel\n",
			"working\n",
		}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1"}))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("submits a multi-question review screen with the row's own digit", func() {
		item := answeredMenuItem("item-1", pkg.Questions{
			{Tab: "A", Options: pkg.AnswerOptions{{Label: "x"}}},
			{Tab: "B", Options: pkg.AnswerOptions{{Label: "y"}}},
		})
		item.Answers = pkg.Answers{
			{Question: "A", Answer: pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "x"}},
			{Question: "B", Answer: pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "y"}},
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{
			"menu\nEnter to select",
			"Review your answers\n3. Submit answers",
			"done\n",
		}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		// Two option digits, then the submit row's own digit.
		Expect(writer.sent).To(Equal([]string{"1", "1", "3"}))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
	})

	It("records the retry when the pane shows no menu", func() {
		// ⚠️ Inverted 2026-11-18: this used to pin "retries without recording",
		// which is the defect. A card whose menu had not drawn closed reading
		// `never_attempted`, and the lost-answer counter counted it. Measured on
		// the live board: five menu cards closed 5–21 s after their answer with
		// 2–11 retries logged and no record written.
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"an ordinary prompt\n"}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome))
	})

	It("records failed when the answer cannot be keyed", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Z"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(MatchRegexp(`\S`), "a failed record must say why")
	})

	It("records the retry when the menu never closes", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"menu\nEnter to select"}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome))
	})

	It("skips an item a prior attempt already delivered", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {ItemID: "item-1", Status: pkg.DeliveredStatus},
		}, nil)
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
	})

	It("skips an item the originate arm settled", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		item.AnsweredBy = "attention-watcher"
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
	})

	It("skips an unanswered item", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.State = pkg.OpenState
		item.AnsweredAt = nil
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
	})

	It("skips a board-answered card that is not a menu", func() {
		item := answeredMenuItem("item-1", nil)
		item.ProvenanceClass = pkg.ExplicitProvenanceClass
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
	})

	It("records held without typing when the board hid the answer", func() {
		// The corner X writes `hidden`: handled elsewhere, deliver nothing. It is
		// `held`, not `failed` — a failure record renders an undeliverable card for
		// a gate nothing failed on.
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.HiddenAnswerKind}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.HeldOutcome))
	})

	It(
		"retries the attempt record when the write fails, instead of marking the card settled",
		func() {
			// ⚠️ The record is the only durable evidence this arm looked, and the read
			// surface derives `never_attempted` from its ABSENCE. Marking the card done
			// on a failed write therefore loses the record for the rest of the
			// process's life: the card reads as one no arm ever looked at while this
			// arm has stopped looking. The Python watcher pinned the same rule
			// (`test_attention_watcher_no_target.py`, "a failed record write leaves the
			// card unmarked for retry").
			item := answeredMenuItem("item-1", nil)
			item.Options = pkg.AnswerOptions{{Label: "Yes"}}
			item.Answer = &pkg.Answer{Kind: pkg.HiddenAnswerKind}
			store.ReadBoardReturns(pkg.Items{item}, nil)

			store.RecordAttemptWithReasonReturns(nil, stderrors.New("store unavailable"))
			Expect(job.DeliverOnce(context.Background())).To(Succeed())
			Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))

			// The next cycle retries the SAME record, and the card settles only once it
			// lands. Nothing is typed on the retry — the hidden answer types nothing at
			// all, and a delivered card's typing is guarded by progress.typed.
			store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
			Expect(job.DeliverOnce(context.Background())).To(Succeed())
			Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(2))
			_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(1)
			Expect(outcome).To(Equal(pkg.HeldOutcome))

			// Settled now: a third cycle writes nothing more.
			Expect(job.DeliverOnce(context.Background())).To(Succeed())
			Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(2))
		},
	)

	It("releases the gate with a lone ESC when every question was skipped", func() {
		item := answeredMenuItem("item-1", pkg.Questions{
			{Tab: "A", Options: pkg.AnswerOptions{{Label: "x"}}},
			{Tab: "B", Options: pkg.AnswerOptions{{Label: "y"}}},
		})
		item.Answers = pkg.Answers{
			{Question: "A", Answer: pkg.Answer{Kind: pkg.SkipAnswerKind}},
			{Question: "B", Answer: pkg.Answer{Kind: pkg.SkipAnswerKind}},
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"menu\nEnter to select", "done\n"}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"\x1b"}))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("records the retry when the pane becomes unreadable while confirming", func() {
		// An unreadable pane is not a closed menu: treating it as one would record
		// a delivery that never happened and drop the answer for good.
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"menu\nEnter to select", "menu\nEnter to select"}
		writer.unreadableAfter = 1
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1"}))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome))
	})

	It("records the retry when the pane is unreadable before the keys", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"menu\nEnter to select"}
		writer.unreadableAfter = 0
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome))
	})

	It("sends the keys once and gives up after the retry allowance", func() {
		// A re-sent sequence is not idempotent: a multi-select re-toggles and a
		// typed answer duplicates. The second cycle must re-check the close only.
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "No"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"menu\nEnter to select"}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"2"}))
		// The first retry records that this arm looked; the card is not yet
		// failed, so the outcome is `retried`.
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, first, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(first).To(Equal(pkg.RetriedOutcome))

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"2"}), "keys must not be re-sent")
		// The allowance is spent, so the second cycle settles `failed` — and does
		// NOT re-write the retry record it already wrote.
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(2))
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(1)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(MatchRegexp(`\S`), "a failed record must say why")
	})

	// Measured 2026-12-07: the menu arm logged "gave up after 15 cycles: pane N
	// shows no open menu" but stored the failed record with no reason, so the
	// board rendered "no reason recorded".
	It("stores the give-up reason on the failed record", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"an ordinary prompt\n"}

		// maxCycles is 2: the first cycle records the retry, the second gives up.
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		Expect(writer.sent).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(2))
		_, _, _, outcome, storedReason, _ := store.RecordAttemptWithReasonArgsForCall(1)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(storedReason).To(HavePrefix("gave up after"))
		Expect(storedReason).To(ContainSubstring("shows no open menu"))
	})

	It("records nothing when the session is pane-less and no headless arm is wired", func() {
		// With no delivery arm configured nothing can carry the answer, and
		// nothing was attempted — so a `failed` record would render an
		// undeliverable card for a failure the arm never experienced. `main.go`
		// always wires the headless arm; this is the degenerate configuration.
		locator.verdict = pkg.DeliveryNoPane
		locator.pane = 0
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(0))
	})

	// ⚠️ The reaped-session branch. A gone session is refused by the pane
	// carrier because its `Entrypoint` lived in a registry record deleted on
	// exit; the wrapper still knows whether it ran headless, so only that case
	// is resumed. Measured 2026-11-16: session 46e673cf, item 76901296…, answered
	// and settled `failed` with "has no live process with a tty".
	It(
		"resumes a reaped HEADLESS session through the delivery arm instead of settling failed",
		func() {
			locator.verdict = pkg.DeliveryRefuse
			locator.pane = 0
			locator.reason = "session 46e673cf has no live process with a tty"
			headless := &fakeHeadlessDeliverer{terminal: true, canResume: true}
			job = pkg.NewMenuAnswerJob(
				store, locator, writer, time.Hour,
				pkg.WithMenuAnswerTimings(0, 2),
				pkg.WithMenuAnswerMaxCycles(2),
				pkg.WithMenuAnswerHeadlessDelivery(headless),
			)
			item := answeredMenuItem("item-1", nil)
			item.Options = pkg.AnswerOptions{{Label: "Yes"}}
			item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
			store.ReadBoardReturns(pkg.Items{item}, nil)

			Expect(job.DeliverOnce(context.Background())).To(Succeed())
			Expect(headless.calls).To(HaveLen(1), "the answer must reach the headless arm")
			Expect(writer.sent).To(BeEmpty())
		},
	)

	It("still refuses a reaped TAB session, so the pane boundary holds", func() {
		locator.verdict = pkg.DeliveryRefuse
		locator.pane = 0
		locator.reason = "session 46e673cf has no live process with a tty"
		headless := &fakeHeadlessDeliverer{terminal: true, canResume: false}
		job = pkg.NewMenuAnswerJob(
			store, locator, writer, time.Hour,
			pkg.WithMenuAnswerTimings(0, 2),
			pkg.WithMenuAnswerMaxCycles(2),
			pkg.WithMenuAnswerHeadlessDelivery(headless),
		)
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(headless.calls).To(BeEmpty(), "a dead tab session must not be resumed")
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(MatchRegexp(`\S`), "a failed record must say why")
	})

	It("types again when the operator re-answers the card", func() {
		// A changed answer must win over the stale at-most-once marker, exactly as
		// the prose carrier lets a different answer win over its pending marker.
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"menu\nEnter to select"}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1"}))

		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "No"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1", "2"}))
	})
})
