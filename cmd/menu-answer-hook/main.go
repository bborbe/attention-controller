// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command menu-answer-hook is the PermissionRequest hook that carries a board
// pick into a pane-less dtach session's AskUserQuestion menu.
//
// A detached dtach session has no WezTerm pane and nobody at its terminal, so
// the existing menu arm (which types keys into a pane) has nothing to type
// into. The harness fires PermissionRequest for AskUserQuestion before the menu
// is drawn; this hook waits for the session's question card to be answered on
// the board and returns the pick as `allow` with `updatedInput` carrying the
// answers, which produces a real `Your questions have been answered: …` tool
// result the asking session acts on.
//
// ⚠️ It only acts for a session whose dtach socket has NO attached client. A
// waiting PermissionRequest hook hides the menu until it returns (measured on
// Claude Code 2.1.357: the menu is drawn only after the hook exits, and at the
// hook timeout the harness SIGTERMs the hook and then draws it). When a client
// is attached — or attaches while the hook waits — the hook exits 0 at once so
// the menu renders and stays answerable in the terminal; that case is delivered
// by the attention-controller menu arm through the dtach socket.
//
// Fail-open is the contract: every refusal exits 0 with no output, so the menu
// renders exactly as it did before this hook existed.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/windows"
)

const (
	// attemptCarrier names this arm in the delivery-attempt record.
	attemptCarrier = "supervisor:menu-answer-hook"
	// boardURLEnv names the board URL the hook reads from.
	boardURLEnv = "ATTENTION_BOARD_URL"
	// defaultBoardURL is the local board the hook talks to.
	defaultBoardURL = "http://127.0.0.1:18080"
	// resolveGrace bounds the wait for the session's question card to exist.
	resolveGrace = 10 * time.Second
	// defaultPollInterval paces the card, attachment and liveness checks.
	defaultPollInterval = 500 * time.Millisecond
	// notBeforeTolerance widens the hook's start so a card created a moment
	// before it is not mistaken for a stale one.
	notBeforeTolerance = 5 * time.Second
	// requestTimeout bounds one board request.
	requestTimeout = 10 * time.Second
	// attachmentTimeout bounds the dtach-sessions lookup so a slow wrapper never
	// delays the menu.
	attachmentTimeout = 3 * time.Second
	// boardCallTimeout bounds one board call inside the wait loop.
	boardCallTimeout = 3 * time.Second
	// boardFailLimit is how long the board may stay unreachable before the hook
	// gives up so the menu renders.
	boardFailLimit = 6 * time.Second
	// stallLimit is how long the wait loop may go without completing a pass
	// before the watchdog exits the program.
	stallLimit = 10 * time.Second
	// maxBodyBytes caps how much of any body is read.
	maxBodyBytes = 1 << 20
	// sessionsDirEnv overrides the session registry directory (specs).
	sessionsDirEnv = "ATTENTION_SESSION_REGISTRY_DIR"
)

// HookDeadline bounds one hook invocation end to end. Read from the windows
// definition, never a literal here: the manifest timeout in claude-supervisor
// must exceed it.
var HookDeadline = windows.Default.TabHook()

// hookQuestion is one AskUserQuestion entry from the hook payload.
type hookQuestion struct {
	Question    string       `json:"question"`
	Header      string       `json:"header,omitempty"`
	Options     []hookOption `json:"options"`
	MultiSelect bool         `json:"multiSelect,omitempty"`
}

// hookOption is one option of a hook question.
type hookOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// hookPayload is the PermissionRequest event's stdin payload.
type hookPayload struct {
	SessionID string          `json:"session_id"`
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
}

// hookInput is what one invocation resolved to.
type hookInput struct {
	SessionID    string
	ToolName     string
	Questions    []hookQuestion
	QuestionsRaw json.RawMessage
}

