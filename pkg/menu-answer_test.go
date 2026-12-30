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
	// panes records the pane each SendText went to, in order.
	panes []int
	// byPane overrides `texts` for a pane-keyed replay, so a spec can drive two
	// sessions' dialogs at once.
	byPane map[int][]string
	// unreadableAfter is the Text-call index from which the pane reports
	// unreadable; -1 means never.
	unreadableAfter int
}

func (w *fakeMenuWriter) Activate(_ context.Context, _ string) error { return nil }

func (w *fakeMenuWriter) SendText(_ context.Context, pane int, text string) error {
	w.panes = append(w.panes, pane)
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

func (w *fakeMenuWriter) Text(_ context.Context, pane int) (string, bool) {
	if w.unreadableAfter >= 0 && w.index >= w.unreadableAfter {
		return "", false
	}
	if w.byPane != nil {
		seq := w.byPane[pane]
		if len(seq) == 0 {
			return "", true
		}
		text := seq[0]
		if len(seq) > 1 {
			w.byPane[pane] = seq[1:]
		}
		return text, true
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

func (w *fakeMenuWriter) SessionTTYLookup(
	_ context.Context,
	_ string,
) (string, pkg.SessionTTYState) {
	return "", pkg.SessionTTYNoTerminal
}

func (w *fakeMenuWriter) SessionPane(_ context.Context, _ string) pkg.SessionPaneResult {
	return pkg.SessionPaneResult{}
}

func (w *fakeMenuWriter) SessionEntry(_ context.Context, _ string) (pkg.SessionEntry, bool) {
	return pkg.SessionEntry{}, false
}

// fakeLocator is a scripted PaneLocator.
type fakeLocator struct {
	verdict pkg.DeliveryVerdict
	pane    int
	reason  string
	// panesBySession overrides `pane` per session id, so a spec can prove two
	// sessions' answers land in their own panes.
	panesBySession map[string]int
	// dtachFallback scripts DtachFallbackSocket's answer.
	dtachFallbackSocket string
	dtachFallbackFound  bool
	dtachFallbackFailed bool
	// typingBusy models another delivery holding the session's typing turn.
	typingBusy bool
	// released counts how often a taken turn was given back.
	released int
}

func (l *fakeLocator) AcquireTyping(_ context.Context, _ string) (func(), bool) {
	if l.typingBusy {
		return nil, false
	}
	return func() { l.released++ }, true
}

func (l *fakeLocator) DtachFallbackSocket(
	_ context.Context,
	_ pkg.DeliveryVerdict,
	_, _ string,
) (string, bool, bool) {
	return l.dtachFallbackSocket, l.dtachFallbackFound, l.dtachFallbackFailed
}

func (l *fakeLocator) Locate(
	_ context.Context,
	delivery *pkg.PaneDelivery,
) (pkg.DeliveryVerdict, int, string) {
	if delivery != nil && l.panesBySession != nil {
		if pane, ok := l.panesBySession[delivery.SessionID]; ok {
			return l.verdict, pane, l.reason
		}
	}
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

	It("spends no retry while another delivery holds the session", func() {
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"pick one\nEnter to select", "working\n"}
		locator.typingBusy = true
		// More cycles than the card's whole allowance of two.
		for i := 0; i < 5; i++ {
			Expect(job.DeliverOnce(context.Background())).To(Succeed())
		}
		Expect(writer.sent).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(0))

		locator.typingBusy = false
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1"}))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
		Expect(locator.released).To(Equal(1))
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

	It("picks the option when the footer is the multi-select dialog's", func() {
		// ⚠️ The multi-select AskUserQuestion dialog draws
		// `↑/↓ to navigate · space to toggle · esc to cancel` and carries no
		// "enter to select" anywhere. Measured on the live board 2026-12-12: six
		// parked sessions, every board answer undeliverable, the panes still
		// showing their menus while the arm recorded `pane N shows no open menu`
		// and gave up after 15 cycles.
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{
			"Which probes should I file?\n" +
				"1. [ ] SC3 restart half\n2. [ ] SC4 hold half\n" +
				"↑/↓ to navigate · space to toggle · esc to cancel\n",
			"working\n",
		}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1"}))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("delivers each card into its own session's pane", func() {
		// Two sessions can show a dialog at once. Each answer must go to the pane
		// of the session that asked it, and must press that card's own option.
		a := answeredMenuItem("item-a", nil)
		a.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		a.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		a.LivenessRef = pkg.LivenessRef("session:aaaaaaaa-2222-3333-4444-555555555555")

		b := answeredMenuItem("item-b", nil)
		b.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		b.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "No"}
		b.LivenessRef = pkg.LivenessRef("session:bbbbbbbb-2222-3333-4444-555555555555")

		store.ReadBoardReturns(pkg.Items{a, b}, nil)
		locator.panesBySession = map[string]int{
			"aaaaaaaa-2222-3333-4444-555555555555": 11,
			"bbbbbbbb-2222-3333-4444-555555555555": 22,
		}
		menu := "Which one?\n↑/↓ to navigate · space to toggle · esc to cancel\n"
		writer.byPane = map[int][]string{
			11: {menu, "working\n"},
			22: {menu, "working\n"},
		}

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.panes).To(Equal([]int{11, 22}))
		Expect(writer.sent).To(Equal([]string{"1", "2"}))
	})

	It("submits a review screen whose Submit row carries no digit", func() {
		// The current review screen draws a bare `Submit` under
		// `4. [ ] Type something else` — no digit and no word "answers", so the
		// row's own digit cannot be read off the screen. Enter is the submit key.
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
			"menu\n↑/↓ to navigate · space to toggle · esc to cancel\n",
			"Review your answers\n1. A: x\n2. B: y\n4. [ ] Type something else\nSubmit\n",
			"done\n",
		}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1", "1", "\r"}))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("submits a review screen whose Submit row carries the cursor glyph", func() {
		// Live 2026-12-14 (pane 13): the selected Submit row is drawn as
		// `  ❯    Submit`. The bare `^\s*Submit\s*$` missed the cursor-prefixed
		// row and the review screen's footer (`enter to confirm`) carries no menu
		// mark, so the arm recorded `delivered` while the menu sat open at Submit.
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "x"}, {Label: "y"}}
		item.AnswerCardinality = pkg.MultipleAnswerCardinality
		item.Answer = &pkg.Answer{
			Kind:   pkg.OptionAnswerKind,
			Values: []string{"x", "y"},
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{
			"menu\n↑/↓ to navigate · space to toggle · esc to cancel\n",
			"Review your answers\n1. [✔] x\n2. [✔] y\n  ❯    Submit\n" +
				"↑/↓ to navigate · enter to confirm · esc to cancel\n",
			"done\n",
		}
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1", "2", "\t", "\r"}))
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
		// ⚠️ The record must be actionable: which session, and where the answer
		// has to be given. A bare "gave up" line tells the operator nothing.
		Expect(storedReason).To(ContainSubstring("session 11111111"))
		Expect(storedReason).To(ContainSubstring("shows no open menu"))
		Expect(storedReason).To(ContainSubstring("answer it in the pane"))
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

// fakeSocketDeliverer records whether the socket route was asked to deliver.
type fakeSocketDeliverer struct {
	calls   int
	handled bool
	verdict pkg.DeliveryVerdict
	reason  string
	itemIDs []pkg.ItemID
}

func (f *fakeSocketDeliverer) Deliver(
	_ context.Context,
	item pkg.Item,
	_ []pkg.MenuQuestion,
) (bool, pkg.DeliveryVerdict, string) {
	f.calls++
	f.itemIDs = append(f.itemIDs, item.ItemID)
	if !f.handled {
		return false, pkg.DeliveryRetry, "not a dtach-attached session"
	}
	return true, f.verdict, f.reason
}

var _ = Describe("menu answer job attached dtach socket route", func() {
	newJob := func(
		locator *fakeLocator,
		socket *fakeSocketDeliverer,
	) (pkg.MenuAnswerJob, *mocks.AttentionStore) {
		store := &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		writer := &fakeMenuWriter{unreadableAfter: -1}
		return pkg.NewMenuAnswerJob(
			store, locator, writer, time.Hour,
			pkg.WithMenuAnswerTimings(0, 2),
			pkg.WithMenuAnswerMaxCycles(2),
			pkg.WithMenuAnswerSocketDelivery(socket),
		), store
	}

	It(
		"delivers through the socket when pane resolution refuses a tty-present dtach session with no pane",
		func() {
			locator := &fakeLocator{
				verdict:             pkg.DeliveryRefuse,
				reason:              "no pane on /dev/ttys061 for session 11111111-2222-3333-4444-555555555555",
				dtachFallbackSocket: "/tmp/cc-test.sock",
				dtachFallbackFound:  true,
			}
			socket := &fakeSocketDeliverer{
				handled: true,
				verdict: pkg.DeliveryOK,
				reason:  "picked green in dtach session 11111111; menu closed",
			}
			job, store := newJob(locator, socket)
			item := answeredMenuItem("item-1", nil)
			item.Options = pkg.AnswerOptions{{Label: "red"}, {Label: "green"}}
			item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "green"}
			store.ReadBoardReturns(pkg.Items{item}, nil)

			Expect(job.DeliverOnce(context.Background())).To(Succeed())
			Expect(socket.calls).To(Equal(1), "the socket route must be tried")
			Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
			_, itemID, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
			Expect(itemID).To(Equal(pkg.ItemID("item-1")))
			Expect(outcome).To(Equal(pkg.DeliveredOutcome))
		},
	)

	It("still refuses with the same reason when the session is not under dtach", func() {
		const reason = "no pane on /dev/ttys061 for session 11111111-2222-3333-4444-555555555555"
		locator := &fakeLocator{
			verdict: pkg.DeliveryRefuse,
			reason:  reason,
		}
		socket := &fakeSocketDeliverer{handled: true, verdict: pkg.DeliveryOK}
		job, store := newJob(locator, socket)
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "red"}, {Label: "green"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "green"}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(
			socket.calls,
		).To(Equal(0), "a session not under dtach must not reach the socket route")
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, storedReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(storedReason).To(ContainSubstring(reason))
	})

	It("retries when the dtach socket lookup failed instead of refusing", func() {
		locator := &fakeLocator{
			verdict:             pkg.DeliveryRefuse,
			reason:              "no pane on /dev/ttys061 for session 11111111-2222-3333-4444-555555555555",
			dtachFallbackFailed: true,
		}
		socket := &fakeSocketDeliverer{handled: true, verdict: pkg.DeliveryOK}
		job, store := newJob(locator, socket)
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "red"}, {Label: "green"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "green"}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(socket.calls).To(Equal(0))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome))
	})

	It("records a refused multi-question socket delivery as failed with its reason", func() {
		const refusal = `menu shows question "Pick a color?", card has "Pick a size?"`
		locator := &fakeLocator{
			verdict:             pkg.DeliveryRefuse,
			reason:              "no pane on /dev/ttys061 for session 11111111-2222-3333-4444-555555555555",
			dtachFallbackSocket: "/tmp/cc-test.sock",
			dtachFallbackFound:  true,
		}
		socket := &fakeSocketDeliverer{
			handled: true,
			verdict: pkg.DeliveryRefuse,
			reason:  refusal,
		}
		job, store := newJob(locator, socket)
		item := answeredMenuItem("item-1", pkg.Questions{
			{
				Tab:     "Color",
				Payload: "Pick a color?",
				Options: pkg.AnswerOptions{{Label: "red"}, {Label: "green"}},
			},
			{
				Tab:     "Size",
				Payload: "Pick a size?",
				Options: pkg.AnswerOptions{{Label: "small"}, {Label: "large"}},
			},
		})
		item.Payload = "Pick a color?\nPick a size?"
		item.Answers = pkg.Answers{
			{Question: "Color", Answer: pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "green"}},
			{Question: "Size", Answer: pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "large"}},
		}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(socket.calls).To(Equal(1))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, itemID, _, outcome, storedReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(itemID).To(Equal(pkg.ItemID("item-1")))
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(storedReason).To(ContainSubstring(refusal))
		Expect(storedReason).To(ContainSubstring("answer it in the pane"))
	})
})

var _ = Describe("menu answer job and permission cards", func() {
	It("never answers a permission card through the menu route", func() {
		store := &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		locator := &fakeLocator{verdict: pkg.DeliveryNoPane, pane: 0}
		writer := &fakeMenuWriter{unreadableAfter: -1}
		socket := &fakeSocketDeliverer{}
		job := pkg.NewMenuAnswerJob(
			store, locator, writer, time.Hour,
			pkg.WithMenuAnswerTimings(0, 2),
			pkg.WithMenuAnswerMaxCycles(2),
			pkg.WithMenuAnswerSocketDelivery(socket),
		)
		// A permission card shaped like a question park: permission mechanism,
		// hook provenance, AskUserQuestion, options and an answer.
		item := answeredMenuItem("perm-1", nil)
		item.AnswerMechanism = pkg.PermissionAnswerMechanism
		item.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		item.AskTool = pkg.AskUserQuestionTool
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(socket.calls).To(Equal(0), "the menu route must never touch a permission card")
		Expect(writer.sent).To(BeEmpty(), "zero keys into a permission prompt")
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(0))
		Expect(store.SettleAnswerCallCount()).To(Equal(0))
	})
})
