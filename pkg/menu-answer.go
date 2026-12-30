// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/attnlog"
)

// menuCancel is the menu's ONLY exit when nothing is picked: it offers no
// "submit nothing" row, so a decline is a cancellation.
//
// ⚠️ It is sent ALONE, never as an arrow-key prefix — `ESC [ B` is the down
// arrow, and a lone ESC is what cancels. Sending an arrow would move the cursor
// instead of closing the menu.
const menuCancel = "\x1b"

// menuMark is the footer an open AskUserQuestion menu draws, in lower case. Its
// presence in the pane is the only proof that the menu this card answers is
// actually showing — without it the arm would type digits into an ordinary
// prompt.
//
// ⚠️ Compared case-insensitively (hasMenuMark), never verbatim. The harness has
// drawn this footer as both `Enter to select` and `enter to select`: Claude Code
// 2.1.341 lowercased it on 2026-12-09, and a verbatim match then reported `pane N
// shows no open menu` on every open menu until the arm gave up — 0 menu
// deliveries for 17 h and 10 lost answers on the board (2026-12-10). A casing
// change alone must never be able to disable delivery again.
const menuMark = "enter to select"

// menuMarkMultiSelect is the footer a MULTI-SELECT dialog draws. It replaces
// `enter to select` entirely: a pick-many question offers no Enter-to-select
// hint, so a match on the single-select footer alone reads every multi-select
// menu as absent.
//
// ⚠️ Measured 2026-12-12: six parked sessions, every board answer undeliverable,
// the panes still showing their menus while the arm recorded `pane N shows no
// open menu` and gave up after 15 cycles — and the board then re-posted an
// unanswerable `park:` card for each of them.
//
// ⚠️ `esc to cancel` is deliberately NOT a mark. It also closes a permission
// modal, and matching it would type option digits into one.
const menuMarkMultiSelect = "space to toggle"

// hasMenuMark reports whether text carries an open menu's footer, ignoring case.
func hasMenuMark(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, menuMark) ||
		strings.Contains(lower, menuMarkMultiSelect)
}

// submitRowPattern finds the review screen's Submit row and the digit that
// submits it. The digit is READ OFF THE SCREEN, never assumed: its value depends
// on how many questions the menu carried.
var submitRowPattern = regexp.MustCompile(`(\d)\.\s+Submit answers`)

// bareSubmitRowPattern finds the CURRENT review screen's Submit row, which
// carries no digit and no word "answers": it is drawn as a bare `Submit` under
// the last option, so there is no key to read off the screen. Enter submits it.
//
// ⚠️ The cursor glyph is optional because the selected row is drawn with it
// (`  ❯    Submit`) — measured live 2026-12-14 in pane 13: the bare
// `^\s*Submit\s*$` missed the cursor-prefixed row, the review screen's footer
// (`enter to confirm`) carries no menu mark, and finishMenu recorded `delivered`
// while the menu sat open at Submit.
var bareSubmitRowPattern = regexp.MustCompile(
	`(?m)^\s*(?:` + composerPromptGlyph + `\s*)?Submit\s*$`,
)

// MenuAnswerInterval is how often the menu arm looks for an answered menu card.
// It matches the prose arm's pace, which is the cadence the board's
// answered -> delivered bar is measured at.
const MenuAnswerInterval = 2 * time.Second

// Defaults for the keystroke loop. They are fields on the job rather than
// package constants so a spec can drive the loop with zero sleeps.
const (
	defaultMenuKeySettle   = 250 * time.Millisecond
	defaultMenuSubmitPolls = 12
	// defaultMenuMaxCycles bounds how many delivery cycles one card may consume
	// before the arm gives up and records a terminal outcome. At the 2 s
	// interval this is 30 s: long enough for a menu still being drawn, short
	// enough that a card whose menu never appears is surfaced instead of being
	// retried silently until the sweep closes it.
	defaultMenuMaxCycles = 15
)

// menuProgress is what the arm remembers about one card across delivery cycles.
//
// ⚠️ `typed` is the at-most-once guard. Re-sending a key sequence is NOT
// idempotent: a multi-select answer re-toggles its boxes (so {1,3} becomes {3}),
// and a free-text answer types a second copy. The Python never hit this because
// it recorded the answer `ok` and stopped; the Go arm retries instead, so it
// must remember that the keys already went in and only re-check the close.
//
// ⚠️ It is IN-MEMORY only. After a process restart the map is empty, so a card
// whose menu is still open is typed once more (the non-idempotent hazard
// returns) and a card that settled `failed` gets another allowance. Both are
// bounded per process and low-frequency (a deploy), and persisting a marker
// would need a second book beside the store's — deliberately not done here.
//
// ⚠️ The map is not evicted. One entry per menu card ever seen, for the process
// lifetime; bounded by the number of distinct answered menu cards, which the
// board's sweep already closes.
type menuProgress struct {
	// keys is the sequence last sent for this card. A DIFFERENT sequence means
	// the operator re-answered the card, which resets the marker — the same rule
	// the prose carrier's retypeGuard applies ("a different answer for the same
	// card wins over the stale marker").
	keys []string
	// typed reports that at least one key has been sent for this sequence.
	typed bool
	// cycles counts how many times the arm has retried this card.
	cycles int
	// retryRecorded reports that this answer's retry is already on the trail, so
	// the record is written once per answer rather than once per cycle.
	retryRecorded bool
	// done marks a card that reached a terminal outcome, so it is not retried.
	done bool
	// submitSent reports that the bare `Submit` row's Enter has been sent. It
	// lives here, not in finishMenu's frame: a retry cycle re-enters finishMenu,
	// and a fresh local guard would send a second Enter into the session's
	// composer.
	submitSent bool
}