// storeClient is the hook's view of the attention store.
type storeClient interface {
	List(ctx context.Context) (pkg.Items, error)
	Get(ctx context.Context, itemID pkg.ItemID) (*pkg.Item, error)
	RecordAttempt(
		ctx context.Context,
		itemID pkg.ItemID,
		carrier string,
		outcome pkg.DeliveryOutcome,
		reason string,
		targetSession string,
		expectedAnsweredAt *libtime.DateTime,
	) error
}

// attachmentChecker reports whether a session runs under dtach and whether a
// terminal client is attached to its socket.
type attachmentChecker interface {
	Attached(ctx context.Context, sessionID string) (attached bool, dtach bool)
}

// livenessChecker reports whether the session is still alive.
type livenessChecker interface {
	Alive(ctx context.Context, sessionID string) bool
}

// hookOptions is everything one invocation needs, injected so specs drive the
// hook without a process, a socket or a wall clock.
type hookOptions struct {
	Args         []string
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
	Getenv       func(string) string
	Client       storeClient
	Attachment   attachmentChecker
	Liveness     livenessChecker
	Now          func() time.Time
	Deadline     time.Duration
	ResolveGrace time.Duration
	PollInterval time.Duration
	// BoardCallTimeout bounds one board call in the wait loop.
	BoardCallTimeout time.Duration
	// BoardFailLimit abandons the wait when the board stays unreachable this long.
	BoardFailLimit time.Duration
	// StallLimit is the watchdog's no-progress bound.
	StallLimit time.Duration
	// Exit is the watchdog's exit hook (os.Exit in production; injected in specs).
	Exit func(int)
}

// main runs the hook and always exits 0: a non-zero exit would block the tool
// call the gate is holding.
func main() {
	baseURL := os.Getenv(boardURLEnv)
	if baseURL == "" {
		baseURL = defaultBoardURL
	}
	opts := hookOptions{
		Args:             os.Args[1:],
		Stdin:            os.Stdin,
		Stdout:           os.Stdout,
		Stderr:           os.Stderr,
		Getenv:           os.Getenv,
		Client:           newHTTPStoreClient(baseURL),
		Attachment:       newDtachAttachment(),
		Liveness:         newRegistryLiveness(),
		Now:              time.Now,
		Deadline:         HookDeadline,
		ResolveGrace:     resolveGrace,
		PollInterval:     defaultPollInterval,
		BoardCallTimeout: boardCallTimeout,
		BoardFailLimit:   boardFailLimit,
		StallLimit:       stallLimit,
		Exit:             os.Exit,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, opts); err != nil {
		fmt.Fprintf(os.Stderr, "menu-answer-hook: %v\n", err)
	}
}

// run executes one hook invocation.
func run(ctx context.Context, opts hookOptions) error {
	input, ok, reason := parseHookInput(opts.Stdin)
	if !ok {
		fmt.Fprintln(opts.Stderr, "menu-answer-hook: "+reason)
		return nil
	}
	if input.ToolName != pkg.AskUserQuestionTool {
		return nil
	}
	// A wizard (more than one question) is a handover: the menu arm and this
	// hook answer a single-question menu only.
	if len(input.Questions) != 1 {
		return nil
	}
	attached, dtach := opts.Attachment.Attached(ctx, input.SessionID)
	glog.V(2).Infof(
		"menu-answer-hook: session=%s dtach=%t attached=%t",
		input.SessionID, dtach, attached,
	)
	if !dtach || attached {
		// Not a dtach session (the pane route owns it), or a client is attached
		// so the menu must stay visible and answerable in the terminal.
		return nil
	}
	started := opts.Now()
	watchdog := newStallWatchdog(opts.StallLimit, opts.Exit)
	watchdog.start()
	defer watchdog.stop()
	item, resolveReason := waitForCard(ctx, opts, input, started, watchdog)
	if resolveReason != "" {
		watchdog.stop()
		glog.V(2).Infof(
			"menu-answer-hook: session=%s card not resolved: %s",
			input.SessionID, resolveReason,
		)
		fmt.Fprintln(opts.Stderr, "menu-answer-hook: "+resolveReason)
		return nil
	}
	glog.V(2).Infof(
		"menu-answer-hook: session=%s card=%s resolved", input.SessionID, item.ItemID,
	)
	result := waitForAnswer(ctx, opts, input, item, started, watchdog)
	glog.V(2).Infof(
		"menu-answer-hook: session=%s card=%s result=%d reason=%q",
		input.SessionID, item.ItemID, result.kind, result.reason,
	)
	switch result.kind {
	case resultDeliver:
		if err := recordAttempt(
			ctx, opts, item.ItemID, pkg.DeliveredOutcome, "", input.SessionID,
			result.answeredAt,
		); err != nil {
			glog.Warningf("menu-answer-hook: record delivered attempt failed: %v", err)
		}
		// ⚠️ The watchdog stops BEFORE any stdout byte: a partial output is never
		// read as an answer.
		watchdog.stop()
		return writeUpdatedInput(opts.Stdout, input, result.answers)
	case resultDecline:
		watchdog.stop()
		return writeDeny(opts.Stdout, "Operator declined the question on the attention board.")
	case resultRefuse:
		_ = recordAttempt(
			ctx, opts, item.ItemID, pkg.FailedOutcome, result.reason, input.SessionID,
			nil,
		)
		watchdog.stop()
		fmt.Fprintln(opts.Stderr, "menu-answer-hook: "+result.reason)
		return nil
	default:
		// resultAbandon: fail-open, let the menu render.
		watchdog.stop()
		return nil
	}
}

// stallWatchdog exits the program when the wait loop has not completed a pass
// within its limit, so a hung outside call can never hide the menu for the whole
// manifest timeout.
type stallWatchdog struct {
	limit  time.Duration
	exit   func(int)
	last   atomic.Int64
	stopCh chan struct{}
	once   sync.Once
}

// newStallWatchdog creates the watchdog with production defaults.
func newStallWatchdog(limit time.Duration, exit func(int)) *stallWatchdog {
	if limit <= 0 {
		limit = stallLimit
	}
	if exit == nil {
		exit = os.Exit
	}
	return &stallWatchdog{limit: limit, exit: exit, stopCh: make(chan struct{})}
}

// beat records that the wait loop completed a pass.
func (w *stallWatchdog) beat() {
	w.last.Store(time.Now().UnixNano())
}

// start begins the watchdog loop.
func (w *stallWatchdog) start() {
	w.beat()
	interval := w.limit / 5
	if interval <= 0 {
		interval = time.Millisecond
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-w.stopCh:
				return
			case <-ticker.C:
				last := w.last.Load()
				if last == 0 {
					continue
				}
				if time.Since(time.Unix(0, last)) > w.limit {
					w.exit(0)
					return
				}
			}
		}
	}()
}

// stop ends the watchdog; safe to call more than once.
func (w *stallWatchdog) stop() {
	w.once.Do(func() { close(w.stopCh) })
}

// resultKind is what waitForAnswer concluded.
type resultKind int

const (
	resultAbandon resultKind = iota
	resultDeliver
	resultDecline
	resultRefuse
)

// answerResult is waitForAnswer's verdict.
type answerResult struct {
	kind       resultKind
	answers    map[string]string
	reason     string
	answeredAt *libtime.DateTime
}

// waitAbandon reports why the hook must stop waiting (empty when it continues).
func (o hookOptions) waitAbandon(ctx context.Context, sessionID string) string {
	if ctx.Err() != nil {
		return "cancelled"
	}
	if attached, _ := o.Attachment.Attached(ctx, sessionID); attached {
		return "client attached while waiting — menu renders"
	}
	if !o.Liveness.Alive(ctx, sessionID) {
		return "session exited while waiting"
	}
	return ""
}