// MenuQuestion is one question unit of an open AskUserQuestion menu: the tab the
// board renders, its option labels in render order, and whether it takes several
// picks.
//
// It is a view of the stored Questions/Options rather than a second model: the
// labels come from AnswerOptions and the cardinality from AnswerCardinality, so
// nothing here can disagree with what the board rendered.
type MenuQuestion struct {
	// Tab is the question's tab label, or "" on a single-question menu.
	Tab string
	// Payload is the question text the menu draws above the options. It is the
	// per-question text on a multi-question menu, where the item's own Payload
	// joins every question and cannot be compared with the tab's screen.
	Payload string
	// Labels are the option labels in the order the menu renders them.
	Labels []string
	// Multi reports whether each pick toggles a box rather than selecting and
	// advancing.
	Multi bool
}

// AskUserQuestionTool is the harness tool whose call opens a menu the operator
// answers by keystroke. It is the ONE fact that separates a real menu card from
// a closer that merely carries options for rendering.
const AskUserQuestionTool = "AskUserQuestion"

// MenuQuestionsOf returns the menu's question units for an item, or false when
// the item is not an open AskUserQuestion menu.
//
// ⚠️ Three tests, all load-bearing. A `permission` item is approve-shaped and is
// answered through the wrapper, not by keystrokes. A non-hook item is a card the
// operator answers on the board, which carries options for RENDERING but has no
// menu open in any pane — typing its digit would submit it into whatever prompt
// the session happens to be showing. And an item with neither questions nor
// options was never a menu, so it takes the prose path.
//
// ⚠️ An options-only item is a menu ONLY when its `ask_tool` names
// AskUserQuestion. Options alone cannot carry that claim: a `Stop` closer
// (`👤 You: pick — 1. X · 2. Y`) and a single-question AskUserQuestion both
// arrive as hook + `message` + `options`, and only the second has a menu to type
// into. Before `ask_tool` existed this predicate admitted both, so the menu arm
// waited 15 cycles for a menu a closer never shows and failed the card
// (`gave up after 15 cycles: pane <N> shows no open menu`), losing the
// operator's answer — see the 2026-12-07 board evidence on the task that added
// this field. `questions` remains sufficient on its own: a closer never carries
// question units, so its presence is already proof of a real ask.
//
// ⚠️ Items pushed before `ask_tool` existed carry "" and an options-only ask
// therefore takes the prose path. That is the safe direction: a closer answered
// as prose is delivered, while a menu answered as prose submits text into a
// prompt the session is not showing.
func MenuQuestionsOf(ctx context.Context, item Item) ([]MenuQuestion, bool) {
	if item.AnswerMechanism != MessageAnswerMechanism {
		return nil, false
	}
	if item.ProvenanceClass != HookProvenanceClass {
		return nil, false
	}
	if len(item.Questions) > 0 {
		return questionsToMenu(item.Questions), true
	}
	if len(item.Options) > 0 && item.AskTool == AskUserQuestionTool {
		return []MenuQuestion{{
			Payload: string(item.Payload),
			Labels:  optionLabels(item.Options),
			Multi:   item.AnswerCardinality == MultipleAnswerCardinality,
		}}, true
	}
	return nil, false
}

// questionsToMenu converts stored question units into menu units.
func questionsToMenu(questions Questions) []MenuQuestion {
	menu := make([]MenuQuestion, 0, len(questions))
	for _, question := range questions {
		menu = append(menu, MenuQuestion{
			Tab:     question.Tab,
			Payload: string(question.Payload),
			Labels:  optionLabels(question.Options),
			Multi:   question.Cardinality == MultipleAnswerCardinality,
		})
	}
	return menu
}

// optionLabels projects the labels off an option list.
func optionLabels(options AnswerOptions) []string {
	labels := make([]string, 0, len(options))
	for _, option := range options {
		labels = append(labels, option.Label)
	}
	return labels
}

// MenuDigits returns the key presses that answer the menu, in order, or an error
// naming why the answer cannot be keyed.
//
// Every sequence was measured on live menus:
//
//	option, single   its digit — selects and advances at once
//	option, multiple each digit toggles its box (the cursor stays), then Tab
//	                 leaves the question for the next tab / the review screen
//	text             the "Type something." row's digit (labels + 1) opens the
//	                 input, the text is typed, Enter commits and advances
//	skip             Tab — leaves the question unanswered
//	decline          a lone ESC — EVERY question was skipped, so the whole ask is
//	                 cancelled and the gate is RELEASED rather than left waiting
//
// No ARROW key is ever produced: arrows are `ESC [ B`-style sequences and the
// lone ESC that cancels a menu is their prefix.
func MenuDigits(
	ctx context.Context,
	questions []MenuQuestion,
	answers Answers,
	single *Answer,
) ([]string, error) {
	if len(questions) == 0 {
		return nil, errors.Errorf(ctx, "no questions to answer")
	}
	units := menuUnits(questions, answers, single)
	// A decline must RELEASE the gate, not leave it waiting. Every question
	// answered `skip` — the board's Dismiss — means the operator declined the
	// whole ask, and with nothing picked the menu's only exit is Esc. Measured:
	// the answer was recorded `skip`, the card read `answered`, and the menu was
	// STILL open at T+5min, so the worker waited on a gate the operator had
	// already declined.
	if allExplicitSkip(units) {
		return []string{menuCancel}, nil
	}
	// An absent unit (the board sent no entry for that question) is not the
	// operator declining — it falls through to the per-question refusal below.
	if allAbsentOrSkip(units) {
		return nil, errors.Errorf(
			ctx,
			"every question was skipped or left unanswered — nothing to deliver",
		)
	}
	keys := make([]string, 0, len(questions)+2)
	for i, question := range questions {
		next, err := questionKeys(ctx, question, units[i], len(questions) > 1)
		if err != nil {
			return nil, err
		}
		keys = append(keys, next...)
	}
	return keys, nil
}