// waitForCard resolves the session's question card, checking attachment and
// liveness while it waits. A client attaching (or the session exiting) abandons
// the hook so the menu renders.
func waitForCard(
	ctx context.Context,
	opts hookOptions,
	input hookInput,
	started time.Time,
	watchdog *stallWatchdog,
) (*pkg.Item, string) {
	deadline := started.Add(opts.ResolveGrace)
	var lastReason string
	listed := false
	lastGood := opts.Now()
	for {
		if reason := opts.waitAbandon(ctx, input.SessionID); reason != "" {
			return nil, reason
		}
		watchdog.beat()
		items, err := listItems(ctx, opts)
		if err != nil {
			if !listed || opts.Now().Sub(lastGood) > opts.BoardFailLimit {
				// A board that cannot be reached leaves the menu exactly as it was
				// before this hook existed: fail open rather than delaying it for the
				// whole resolve grace.
				return nil, "board unreachable — menu renders"
			}
			lastReason = err.Error()
		} else {
			listed = true
			lastGood = opts.Now()
			item, reason := selectCard(items, input, started)
			if reason == "" {
				return item, ""
			}
			lastReason = reason
		}
		if !opts.Now().Before(deadline) {
			return nil, lastReason
		}
		if !sleep(ctx, opts.PollInterval) {
			return nil, "cancelled"
		}
	}
}