// menuUnits pairs each question with the answer that belongs to it.
//
// A single-question menu reads the item's own Answer; a multi-question menu
// pairs by tab, because that is how the store keys per-question answers.
func menuUnits(questions []MenuQuestion, answers Answers, single *Answer) []*Answer {
	if len(questions) == 1 && len(answers) == 0 {
		return []*Answer{single}
	}
	byTab := make(map[string]*Answer, len(answers))
	for i := range answers {
		byTab[answers[i].Question] = &answers[i].Answer
	}
	units := make([]*Answer, 0, len(questions))
	for _, question := range questions {
		units = append(units, byTab[question.Tab])
	}
	return units
}

// allExplicitSkip reports whether every question was answered with an explicit
// skip.
func allExplicitSkip(units []*Answer) bool {
	for _, unit := range units {
		if unit == nil || unit.Kind != SkipAnswerKind {
			return false
		}
	}
	return true
}

// allAbsentOrSkip reports whether no question carries answer content.
func allAbsentOrSkip(units []*Answer) bool {
	for _, unit := range units {
		if unit != nil && unit.Kind != "" && unit.Kind != SkipAnswerKind {
			return false
		}
	}
	return true
}

// questionKeys returns the key presses for one question.
func questionKeys(
	ctx context.Context,
	question MenuQuestion,
	unit *Answer,
	multiQuestion bool,
) ([]string, error) {
	name := questionName(question.Tab)
	kind := AnswerKind("")
	if unit != nil {
		kind = unit.Kind
	}
	// The board sends an entry only for questions the operator answered, so an
	// absent entry on a multi-question menu is a question left alone — Tab past
	// it exactly like an explicit skip. On a single-question menu it stays
	// absent, which the refusal below reports.
	if kind == "" && multiQuestion {
		kind = SkipAnswerKind
	}
	switch kind {
	case SkipAnswerKind:
		return []string{"\t"}, nil
	case TextAnswerKind:
		return textKeys(ctx, name, question, unit)
	case OptionAnswerKind:
		return optionKeys(ctx, name, question, unit)
	default:
		return nil, errors.Errorf(
			ctx,
			"%s was answered with %s — not keyed",
			name,
			kindOrNothing(kind),
		)
	}
}

// textKeys returns the key presses for a free-text answer.
func textKeys(
	ctx context.Context,
	name string,
	question MenuQuestion,
	unit *Answer,
) ([]string, error) {
	text := strings.TrimSpace(unit.Value)
	if text == "" {
		return nil, errors.Errorf(ctx, "%s: free-text answer is empty", name)
	}
	// The "Type something." row sits one past the options, and a row above 9 has
	// no single digit to press.
	row := len(question.Labels) + 1
	if row > 9 {
		return nil, errors.Errorf(ctx, "%s: the free-text row %d has no single digit", name, row)
	}
	typed := strings.NewReplacer("\r", " ", "\n", " / ").Replace(text)
	return []string{strconv.Itoa(row), typed, "\r"}, nil
}

// optionKeys returns the key presses for a pick-one or pick-many answer.
func optionKeys(
	ctx context.Context,
	name string,
	question MenuQuestion,
	unit *Answer,
) ([]string, error) {
	picks := unit.Values
	if len(picks) == 0 {
		picks = []string{unit.Value}
	}
	digits := make([]string, 0, len(picks))
	for _, label := range picks {
		index := indexOfLabel(question.Labels, label)
		if index < 0 {
			return nil, errors.Errorf(ctx, "%s: answer %q is not one of its options", name, label)
		}
		if index+1 > 9 {
			return nil, errors.Errorf(ctx, "%s: option %d has no single digit", name, index+1)
		}
		digits = append(digits, strconv.Itoa(index+1))
	}
	if question.Multi {
		// Tab leaves the question once its boxes are toggled.
		return append(digits, "\t"), nil
	}
	if len(digits) == 1 {
		return digits, nil
	}
	return nil, errors.Errorf(
		ctx,
		"%s is single-select but was answered with %d options",
		name,
		len(digits),
	)
}

// indexOfLabel returns the label's position, or -1.
func indexOfLabel(labels []string, label string) int {
	for i, candidate := range labels {
		if candidate == label {
			return i
		}
	}
	return -1
}

// questionName names a question in an error, so a refusal reads correctly for
// both a tabbed menu and a single-question one.
func questionName(tab string) string {
	if tab == "" {
		return "the question"
	}
	return tab
}

// kindOrNothing renders an absent answer kind for an error message.
func kindOrNothing(kind AnswerKind) string {
	if kind == "" {
		return "nothing"
	}
	return string(kind)
}

// MenuAnswerJob picks the board's options in an open AskUserQuestion menu.
//
// ⚠️ It is LIVE KEYBOARD AUTOMATION: every key press goes into a session that is
// blocked on the operator. That is why the plan is computed in full before a
// single key is sent — a partial sequence would leave the menu half-answered
// with no way to undo it.
type MenuAnswerJob interface {
	// Run answers menu cards until the context is cancelled. It logs and
	// continues on a failed cycle, because a missed delivery costs one interval.
	Run(ctx context.Context) error

	// DeliverOnce runs one menu cycle. It is a seam so a spec can drive a cycle
	// deterministically instead of racing a ticker.
	DeliverOnce(ctx context.Context) error
}

// MenuAnswerOption customises the job at construction.
type MenuAnswerOption func(*menuAnswerJob)

// WithMenuAnswerTimings overrides the keystroke loop's pace.
//
// It exists for specs: the loop's SHAPE is what a spec pins, and a spec that
// waited the real 250 ms settle and 12 submit polls per case would take minutes.
// A zero keySettle is legal — the loop still polls submitPolls times.
func WithMenuAnswerTimings(keySettle time.Duration, submitPolls int) MenuAnswerOption {
	return func(job *menuAnswerJob) {
		job.keySettle = keySettle
		job.submitPolls = submitPolls
	}
}

// WithMenuAnswerMaxCycles overrides how many retries one card may consume
// before the arm records a terminal outcome.
func WithMenuAnswerMaxCycles(cycles int) MenuAnswerOption {
	return func(job *menuAnswerJob) {
		job.maxCycles = cycles
	}
}

// WithMenuAnswerHeadlessDelivery sets the arm that carries an answer into a
// session with no pane.
//
// ⚠️ It is an option rather than a constructor parameter so the arm's shape
// stays readable at the call site, but it is not optional in practice: without
// it a pane-less session's answer is dropped, which is the defect this arm
// exists to remove.
func WithMenuAnswerHeadlessDelivery(headless HeadlessAnswerDeliverer) MenuAnswerOption {
	return func(job *menuAnswerJob) {
		job.headless = headless
	}
}

// WithMenuAnswerSocketDelivery sets the arm that carries an answer into a
// dtach-attached session with no WezTerm pane.
func WithMenuAnswerSocketDelivery(socket MenuSocketDeliverer) MenuAnswerOption {
	return func(job *menuAnswerJob) {
		job.socket = socket
	}
}

// WithMenuAnswerSignaller sets the helper that emits the ANSWERED signal after
// a card is delivered.
func WithMenuAnswerSignaller(signaller AnsweredSignaller) MenuAnswerOption {
	return func(job *menuAnswerJob) {
		job.signaller = signaller
	}
}

// NewMenuAnswerJob creates the menu arm.
//
// The locator and the writer are separate because the pane is resolved by the
// same lease logic the prose carrier uses, while the keys are typed by the
// writer — sharing one copy of the resolution rather than a second guess at
// which pane a recycled id now names.
func NewMenuAnswerJob(
	store AttentionStore,
	locator PaneLocator,
	writer PaneTextWriter,
	interval time.Duration,
	options ...MenuAnswerOption,
) MenuAnswerJob {
	job := &menuAnswerJob{
		store:       store,
		locator:     locator,
		writer:      writer,
		interval:    interval,
		keySettle:   defaultMenuKeySettle,
		submitPolls: defaultMenuSubmitPolls,
		maxCycles:   defaultMenuMaxCycles,
		progress:    make(map[ItemID]*menuProgress),
	}
	for _, option := range options {
		option(job)
	}
	return job
}

type menuAnswerJob struct {
	store       AttentionStore
	locator     PaneLocator
	writer      PaneTextWriter
	headless    HeadlessAnswerDeliverer
	socket      MenuSocketDeliverer
	signaller   AnsweredSignaller
	interval    time.Duration
	keySettle   time.Duration
	submitPolls int
	maxCycles   int
	// progress is per-card state. Run drives DeliverOnce serially, so it needs
	// no lock; a spec that calls DeliverOnce directly is single-goroutine too.
	progress map[ItemID]*menuProgress
}

// progressOf returns the card's progress record, creating it on first sighting.
func (j *menuAnswerJob) progressOf(id ItemID) *menuProgress {
	if progress, ok := j.progress[id]; ok {
		return progress
	}
	progress := &menuProgress{}
	j.progress[id] = progress
	return progress
}

// Run answers menu cards until the context is cancelled.
func (j *menuAnswerJob) Run(ctx context.Context) error {
	if j.interval <= 0 {
		return errors.Errorf(ctx, "menu answer interval must be positive")
	}
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("job=attention-watcher action=menu stopped")
			return nil
		case <-ticker.C:
			if err := j.DeliverOnce(ctx); err != nil {
				glog.Warningf("job=attention-watcher action=menu_cycle_error error=%v", err)
			}
		}
	}
}

// DeliverOnce answers every answered menu card that has not yet been delivered.
func (j *menuAnswerJob) DeliverOnce(ctx context.Context) error {
	items, err := j.store.ReadBoard(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "read board failed")
	}
	// ⚠️ Reports for THESE items, not DeliveryAttempts: that read scans the whole
	// attempts bucket, which has no delete path and grows with every card the
	// store has ever held. Same unbounded two-second scan the delivery arm had.
	reports, err := j.store.DeliveryReports(ctx, items)
	if err != nil {
		return errors.Wrap(ctx, err, "read delivery reports failed")
	}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil
		}
		questions, ok := j.menuDeliverable(ctx, item, reports)
		if !ok {
			continue
		}
		j.deliver(ctx, item, questions)
	}
	return nil
}

// dtachFallbackLocator is implemented by a PaneLocator that can tell whether a
// pane refusal is the "session has a tty but no pane" shape a dtach socket can
// carry. The menu arm asks it before treating a DeliveryRefuse as terminal.
type dtachFallbackLocator interface {
	DtachFallbackSocket(
		ctx context.Context,
		verdict DeliveryVerdict,
		why, sessionID string,
	) (socket string, ok bool, failed bool)
}

// menuDeliverable reports whether the item is an answered menu card this arm
// should answer, returning its question units.
func (j *menuAnswerJob) menuDeliverable(
	ctx context.Context,
	item Item,
	reports map[ItemID]*DeliveryReport,
) ([]MenuQuestion, bool) {
	if !cardAnswered(item) || item.AnsweredAt == nil {
		return nil, false
	}
	// The originate arm settled this one; the session has already moved on.
	if item.AnsweredBy == attentionWatcherAnsweredBy {
		return nil, false
	}
	if report, ok := reports[item.ItemID]; ok && report != nil && report.Status == DeliveredStatus {
		return nil, false
	}
	if _, ok := itemSessionID(ctx, item); !ok {
		return nil, false
	}
	questions, ok := MenuQuestionsOf(ctx, item)
	if !ok {
		return nil, false
	}
	return questions, true
}