// listItems performs one bounded board list call.
func listItems(ctx context.Context, opts hookOptions) (pkg.Items, error) {
	timeout := opts.BoardCallTimeout
	if timeout <= 0 {
		timeout = boardCallTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return opts.Client.List(callCtx)
}

// selectCard returns the one question card matching this hook invocation.
func selectCard(items pkg.Items, input hookInput, started time.Time) (*pkg.Item, string) {
	earliest := started.Add(-notBeforeTolerance)
	candidates := make([]*pkg.Item, 0, 1)
	for i := range items {
		item := &items[i]
		if isCardCandidate(item, input, earliest) {
			candidates = append(candidates, item)
		}
	}
	switch len(candidates) {
	case 1:
		return candidates[0], ""
	case 0:
		return nil, "no matching question card for session " + input.SessionID
	default:
		return nil, fmt.Sprintf(
			"ambiguous: %d question cards match session %s",
			len(candidates),
			input.SessionID,
		)
	}
}

// isCardCandidate applies the card match guards: message mechanism, hook
// provenance, AskUserQuestion, producer, not-before, and the same question.
func isCardCandidate(item *pkg.Item, input hookInput, earliest time.Time) bool {
	if item.AnswerMechanism != pkg.MessageAnswerMechanism {
		return false
	}
	if item.ProvenanceClass != pkg.HookProvenanceClass {
		return false
	}
	if item.AskTool != pkg.AskUserQuestionTool {
		return false
	}
	if item.ProducerID != pkg.ProducerID(input.SessionID) {
		return false
	}
	if item.CreatedAt.Time().Before(earliest) {
		return false
	}
	cardQuestions := cardQuestionsOf(item)
	if len(cardQuestions) != len(input.Questions) {
		return false
	}
	for i, want := range input.Questions {
		if !sameQuestion(cardQuestions[i], want) {
			return false
		}
	}
	return true
}

// cardQuestionsOf projects the card's stored question units.
func cardQuestionsOf(item *pkg.Item) []hookQuestion {
	if len(item.Questions) > 0 {
		out := make([]hookQuestion, 0, len(item.Questions))
		for _, q := range item.Questions {
			out = append(out, hookQuestion{
				Question:    string(q.Payload),
				Header:      q.Tab,
				Options:     hookOptionsOf(q.Options),
				MultiSelect: q.Cardinality == pkg.MultipleAnswerCardinality,
			})
		}
		return out
	}
	return []hookQuestion{{
		Question:    string(item.Payload),
		Options:     hookOptionsOf(item.Options),
		MultiSelect: item.AnswerCardinality == pkg.MultipleAnswerCardinality,
	}}
}

// hookOptionsOf projects stored options into hook options.
func hookOptionsOf(options pkg.AnswerOptions) []hookOption {
	out := make([]hookOption, 0, len(options))
	for _, o := range options {
		out = append(out, hookOption{Label: o.Label, Description: o.Description})
	}
	return out
}

// sameQuestion compares the card's question with the hook's: same text, same
// option labels in order (after the recommendation marker the board strips),
// same cardinality. This is the verified-view check for the hook route: the
// answer is applied only to the question this tool call actually asked.
func sameQuestion(card, hook hookQuestion) bool {
	if normalizeText(card.Question) != normalizeText(hook.Question) {
		return false
	}
	if card.MultiSelect != hook.MultiSelect {
		return false
	}
	if len(card.Options) != len(hook.Options) {
		return false
	}
	for i := range card.Options {
		if normalizeLabel(card.Options[i].Label) != normalizeLabel(hook.Options[i].Label) {
			return false
		}
	}
	return true
}

// recommendedMarker matches the "(Recommended)" marker the board strips off an
// option label and records as a flag.
var recommendedMarker = regexp.MustCompile(`(?i)\s*\(recommended\)\s*`)

// normalizeLabel removes the recommendation marker and collapses whitespace.
func normalizeLabel(label string) string {
	return normalizeText(recommendedMarker.ReplaceAllString(label, ""))
}

// normalizeText collapses whitespace and trims.
func normalizeText(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// waitForAnswer polls the card until it is answered, closes, or the hook must
// stop (client attaches, session exits, deadline, context cancelled).
func waitForAnswer(
	ctx context.Context,
	opts hookOptions,
	input hookInput,
	item *pkg.Item,
	started time.Time,
	watchdog *stallWatchdog,
) answerResult {
	deadline := started.Add(opts.Deadline)
	if item.ExpiresAt != nil && item.ExpiresAt.Time().Before(deadline) {
		deadline = item.ExpiresAt.Time()
	}
	lastGood := opts.Now()
	for {
		if opts.waitAbandon(ctx, input.SessionID) != "" {
			return answerResult{kind: resultAbandon}
		}
		watchdog.beat()
		// Re-read the card itself, whatever its state: the list endpoint omits
		// closed, answered and hidden cards, so a vanished card would read as
		// "still waiting" and hide the menu for the whole hook deadline.
		fresh, err := readCard(ctx, opts, item.ItemID)
		if err == nil {
			lastGood = opts.Now()
			if result, done := cardOutcome(fresh, input); done {
				return result
			}
		} else if errors.Is(err, pkg.ErrItemNotFound) {
			return answerResult{kind: resultAbandon}
		} else if opts.Now().Sub(lastGood) > opts.BoardFailLimit {
			return answerResult{kind: resultAbandon}
		}
		if !opts.Now().Before(deadline) || !sleep(ctx, opts.PollInterval) {
			return answerResult{kind: resultAbandon}
		}
	}
}

// cardOutcome maps one card read to a terminal result, when it is one.
func cardOutcome(fresh *pkg.Item, input hookInput) (answerResult, bool) {
	if fresh == nil {
		return answerResult{}, false
	}
	if result, done := answerFromCard(fresh, input); done {
		return result, true
	}
	if fresh.State == pkg.ClosedState && fresh.AnsweredAt == nil {
		return answerResult{kind: resultAbandon}, true
	}
	return answerResult{}, false
}

// readCard re-reads one item by id, whatever its state.
func readCard(
	ctx context.Context,
	opts hookOptions,
	itemID pkg.ItemID,
) (*pkg.Item, error) {
	timeout := opts.BoardCallTimeout
	if timeout <= 0 {
		timeout = boardCallTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return opts.Client.Get(callCtx, itemID)
}

// answerFromCard reports whether the card carries a terminal answer and what to
// do with it.
func answerFromCard(item *pkg.Item, input hookInput) (answerResult, bool) {
	if item == nil || item.AnsweredAt == nil {
		return answerResult{}, false
	}
	answer := cardAnswer(item)
	if answer == nil {
		return answerResult{kind: resultRefuse, reason: "card carries no answer"}, true
	}
	switch answer.Kind {
	case pkg.SkipAnswerKind:
		return answerResult{kind: resultDecline}, true
	case pkg.HiddenAnswerKind:
		// Handled elsewhere: deliver nothing, leave the session to the terminal.
		return answerResult{kind: resultAbandon}, true
	}
	answers, reason := buildAnswers(item, input)
	if reason != "" {
		return answerResult{kind: resultRefuse, reason: reason}, true
	}
	return answerResult{kind: resultDeliver, answers: answers, answeredAt: item.AnsweredAt}, true
}

// cardAnswer returns the card's answer, single- or multi-question shape.
func cardAnswer(item *pkg.Item) *pkg.Answer {
	if item.Answer != nil {
		return item.Answer
	}
	if len(item.Answers) > 0 {
		return &item.Answers[0].Answer
	}
	return nil
}

// buildAnswers maps the card's answer onto the hook's own question labels.
//
// It returns a nil map with an empty reason for a decline or a card handled
// elsewhere (abandon), and a non-empty reason for an answer that cannot be
// applied (refuse).
func buildAnswers(item *pkg.Item, input hookInput) (map[string]string, string) {
	q := input.Questions[0]
	answer := cardAnswer(item)
	if answer == nil {
		return nil, "card carries no answer"
	}
	switch answer.Kind {
	case pkg.OptionAnswerKind:
		labels := answer.Values
		if len(labels) == 0 {
			labels = []string{answer.Value}
		}
		resolved := make([]string, 0, len(labels))
		for _, label := range labels {
			original, ok := matchOptionLabel(q, label)
			if !ok {
				return nil, fmt.Sprintf("answer %q is not one of the question's options", label)
			}
			resolved = append(resolved, original)
		}
		if !q.MultiSelect && len(resolved) != 1 {
			return nil, fmt.Sprintf("single-select question answered with %d labels", len(resolved))
		}
		return map[string]string{q.Question: strings.Join(resolved, ", ")}, ""
	case pkg.TextAnswerKind:
		text := strings.TrimSpace(answer.Value)
		if text == "" {
			return nil, "text answer is empty"
		}
		return map[string]string{q.Question: text}, ""
	default:
		return nil, "answer kind " + answer.Kind.String() + " is not deliverable"
	}
}

// matchOptionLabel maps a board label back to the question's own declared
// label, ignoring the recommendation marker.
func matchOptionLabel(q hookQuestion, label string) (string, bool) {
	want := normalizeLabel(label)
	for _, option := range q.Options {
		if normalizeLabel(option.Label) == want {
			return option.Label, true
		}
	}
	return "", false
}

// writeUpdatedInput writes the harness response carrying the answers.
func writeUpdatedInput(w io.Writer, input hookInput, answers map[string]string) error {
	questions := input.QuestionsRaw
	if len(questions) == 0 {
		questions = json.RawMessage("[]")
	}
	encodedAnswers, err := json.Marshal(answers)
	if err != nil {
		return err
	}
	updatedRaw, err := json.Marshal(map[string]json.RawMessage{
		"questions": questions,
		"answers":   encodedAnswers,
	})
	if err != nil {
		return err
	}
	output := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName": "PermissionRequest",
			"decision": map[string]any{
				"behavior":     "allow",
				"updatedInput": json.RawMessage(updatedRaw),
			},
		},
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return err
	}
	_, err = w.Write(append(encoded, '\n'))
	return err
}

// writeDeny writes a deny decision carrying the message.
func writeDeny(w io.Writer, message string) error {
	output := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName": "PermissionRequest",
			"decision": map[string]any{
				"behavior": "deny",
				"message":  message,
			},
		},
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return err
	}
	_, err = w.Write(append(encoded, '\n'))
	return err
}