// deliver answers one menu card and records what it observed.
func (j *menuAnswerJob) deliver(
	ctx context.Context,
	item Item,
	questions []MenuQuestion,
) {
	progress := j.progressOf(item.ItemID)
	if menuHandledElsewhere(item) {
		if progress.done {
			return
		}
		// The board's corner X: the operator handled the card elsewhere and only
		// wanted it off the board. Nothing is typed, and `held` records that a rule
		// declined on purpose — `failed` would put an undeliverable card in front of
		// the operator for a gate nothing failed on.
		// Nothing was typed and no target was resolved: the arm declined before
		// looking the session up, so the record carries no target.
		j.settle(ctx, item, progress, HeldOutcome, "answer hidden — handled elsewhere", "")
		return
	}
	keys, err := MenuDigits(ctx, questions, item.Answers, item.Answer)
	if err != nil {
		if progress.done {
			return
		}
		// The keys never resolved, so no session was looked up: no target.
		j.settle(ctx, item, progress, FailedOutcome, err.Error(), "")
		return
	}
	// A different key sequence means the operator re-answered the card. The stale
	// at-most-once marker must not suppress the new answer, exactly as the prose
	// carrier lets a different answer win over its pending marker.
	if !sameKeys(progress.keys, keys) {
		progress.keys = keys
		progress.typed = false
		// ⚠️ Cleared with `typed`: a re-answer types a NEW key sequence, and its
		// review screen still needs its Enter. Left set, a re-answered bare-`Submit`
		// menu never submits and the card settles `failed` (bot review, #555).
		progress.submitSent = false
		progress.cycles = 0
		progress.retryRecorded = false
		progress.done = false
	}
	if progress.done {
		return
	}
	sessionID, ok := itemSessionID(ctx, item)
	if !ok {
		return
	}
	// ⚠️ Taken before the pane is resolved and held for the whole key sequence,
	// so no line can be typed between two keys. A busy session is not a retry:
	// counting it would let another delivery use up the card's allowance.
	release, ok := j.locator.AcquireTyping(ctx, sessionID)
	if !ok {
		glog.V(2).Infof(
			"job=attention-watcher action=menu item=%s verdict=%s", item.ItemID, DeliveryBusy,
		)
		return
	}
	defer release()
	j.answerMenu(ctx, item, questions, keys, progress, sessionID)
}

// answerMenu resolves the session's pane and answers the menu there. The caller
// holds the session's typing turn.
func (j *menuAnswerJob) answerMenu(
	ctx context.Context,
	item Item,
	questions []MenuQuestion,
	keys []string,
	progress *menuProgress,
	sessionID string,
) {
	// Pane 0 makes the locator resolve the pane from the session's own tty,
	// which is the correct path for a card whose recorded pane was never ours.
	delivery := &PaneDelivery{
		SessionID:       sessionID,
		StoreItemID:     string(item.ItemID),
		AnswerMechanism: item.AnswerMechanism,
	}
	verdict, pane, reason := j.locator.Locate(ctx, delivery)
	if verdict != DeliveryOK {
		switch verdict {
		case DeliveryRefuse:
			j.handleRefuse(ctx, item, progress, questions, sessionID, verdict, reason)
		case DeliveryNoPane:
			j.handleNoPane(ctx, item, progress, questions, reason, sessionID)
		case DeliveryResolved:
			// The gate was already gone when the arm looked. It DID pick the answer
			// up, so an absent record would derive as "no arm ever attempted it",
			// which is untrue — `held` is the honest outcome.
			j.settle(ctx, item, progress, HeldOutcome, reason, sessionID)
		default:
			j.retry(ctx, item, progress, reason, sessionID)
		}
		return
	}
	verdict, reason = j.answerOnce(ctx, pane, keys, progress)
	switch verdict {
	case DeliveryOK:
		j.settle(ctx, item, progress, DeliveredOutcome, reason, sessionID)
	case DeliveryRefuse:
		j.settle(ctx, item, progress, FailedOutcome, reason, sessionID)
	default:
		if strings.Contains(reason, "shows no open menu") && progress.cycles+1 >= j.maxCycles {
			j.logPaneTail(ctx, pane, item)
		}
		j.retry(ctx, item, progress, reason, sessionID)
	}
}

// logPaneTail logs the last lines of the pane when the arm is about to give up
// reporting no open menu, with secret-shaped strings scrubbed. An open menu
// read as closed cannot be explained without what the pane actually drew.
func (j *menuAnswerJob) logPaneTail(ctx context.Context, pane int, item Item) {
	text, ok := j.writer.Text(ctx, pane)
	if !ok {
		return
	}
	glog.V(2).Infof(
		"job=attention-watcher action=menu_pane_tail item=%s pane=%d tail=%q",
		item.ItemID,
		pane,
		paneTail(text),
	)
}

// paneTail returns the last lines of a pane's text, scrubbed.
func paneTail(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > 10 {
		lines = lines[len(lines)-10:]
	}
	return attnlog.ScrubDetail(strings.Join(lines, "\n"))
}

// handleNoPane carries an answer into a session with no pane: the dtach socket
// route when the session is dtach-attached, else the headless arm.
//
// ⚠️ A pane-less session is pane-less by construction — the normal shape for
// every headless `sdk-cli` worker — so the keys have nowhere to go. It used to
// settle quietly here, which recorded nothing and delivered nothing: the
// operator's answer was dropped and the worker re-asked the identical question.
// The wrapper owns that child's stdin, so the answer goes there instead.
//
// A dtach-attached session with no WezTerm pane is the other shape: the menu is
// visible in the attached terminal, so the socket arm types the pick through the
// dtach socket after a winch verified-view capture.
func (j *menuAnswerJob) handleNoPane(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	questions []MenuQuestion,
	reason, sessionID string,
) {
	if j.deliverSocket(ctx, item, progress, questions, sessionID) {
		return
	}
	j.deliverHeadless(ctx, item, progress, reason)
}