// recordAttempt posts one bounded delivery-attempt record.
func recordAttempt(
	ctx context.Context,
	opts hookOptions,
	itemID pkg.ItemID,
	outcome pkg.DeliveryOutcome,
	reason string,
	targetSession string,
	expectedAnsweredAt *libtime.DateTime,
) error {
	timeout := opts.BoardCallTimeout
	if timeout <= 0 {
		timeout = boardCallTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return opts.Client.RecordAttempt(
		callCtx,
		itemID,
		attemptCarrier,
		outcome,
		reason,
		targetSession,
		expectedAnsweredAt,
	)
}

// parseHookInput reads the PermissionRequest payload from stdin.
func parseHookInput(stdin io.Reader) (hookInput, bool, string) {
	if stdin == nil {
		return hookInput{}, false, "no stdin"
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxBodyBytes))
	if err != nil {
		return hookInput{}, false, "read stdin failed: " + err.Error()
	}
	var payload hookPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return hookInput{}, false, "decode payload failed: " + err.Error()
	}
	if strings.TrimSpace(payload.SessionID) == "" {
		return hookInput{}, false, "no session id on stdin"
	}
	input := hookInput{
		SessionID: strings.TrimSpace(payload.SessionID),
		ToolName:  strings.TrimSpace(payload.ToolName),
	}
	if input.ToolName != pkg.AskUserQuestionTool {
		return input, true, ""
	}
	var toolInput struct {
		Questions json.RawMessage `json:"questions"`
	}
	if err := json.Unmarshal(payload.ToolInput, &toolInput); err != nil {
		return hookInput{}, false, "decode tool_input failed: " + err.Error()
	}
	var questions []hookQuestion
	if err := json.Unmarshal(toolInput.Questions, &questions); err != nil {
		return hookInput{}, false, "decode questions failed: " + err.Error()
	}
	input.Questions = questions
	input.QuestionsRaw = toolInput.Questions
	return input, true, ""
}