// handleRefuse handles a DeliveryRefuse verdict: the dtach socket route when
// the refusal is the tty-present/no-pane shape, the headless resume for a
// reaped headless worker, else the refusal itself.
func (j *menuAnswerJob) handleRefuse(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	questions []MenuQuestion,
	sessionID string,
	verdict DeliveryVerdict,
	reason string,
) {
	if j.deliverSocketOnRefusal(
		ctx, item, progress, questions, sessionID, verdict, reason,
	) {
		return
	}
	// ⚠️ A refusal is not always undeliverable. When the session is GONE,
	// the pane carrier cannot tell a reaped headless worker from a reaped
	// tab session: the discriminator it reads (`Entrypoint`) lives in the
	// session registry, whose record is deleted on exit. The spawn ledger
	// (mode) and the transcript's last entrypoint (`cli` vs `sdk-cli`) tell
	// them apart, so only a session that reads headless is resumed here. A
	// dead TAB session keeps this refusal, which is what SC3 requires; the
	// reason names the missing record so the operator sees why on the first
	// attempt.
	if j.headless != nil {
		check := j.headless.CanResume(ctx, sessionID)
		switch {
		case check.OK:
			j.deliverHeadless(ctx, item, progress, reason)
			return
		case check.Retry:
			// The evidence could not be read — unknown, not missing. Retry within
			// the item's bound rather than refusing the answer for good.
			j.retry(ctx, item, progress, "headless resume pending: "+check.Reason, sessionID)
			return
		default:
			reason += " — and the session cannot be resumed through the headless path: " + check.Reason
		}
	}
	j.settle(ctx, item, progress, FailedOutcome, reason, sessionID)
}

// deliverSocket attempts the dtach socket route and reports whether it handled
// the card (false when the session is not dtach-attached).
func (j *menuAnswerJob) deliverSocket(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	questions []MenuQuestion,
	sessionID string,
) bool {
	if j.socket == nil {
		return false
	}
	handled, verdict, socketReason := j.socket.Deliver(ctx, item, questions)
	if !handled {
		return false
	}
	j.settleSocketVerdict(ctx, item, progress, verdict, socketReason, sessionID)
	return true
}

// deliverSocketOnRefusal carries a card through the dtach socket route when the
// pane refusal is the "session has a tty but no pane" shape. A malformed target
// or a session not under dtach is left to the ordinary refusal path; a failed
// dtach lookup is retried instead of refusing the answer.
func (j *menuAnswerJob) deliverSocketOnRefusal(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	questions []MenuQuestion,
	sessionID string,
	verdict DeliveryVerdict,
	reason string,
) bool {
	if j.socket == nil {
		return false
	}
	fallback, ok := j.locator.(dtachFallbackLocator)
	if !ok {
		return false
	}
	_, found, failed := fallback.DtachFallbackSocket(ctx, verdict, reason, sessionID)
	if failed {
		j.retry(
			ctx,
			item,
			progress,
			"dtach socket lookup failed for session "+shortID(sessionID)+" — retrying",
			sessionID,
		)
		return true
	}
	if !found {
		return false
	}
	handled, socketVerdict, socketReason := j.socket.Deliver(ctx, item, questions)
	if !handled {
		return false
	}
	j.settleSocketVerdict(ctx, item, progress, socketVerdict, socketReason, sessionID)
	return true
}

// settleSocketVerdict records the socket route's verdict on the card.
func (j *menuAnswerJob) settleSocketVerdict(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	verdict DeliveryVerdict,
	reason, sessionID string,
) {
	switch verdict {
	case DeliveryOK:
		j.settle(ctx, item, progress, DeliveredOutcome, reason, sessionID)
	case DeliveryRefuse:
		j.settle(ctx, item, progress, FailedOutcome, reason, sessionID)
	default:
		j.retry(ctx, item, progress, reason, sessionID)
	}
}

// answerOnce sends the keys on the first cycle and only re-checks the close on
// every later one.
//
// ⚠️ The `progress.typed` guard is load-bearing. Re-sending the sequence is not
// idempotent: a multi-select re-toggles (so {1,3} becomes {3}) and a free-text
// answer types a second copy. It is also set BEFORE the first key goes in, so a
// mid-sequence send failure leaves the card marked typed rather than half-typed
// and re-sent from the start.
func (j *menuAnswerJob) answerOnce(
	ctx context.Context,
	pane int,
	keys []string,
	progress *menuProgress,
) (DeliveryVerdict, string) {
	if progress.typed {
		return j.finishMenu(ctx, pane, keys, progress)
	}
	text, ok := j.writer.Text(ctx, pane)
	if !ok {
		// An unreadable pane proves nothing — it is not evidence that the menu is
		// gone, and treating it as closed would record a delivery that never
		// happened.
		return DeliveryRetry, "pane " + strconv.Itoa(pane) + " unreadable"
	}
	if !hasMenuMark(text) {
		// Nothing typed: the menu is not showing (yet). Retry rather than refuse —
		// the pane may still be drawing it, and a refusal would drop the answer.
		return DeliveryRetry, "pane " + strconv.Itoa(pane) + " shows no open menu"
	}
	progress.typed = true
	for _, key := range keys {
		if err := j.writer.SendText(ctx, pane, key); err != nil {
			return DeliveryRetry, "send-text into pane " + strconv.Itoa(pane) + " failed"
		}
		// A multi-character key (a typed answer) needs longer to draw than a
		// single digit, so the settle time scales with the key's length.
		settle := j.keySettle * 2
		if len(key) > 1 {
			settle = j.keySettle * 4
		}
		time.Sleep(settle)
	}
	return j.finishMenu(ctx, pane, keys, progress)
}