// sleep waits d or until the context is cancelled; false means cancelled.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// httpStoreClient is the loopback HTTP implementation of storeClient.
type httpStoreClient struct {
	baseURL string
	client  *http.Client
}

// newHTTPStoreClient creates the board client. A non-loopback URL disables it.
func newHTTPStoreClient(baseURL string) storeClient {
	return &httpStoreClient{
		baseURL: normaliseBoardURL(baseURL),
		client:  &http.Client{Timeout: requestTimeout},
	}
}

// normaliseBoardURL returns the loopback base URL, or "" when not loopback.
func normaliseBoardURL(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	host := parsed.Hostname()
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() {
		return ""
	}
	return raw
}

// List reads every open item.
func (c *httpStoreClient) List(ctx context.Context) (pkg.Items, error) {
	var items pkg.Items
	if err := c.do(ctx, http.MethodGet, "/api/1.0/attention", nil, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// Get reads one item by id, whatever its state (closed and answered included).
func (c *httpStoreClient) Get(ctx context.Context, itemID pkg.ItemID) (*pkg.Item, error) {
	var item pkg.Item
	path := "/api/1.0/attention/" + url.PathEscape(itemID.String())
	if err := c.do(ctx, http.MethodGet, path, nil, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

// RecordAttempt writes the delivery-attempt record for one item.
func (c *httpStoreClient) RecordAttempt(
	ctx context.Context,
	itemID pkg.ItemID,
	carrier string,
	outcome pkg.DeliveryOutcome,
	reason string,
	targetSession string,
	expectedAnsweredAt *libtime.DateTime,
) error {
	body := map[string]any{
		"carrier":        carrier,
		"outcome":        outcome.String(),
		"reason":         reason,
		"target_session": targetSession,
	}
	if expectedAnsweredAt != nil {
		body["expected_answered_at"] = expectedAnsweredAt
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	path := "/api/1.0/attention/" + url.PathEscape(itemID.String()) + "/attempt"
	return c.do(ctx, http.MethodPost, path, bytes.NewReader(payload), nil)
}

// do performs one board call and decodes the response into target when set.
func (c *httpStoreClient) do(
	ctx context.Context,
	method string,
	path string,
	body io.Reader,
	target any,
) error {
	if c.baseURL == "" {
		return fmt.Errorf("no board configured (board URL is not loopback)")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return pkg.ErrItemNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s returned %d", method, path, resp.StatusCode)
	}
	if target == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

// dtachSessions is the slice of `claude-wrapper dtach-sessions` the hook reads.
type dtachSessions struct {
	SocketForPID       map[string]string `json:"socket_for_pid"`
	ClientTTYForSocket map[string]string `json:"client_tty_for_socket"`
}

// dtachAttachment resolves attachment through the session registry and
// claude-wrapper's live dtach listing.
type dtachAttachment struct {
	sessionsDir string
	run         func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// newDtachAttachment creates the production attachment checker.
func newDtachAttachment() attachmentChecker {
	return &dtachAttachment{
		sessionsDir: sessionRegistryDir(),
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			// A slow or missing wrapper must not delay the menu: this lookup is on
			// the path that decides whether the menu renders at all.
			runCtx, cancel := context.WithTimeout(ctx, attachmentTimeout)
			defer cancel()
			return exec.CommandContext(runCtx, name, args...).Output()
		},
	}
}

// Attached reports whether a client is attached to the session's dtach socket,
// and whether the session runs under dtach at all.
func (a *dtachAttachment) Attached(ctx context.Context, sessionID string) (bool, bool) {
	pid, ok := sessionPID(a.sessionsDir, sessionID)
	if !ok {
		return false, false
	}
	raw, err := a.run(ctx, "claude-wrapper", "dtach-sessions")
	if err != nil {
		return false, false
	}
	var sessions dtachSessions
	if err := json.Unmarshal(raw, &sessions); err != nil {
		return false, false
	}
	socket := sessions.SocketForPID[strconv.Itoa(pid)]
	if socket == "" {
		return false, false
	}
	_, attached := sessions.ClientTTYForSocket[socket]
	return attached, true
}

// sessionPID finds the session registry record's pid.
func sessionPID(dir, sessionID string) (int, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var record struct {
			SessionID string `json:"sessionId"`
			PID       int    `json:"pid"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			continue
		}
		if record.SessionID == sessionID && record.PID > 0 {
			return record.PID, true
		}
	}
	return 0, false
}

// registryLiveness reports whether the session's process is still alive.
type registryLiveness struct {
	sessionsDir string
}

// newRegistryLiveness creates the production liveness checker.
func newRegistryLiveness() livenessChecker {
	return &registryLiveness{sessionsDir: sessionRegistryDir()}
}

// Alive reports whether the session has a live process. An unprovable read
// reports true (fail-safe: never abandon a wait on an unreadable registry).
func (l *registryLiveness) Alive(ctx context.Context, sessionID string) bool {
	pid, ok := sessionPID(l.sessionsDir, sessionID)
	if !ok {
		// The registry record is deleted on exit, so a missing record is a dead
		// session — unless the directory itself is unreadable, which is
		// unprovable and therefore alive.
		if _, err := os.ReadDir(l.sessionsDir); err != nil {
			return true
		}
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && err != syscall.EPERM {
		return false
	}
	return true
}

// sessionRegistryDir returns the session registry directory.
func sessionRegistryDir() string {
	if dir := strings.TrimSpace(os.Getenv(sessionsDirEnv)); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "sessions")
}

// Compile-time guards.
var _ storeClient = (*httpStoreClient)(nil)