// retry logs a cycle that delivered nothing, records that this arm looked, and
// gives up once the card has had its allowance, so a card whose menu never
// appears is surfaced rather than retried silently until the sweep closes it.
//
// ⚠️ The record is written on the FIRST retry of an answer, not only on the
// give-up. The allowance is bounded by THIS process's memory and by the card's
// own lifetime, and a card that closes — the board answer's own close event
// arrives within seconds — stops being deliverable before the allowance is
// spent. Measured 2026-11-18: five menu cards closed 5–21 s after their answer
// with 2–11 retries logged and no record written, so the lost-answer counter
// counted every one of them as *no arm ever looked*.
func (j *menuAnswerJob) retry(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	reason string,
	targetSession string,
) {
	progress.cycles++
	glog.V(2).Infof(
		"job=attention-watcher action=menu item=%s verdict=%s reason=%q",
		item.ItemID,
		DeliveryRetry,
		reason,
	)
	j.recordRetry(ctx, item, progress, targetSession)
	if progress.cycles < j.maxCycles {
		return
	}
	j.settle(
		ctx,
		item,
		progress,
		FailedOutcome,
		"gave up after "+strconv.Itoa(progress.cycles)+" cycles: "+reason,
		targetSession,
	)
}

// recordRetry writes the trail entry for a menu card this arm looked at and
// could not answer yet, once per answer.
//
// ⚠️ `retried`, not `failed`: the menu not having drawn yet is the normal shape
// for the first cycle or two, and the give-up path above still writes `failed`
// when the allowance is spent.
//
// ⚠️ A failed write clears the marker so the next cycle retries it, the same rule
// settle follows: the read surface derives `never_attempted` from the record's
// ABSENCE, so a record that never landed must not be treated as written.
func (j *menuAnswerJob) recordRetry(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	targetSession string,
) {
	if progress.retryRecorded {
		return
	}
	if !j.recordAttempt(ctx, item, RetriedOutcome, "", targetSession) {
		return
	}
	progress.retryRecorded = true
}

// settle records the card's terminal outcome and stops any further cycles.
//
// ⚠️ The card is marked done only AFTER the record is on disk. Marking first and
// then swallowing a failed write lost the record for the rest of the process's
// life: the read surface derives `never_attempted` from the record's ABSENCE, so
// a delivered answer whose write failed read as one no arm ever looked at, while
// this arm had already stopped looking. The Python watcher pinned the same rule
// (`test_attention_watcher_no_target.py`, "a failed record write leaves the card
// unmarked for retry"). Re-entering settle is safe: nothing is typed here, and
// the typing itself is guarded by progress.typed.
func (j *menuAnswerJob) settle(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) {
	if outcome == FailedOutcome {
		// ⚠️ A bare `gave up after 15 cycles: pane 12 shows no open menu` tells the
		// operator nothing they can act on. Name the session and the question, and
		// say where the answer has to be given (2026-12-12).
		reason = deliveryRecoveryReason(item, reason)
	}
	if !j.recordAttempt(ctx, item, outcome, reason, targetSession) {
		return
	}
	progress.done = true
	glog.V(2).Infof(
		"job=attention-watcher action=menu item=%s verdict=%s reason=%q",
		item.ItemID,
		outcome,
		reason,
	)
	// Signal only for a delivered card, and only after the delivered outcome is
	// on record. The held outcome written for a card handled elsewhere never
	// signals.
	if outcome == DeliveredOutcome {
		// ⚠️ Settle the HELD card: since 2026-12-12 a deliverable answer stays open
		// (held) until an arm observes delivery, and this arm typed the keys.
		if _, err := j.store.SettleAnswer(ctx, item.ItemID); err != nil {
			glog.Warningf(
				"job=attention-watcher action=menu_settle_error item=%s error=%v",
				item.ItemID,
				err,
			)
		}
	}
	if outcome == DeliveredOutcome && j.signaller != nil {
		if sessionID, ok := itemSessionID(ctx, item); ok {
			j.signaller.Signal(ctx, sessionID, item)
		}
	}
}

// deliverHeadless carries the answer into a session that has no pane.
//
// ⚠️ A pending answer STAYS pending: the card is not marked done, so the next
// cycle retries it. Only a terminal outcome from the headless arm — delivered,
// failed for good, or expired — stops this arm, which is what makes the retry
// bounded by the item's own deadline rather than by this loop's allowance.
func (j *menuAnswerJob) deliverHeadless(
	ctx context.Context,
	item Item,
	progress *menuProgress,
	reason string,
) {
	if j.headless == nil {
		// No arm can carry it on this host: nothing was attempted and nothing
		// failed, so this keeps the old quiet settle rather than recording a
		// failure the arm never experienced.
		j.settleQuietly(item, progress, DeliveryNoPane, reason)
		return
	}
	if j.headless.DeliverHeadless(ctx, item).Terminal {
		progress.done = true
	}
}

// submitReviewRow submits a review screen and reports whether the pane showed
// one. Two generations are accepted: the older `N. Submit answers` row, whose
// own digit is read off the screen, and the current bare `Submit` row, which
// Enter submits.
//
// ⚠️ The bare Submit is sent at most once, guarded on `progress` so it survives
// a retry cycle. A repeated Enter on a review screen that is slow to redraw
// submits twice, and the second one lands in the session's composer as a bare
// prompt.
func (j *menuAnswerJob) submitReviewRow(
	ctx context.Context,
	pane int,
	text string,
	progress *menuProgress,
) bool {
	if submit := submitRowPattern.FindAllStringSubmatch(text, -1); len(submit) > 0 {
		// The row's own digit, read off the screen — the last match wins, as the
		// review screen renders the Submit row once at its foot.
		if err := j.writer.SendText(ctx, pane, submit[len(submit)-1][1]); err != nil {
			glog.V(2).Infof("send submit into pane %d failed: %v", pane, err)
		}
		return true
	}
	if !bareSubmitRowPattern.MatchString(text) {
		return false
	}
	if !progress.submitSent {
		progress.submitSent = true
		if err := j.writer.SendText(ctx, pane, "\r"); err != nil {
			glog.V(2).Infof("send submit into pane %d failed: %v", pane, err)
		}
	}
	return true
}

// deliveryRecoveryReason turns a failure reason into something the operator can
// act on: which session, which question, and where the answer must be given.
func deliveryRecoveryReason(item Item, reason string) string {
	session := strings.TrimPrefix(string(item.LivenessRef), "session:")
	if len(session) > 8 {
		session = session[:8]
	}
	out := "session " + session
	if question := firstLine(string(item.Payload)); question != "" {
		out += " (" + question + ")"
	}
	return out + ": " + reason + " — answer it in the pane"
}

// firstLine is a payload's first line, bounded so a heredoc body cannot become
// the failure record.
func firstLine(text string) string {
	line := text
	if index := strings.IndexByte(line, '\n'); index >= 0 {
		line = line[:index]
	}
	line = strings.TrimSpace(line)
	runes := []rune(line)
	if len(runes) > 80 {
		return string(runes[:80]) + "…"
	}
	return line
}

// settleQuietly marks the card terminal WITHOUT recording an attempt.
//
// It is for the verdicts that mean "nothing was attempted and nothing failed": a
// pane-less session, or a gate that is already resolved. The store has no
// outcome for "not ours to deliver", and recording `failed` would render an
// undeliverable card for a failure that did not happen — the normal shape for
// every headless `sdk-cli` session's cards.
func (j *menuAnswerJob) settleQuietly(
	item Item,
	progress *menuProgress,
	verdict DeliveryVerdict,
	reason string,
) {
	progress.done = true
	glog.V(2).Infof(
		"job=attention-watcher action=menu item=%s verdict=%s reason=%q",
		item.ItemID,
		verdict,
		reason,
	)
}

// sameKeys reports whether two key sequences are identical.
func sameKeys(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// menuHandledElsewhere reports whether the operator closed the card with the
// board's corner X, which writes a `hidden` answer meaning "handled elsewhere,
// deliver nothing".
func menuHandledElsewhere(item Item) bool {
	if item.Answer != nil && item.Answer.Kind == HiddenAnswerKind {
		return true
	}
	if len(item.Answers) == 0 {
		return false
	}
	for _, answer := range item.Answers {
		if answer.Kind != HiddenAnswerKind {
			return false
		}
	}
	return true
}

// finishMenu submits a multi-question menu's review screen, then confirms the
// menu closed.
//
// The review screen ("Review your answers" / "N. Submit answers") carries no
// `Enter to select`, so the Submit row is looked for FIRST — checking the mark
// first reported "closed" while the review screen sat unsubmitted.
//
// ⚠️ It returns `retry`, not `ok`, when the menu is still open after the submit
// loop. The Python arm returned `ok` there, which recorded the answer
// `delivered` while the session stayed blocked on a gate nobody had answered —
// the exact false-`ok` failure the Go delivery path exists to remove.
func (j *menuAnswerJob) finishMenu(
	ctx context.Context,
	pane int,
	keys []string,
	progress *menuProgress,
) (DeliveryVerdict, string) {
	cancelled := len(keys) == 1 && keys[0] == menuCancel
	picked := describeKeys(keys)
	for i := 0; i < j.submitPolls; i++ {
		if err := ctx.Err(); err != nil {
			return DeliveryRetry, "context cancelled while confirming the menu closed"
		}
		text, ok := j.writer.Text(ctx, pane)
		if !ok {
			// ⚠️ An unreadable pane is NOT a closed menu. Substituting "" would
			// contain neither the submit row nor the mark, so the very first poll
			// would report the menu closed and record a delivery that never
			// happened — the false-`ok` failure this arm exists to avoid.
			return DeliveryRetry, "pane " + strconv.Itoa(pane) + " unreadable"
		}
		if j.submitReviewRow(ctx, pane, text, progress) {
			time.Sleep(j.keySettle * 2)
			continue
		}
		if !hasMenuMark(text) {
			if cancelled {
				return DeliveryOK, "cancelled the menu in pane " + strconv.Itoa(
					pane,
				) + " — gate released as a decline"
			}
			return DeliveryOK, "picked " + picked + " in pane " + strconv.Itoa(
				pane,
			) + "; menu closed"
		}
		time.Sleep(j.keySettle * 2)
	}
	if cancelled {
		return DeliveryRetry, "cancelled the menu in pane " + strconv.Itoa(
			pane,
		) + ", but it is still open"
	}
	return DeliveryRetry, "picked " + picked + " in pane " + strconv.Itoa(
		pane,
	) + ", but the menu is still open"
}

// describeKeys renders a key sequence for a log reason.
func describeKeys(keys []string) string {
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		switch key {
		case "\t":
			parts = append(parts, "Tab")
		case "\r":
			parts = append(parts, "Enter")
		case menuCancel:
			parts = append(parts, "Esc")
		default:
			if len(key) == 1 {
				parts = append(parts, key)
			} else {
				parts = append(parts, "<text>")
			}
		}
	}
	return strings.Join(parts, "/")
}

// recordAttempt writes the trail entry, reporting whether it was written: the
// keys have already been sent, and a missing trail entry must not read as a
// failed delivery — but it must not read as a written record either, which is
// what settle keys the card's terminal marker on.
func (j *menuAnswerJob) recordAttempt(
	ctx context.Context,
	item Item,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) bool {
	if _, err := j.store.RecordAttemptWithReason(
		ctx,
		item.ItemID,
		attentionWatcherCarrier,
		outcome,
		reason,
		targetSession,
	); err != nil {
		glog.Warningf(
			"job=attention-watcher action=menu_attempt_error item=%s outcome=%s error=%v",
			item.ItemID,
			outcome,
			err,
		)
		return false
	}
	return true
}

// Compile-time guard: the job must satisfy its own interface.
var _ MenuAnswerJob = (*menuAnswerJob)(nil)
