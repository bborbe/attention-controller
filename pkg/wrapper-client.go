// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/golang/glog"
)

// wrapperRequestTimeout bounds one wrapper request. It is deliberately short:
// the wrapper owns a child's stdin, so an unresponsive wrapper must degrade to
// "leave the gate for the operator" rather than park the delivery sweep.
const wrapperRequestTimeout = 10 * time.Second

// WrapperProbeState is what a wrapper probe learned about a session.
//
// ⚠️ The three values are NOT interchangeable, and collapsing them is how an
// operator's answer gets thrown away. `none` means the wrapper answered and
// holds no question for this session — terminal, the gate is gone, nothing will
// ever carry the answer. `unreachable` means nothing was learned at all, and
// treating that as terminal records a failure and drops the card over a
// transient outage.
type WrapperProbeState string

const (
	// WrapperProbeOK means the wrapper answered and holds a session record.
	WrapperProbeOK WrapperProbeState = "ok"
	// WrapperProbeNone means the wrapper answered and holds no record.
	WrapperProbeNone WrapperProbeState = "none"
	// WrapperProbeUnreachable means nothing was learned.
	WrapperProbeUnreachable WrapperProbeState = "unreachable"
)

// WrapperQuestion is the wrapper's pending question for a session.
type WrapperQuestion struct {
	// RequestID is the id the answer must name. It is how a check-then-act
	// race is closed: the caller decided against one gate, and the answer must
	// land on that same gate.
	RequestID string `json:"request_id"`
	// Kind is the park's own kind: `permission` for a tool-approval park,
	// `question` for an AskUserQuestion park. It decides how the answer is
	// shaped — a question park's deny carries the chosen label as `message`,
	// which the wrapper refuses a bare deny without.
	Kind string `json:"kind"`
	// ToolName is the tool the gate is about (`Bash`, `Monitor`, …). It is the
	// cheap half of the creation-time join: a card whose event names one tool
	// must never be bound to a park for another.
	ToolName string `json:"tool_name"`
	// ToolUseID is the harness's own id for the gated tool call — the same
	// value the hook line carries when its producer forwards it. It is the
	// exact join; the ask-time window below is the fallback for lines that do
	// not carry it.
	ToolUseID string `json:"tool_use_id"`
	// RequestedAt is when the wrapper registered this park. The ask-time join
	// compares it against the event's own `ts`: a park registered long after an
	// event was asked belongs to a LATER gate, and binding the card to it is
	// the mis-delivery the creation-time binding exists to prevent.
	RequestedAt time.Time `json:"requested_at"`
	// Input is the tool call's own input — `{"command": ...}` for a Bash gate —
	// which the routine policy evaluates beside the tool name.
	Input json.RawMessage `json:"input"`
	// Questions is the AskUserQuestion prompts the park carries, mirrored by the
	// wrapper on the question object's top-level `questions` array beside
	// `input`. A question park may carry them here when `input` is absent, so
	// the question-text join reads both.
	Questions []WrapperQuestionPrompt `json:"questions"`
	// Raw is the whole question object as the wrapper sent it, kept so the
	// routine policy sees the envelope it was written for
	// (`question.tool_name` beside `question.input`) rather than a
	// re-marshalled subset.
	Raw json.RawMessage `json:"-"`
}

// WrapperQuestionPrompt is one question inside an AskUserQuestion park.
type WrapperQuestionPrompt struct {
	// Question is the prompt's text — the value the hook writes as the event's
	// detail for the first question of the ask.
	Question string `json:"question"`
}

// WrapperSession is the wrapper's record for one session.
type WrapperSession struct {
	// State is the record's own state, e.g. `exited`.
	State string `json:"state"`
	// Question is the pending question, or nil when none is pending.
	Question *WrapperQuestion `json:"question"`
	// Mode is how the wrapper started the child — `headless` or `interactive`.
	// It is the producer's own statement about the session, which is what makes
	// it usable as the card's `worker_mode` declaration rather than a guess made
	// from the presence of a pane.
	Mode string `json:"mode"`
	// QuestionUnreadable marks a record whose `question` field was present but
	// could not be decoded.
	//
	// ⚠️ It exists so a malformed question cannot masquerade as "no question
	// pending": the two read identically through `Question == nil`, and a release
	// check that treated a decode failure as an empty park would confirm a gate
	// nobody observed closing.
	QuestionUnreadable bool `json:"-"`
}

// ClaudeWrapperClient talks to the claude-wrapper that owns a headless child's
// stdin.
//
// ⚠️ It exists because a wrapper-spawned child has no pane: the wrapper owns
// its stdin and the child's pid resolves to no tty, so the pane writer is not
// merely failing on those sessions — it has nothing to type into. The wrapper
// is the only process that can move them, and it already exposes the route.
type ClaudeWrapperClient interface {
	// Probe asks the wrapper what it holds for the session.
	Probe(ctx context.Context, sessionID string) (WrapperProbeState, *WrapperSession)

	// AnswerViaWrapper delivers an EXISTING answer.
	//
	// expectRequestID, when set, makes the delivery fail-safe against a
	// check-then-act race: the caller decided against one gate, and if the
	// wrapper now holds a different one the delivery is retried rather than
	// landed on a gate nothing evaluated.
	//
	// message is the answer text a question park's deny carries; it is empty
	// for a permission park, whose answer is the verdict alone.
	AnswerViaWrapper(
		ctx context.Context,
		sessionID string,
		decision string,
		expectRequestID *string,
		message string,
	) (DeliveryVerdict, string)

	// AwaitRelease reports whether the wrapper stopped reporting requestID as the
	// session's pending question. An accepted answer is not a release.
	AwaitRelease(ctx context.Context, sessionID string, requestID string) bool

	// WrapperMessageDeliverer is the turn-writing half: it carries a finished
	// answer into a session that has already ended its turn.
	//
	// It is embedded rather than repeated so one client serves both arms, while
	// the delivery arm still depends on the narrower interface and needs no
	// probe/answer route from its fakes.
	WrapperMessageDeliverer
}

// WrapperMessageDeliverer carries an answer TURN into a headless session.
//
// ⚠️ It is a NARROWER interface than ClaudeWrapperClient on purpose: the settle
// arm needs to probe and answer an open gate, while the delivery arm needs to
// write a turn into a session that has already ended one. The delivery arm
// ResumeCwdResult is what a resume cwd resolver answers: the directory a resume
// starts in, or a verdict and reason when no resume may proceed.
type ResumeCwdResult struct {
	// Cwd is the directory the resumed child starts in, set when Verdict is
	// DeliveryOK.
	Cwd string
	// Verdict is DeliveryOK when the resume may proceed, DeliveryRetry when the
	// evidence could not be read (try again within the item's bound), or
	// DeliveryRefuse when the ledger proves the session cannot be resumed.
	Verdict DeliveryVerdict
	// Reason names why the resume may not proceed.
	Reason string
}

// ResumeCwdFunc resolves the directory a resume starts in. It is called ONLY
// when the wrapper must actually resume the session — the message route
// answered 404/410 — so a live session never consults the ledger.
type ResumeCwdFunc func() ResumeCwdResult

// depends only on this half, so its fakes implement no route they never call.
type WrapperMessageDeliverer interface {
	// DeliverMessage writes one turn into the session, resuming it first when
	// the wrapper no longer holds it.
	//
	// resumeCwd is called only when the message route answers 404/410 and a
	// resume is actually needed; a live session never consults the ledger. It
	// returns DeliveryOK with a cwd to proceed, or DeliveryRetry (evidence
	// unreadable, try again) / DeliveryRefuse (the ledger proves the session
	// cannot be resumed) with a reason.
	//
	// It returns `retry` for anything that is not the wrapper's own answer —
	// an outage, a busy session, a refused resume — because a dropped answer is
	// the failure this route exists to remove.
	DeliverMessage(
		ctx context.Context,
		sessionID string,
		resumeCwd ResumeCwdFunc,
		text string,
	) (DeliveryVerdict, string)
}

// NewClaudeWrapperClient creates the client.
//
// ⚠️ The URL is accepted only when it is a LOOPBACK http(s) URL. The wrapper
// owns the child's stdin and its response's `cwd` decides the routine workspace
// boundary, so a value pointing anywhere else is not a wrapper this arm should
// trust. Anything else disables the arm, which is the documented safe default.
func NewClaudeWrapperClient(rawURL string) ClaudeWrapperClient {
	base := normaliseWrapperURL(rawURL)
	return &claudeWrapperClient{
		baseURL: base,
		client:  &http.Client{Timeout: wrapperRequestTimeout},
	}
}

// normaliseWrapperURL returns the loopback base URL, or "" when the value is
// not one.
func normaliseWrapperURL(raw string) string {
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

type claudeWrapperClient struct {
	baseURL string
	client  *http.Client
}

// Probe asks the wrapper what it holds for the session.
//
// ⚠️ ONLY 404 means "the wrapper holds no question". Every other non-2xx — a
// restart's 502, a 503, a 429 — is a wrapper that could not answer the
// question, not a gate that is gone. Reading those as `none` records a failure
// and drops the operator's answer, which is the exact loss this split exists to
// prevent.
func (c *claudeWrapperClient) Probe(
	ctx context.Context,
	sessionID string,
) (WrapperProbeState, *WrapperSession) {
	if !isUUID(sessionID) {
		return WrapperProbeNone, nil
	}
	status, body, ok := c.request(ctx, "/api/1.0/sessions/"+sessionID, nil)
	if !ok {
		return WrapperProbeUnreachable, nil
	}
	switch {
	case status == http.StatusNotFound:
		return WrapperProbeNone, nil
	case status < 200 || status >= 300:
		return WrapperProbeUnreachable, nil
	case len(body) == 0:
		return WrapperProbeNone, nil
	}
	var envelope struct {
		State    string          `json:"state"`
		Mode     string          `json:"mode"`
		Question json.RawMessage `json:"question"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return WrapperProbeNone, nil
	}
	session := &WrapperSession{State: envelope.State, Mode: envelope.Mode}
	if len(envelope.Question) > 0 && string(envelope.Question) != "null" {
		var question WrapperQuestion
		if err := json.Unmarshal(envelope.Question, &question); err == nil {
			question.Raw = envelope.Question
			session.Question = &question
		} else {
			// Present but undecodable: NOT "no question pending". See
			// WrapperSession.QuestionUnreadable.
			session.QuestionUnreadable = true
		}
	}
	return WrapperProbeOK, session
}

// AnswerViaWrapper delivers an existing answer.
//
// ⚠️ This is the delivery arm and it does NOT consult the routine policy. The
// policy decides whether the watcher may ORIGINATE an answer; once an answer
// exists — the operator answered the card, or a CLI did — carrying it is not a
// decision and must not be second-guessed. A policy check here would let the
// watcher refuse to deliver the very answer the operator just gave on a `Bash`
// gate.
func (c *claudeWrapperClient) AnswerViaWrapper(
	ctx context.Context,
	sessionID string,
	decision string,
	expectRequestID *string,
	message string,
) (DeliveryVerdict, string) {
	if c.baseURL == "" {
		return DeliveryRefuse, "no wrapper configured (ATTENTION_WRAPPER_URL unset)"
	}
	state, session := c.Probe(ctx, sessionID)
	if state == WrapperProbeUnreachable {
		// NOT a refusal: nothing was learned, so the answer is still
		// deliverable once the wrapper is back. A refusal here would record a
		// failure and drop the operator's answer over a transient outage.
		return DeliveryRetry, "wrapper unreachable"
	}
	if session == nil || session.Question == nil || session.Question.RequestID == "" {
		if state == WrapperProbeNone {
			return DeliveryRefuse, "wrapper has no record (session gone) for session " + shortID(
				sessionID,
			)
		}
		if session != nil && session.State == "exited" {
			return DeliveryRefuse,
				"wrapper record exited (session gone, not superseded) for session " + shortID(
					sessionID,
				)
		}
		// ⚠️ NOT `refuse`. The wrapper is reachable and holds a live record but
		// reports NO pending question — the gate was answered before this arm
		// got to it. There is nothing to deliver to and nothing went wrong.
		return DeliveryResolved,
			"wrapper holds no question (gate already resolved) for session " + shortID(sessionID)
	}
	requestID := session.Question.RequestID
	if expectRequestID != nil && *expectRequestID != "" && requestID != *expectRequestID {
		return DeliveryRetry, "gate changed under the decision (" +
			shortID(*expectRequestID) + " -> " + shortID(requestID) + ")"
	}
	body := map[string]string{
		"request_id": requestID,
		"behavior":   decision,
	}
	// ⚠️ A question park's deny needs `message`: the wrapper's route refuses a
	// bare deny on a question park (QuestionSelectionRefusal) — the worker would
	// read `denied by claude-wrapper` with no option and no provenance. Omitted
	// when empty so a permission verdict keeps the exact call shape it had.
	if message != "" {
		body["message"] = message
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return DeliveryRefuse, "encode wrapper answer failed"
	}
	status, _, ok := c.request(
		ctx,
		"/api/1.0/sessions/"+sessionID+"/answer",
		payload,
	)
	if !ok {
		return DeliveryRetry, "wrapper unreachable"
	}
	switch {
	case status >= 200 && status < 300:
		// Any 2xx is a success — the route's own success code is not pinned
		// here, and reading a 201/202/204 as retry would re-answer a gate
		// already moved.
		return DeliveryOK, "answered " + decision + " for request " + shortID(requestID)
	case status == http.StatusConflict:
		return DeliveryRefuse, "wrapper refused the answer (unsupported)"
	case status == http.StatusForbidden:
		// The wrapper's tier guard refuses a park the answering arm may not settle
		// (an operator-tier gate, or a manager-tier one). That is a PERMANENT
		// refusal — retrying cannot change the tier — so treating it as retry would
		// re-POST a refused answer every cycle forever.
		return DeliveryRefuse, "wrapper refused the answer (tier)"
	default:
		return DeliveryRetry, "wrapper answered " + itoa(status)
	}
}

// releaseConfirmBound bounds how long the arm waits for the wrapper to stop
// reporting a request it has accepted an answer for.
//
// ⚠️ Short on purpose. The wrapper clears the session's pending question inside
// the answer call, so a healthy wrapper reports the release on the FIRST probe;
// a long bound would only delay the retry on a wrapper that never will.
const releaseConfirmBound = 5 * time.Second

// releaseConfirmInterval is the gap between probes while confirming a release.
// It matches the child-facing tool's own 250 ms poll, so the arm cannot observe
// the release later than the child consumes the answer.
const releaseConfirmInterval = 250 * time.Millisecond

// AwaitRelease reports whether the wrapper stopped reporting requestID as the
// session's pending question, within releaseConfirmBound.
//
// ⚠️ An accepted write is not a release. `AnswerViaWrapper`'s 2xx means the
// wrapper RECORDED the answer; the gate is closed only when the wrapper no
// longer names that request as what the session is parked on. Settling on the
// 2xx alone is what let a card read answered while its worker stayed parked.
//
// A wrapper that holds no record at all (`none`) establishes NOTHING about the
// request: a 404, an empty body and malformed JSON all read as `none`, and any
// of them can be a transient read rather than a session that is gone. Treating
// absence of evidence as a release would write `delivered` for a gate nobody
// confirmed — the exact defect this method exists to remove. It is therefore
// NOT a release; the caller retries, and a genuinely gone session surfaces as a
// refusal on the next answer attempt.
func (c *claudeWrapperClient) AwaitRelease(
	ctx context.Context,
	sessionID string,
	requestID string,
) bool {
	if requestID == "" {
		return false
	}
	deadline := time.Now().Add(releaseConfirmBound)
	for {
		state, session := c.Probe(ctx, sessionID)
		if state == WrapperProbeOK && session != nil && !session.QuestionUnreadable &&
			(session.Question == nil || session.Question.RequestID != requestID) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(releaseConfirmInterval):
		}
	}
}

// ⚠️ The message route is tried FIRST, and the resume only when the wrapper says
// the session is gone (404 `ErrSessionNotFound`) or exited (410
// `ErrSessionExited`). Resuming first would restart a child that was still
// running, and the wrapper refuses that with 409 `ErrSessionLive` — a refusal
// this route must not turn into a dropped answer.
//
// A resume is keyed by the RESUMED id, so it does not mint a second session: the
// conversation the answer belongs to keeps its own id.
func (c *claudeWrapperClient) DeliverMessage(
	ctx context.Context,
	sessionID string,
	resumeCwd ResumeCwdFunc,
	text string,
) (DeliveryVerdict, string) {
	if c.baseURL == "" {
		return DeliveryRetry, "no wrapper configured (ATTENTION_WRAPPER_URL unset)"
	}
	if !isUUID(sessionID) {
		// A value that is not a UUID cannot be a wrapper key, so no retry can
		// ever succeed: refusing is the honest answer, and it surfaces the card.
		return DeliveryRefuse, "session id " + shortID(sessionID) + " is not a wrapper session id"
	}
	if strings.TrimSpace(text) == "" {
		// A resume with no prompt is a no-op, so an empty turn would record a
		// delivery that never happened.
		return DeliveryRefuse, "empty answer turn"
	}
	status, ok := c.postMessage(ctx, sessionID, text)
	if !ok {
		return DeliveryRetry, "wrapper unreachable"
	}
	if status >= 200 && status < 300 {
		return DeliveryOK, "message delivered to session " + shortID(sessionID)
	}
	if status != http.StatusNotFound && status != http.StatusGone {
		return DeliveryRetry, "wrapper answered " + itoa(status) + " to the message"
	}
	// The wrapper holds no live child for the session. Resume it, then send the
	// same turn — the answer is the reason the child is being brought back.
	// ⚠️ The resume cwd is resolved HERE, only now: a live session answered 2xx
	// above and never needs the ledger.
	if resumeCwd == nil {
		return DeliveryRefuse, "no resume cwd resolver for session " + shortID(sessionID)
	}
	resume := resumeCwd()
	if resume.Verdict != DeliveryOK {
		if resume.Reason == "" {
			return DeliveryRefuse, "no resume cwd for session " + shortID(sessionID)
		}
		return resume.Verdict, resume.Reason
	}
	if verdict, reason, resumed := c.resumeSession(ctx, sessionID, resume.Cwd); !resumed {
		return verdict, reason
	}
	status, ok = c.postMessage(ctx, sessionID, text)
	if !ok {
		return DeliveryRetry, "wrapper unreachable after resume"
	}
	if status >= 200 && status < 300 {
		return DeliveryOK, "resumed and delivered to session " + shortID(sessionID)
	}
	if status == http.StatusNotFound || status == http.StatusGone {
		// ⚠️ A 404/410 AFTER an accepted resume is not a transient retry. The
		// wrapper keys a resume by the resumed id, so a resume that started a
		// child leaves that child in the wrapper's own table (the message then
		// answers 2xx, or 409 while busy). An absent child here means no
		// deliverable child exists and re-posting the message every cycle only
		// burns attempts until the question closes. Measured 2026-12-23 on a
		// headless session: attempts 1–6 all logged "resumed but the message
		// answered 404" until the question ended.
		// Fail closed with the reason so the card carries it.
		return DeliveryRefuse, "resumed but the message answered " + itoa(status) +
			" — the wrapper holds no live child for session " + shortID(sessionID)
	}
	return DeliveryRetry, "resumed but the message answered " + itoa(status)
}

// resumeSession asks the wrapper to continue the conversation under its own id.
//
// The resumed spawn carries the session's cwd — the directory the session was
// spawned in, read from the spawn ledger by the resume cwd resolver — so the
// child restarts in the workspace it was working in. ⚠️ An empty cwd is NOT
// sent as a fallback: the resolver refuses a session whose ledger row carries
// no cwd or whose spawn directory no longer exists before it reaches this call.
func (c *claudeWrapperClient) resumeSession(
	ctx context.Context,
	sessionID string,
	cwd string,
) (DeliveryVerdict, string, bool) {
	payload, err := json.Marshal(map[string]string{
		"resume": sessionID,
		"cwd":    cwd,
	})
	if err != nil {
		return DeliveryRefuse, "encode resume failed", false
	}
	status, body, ok := c.request(ctx, "/api/1.0/sessions", payload)
	if !ok {
		return DeliveryRetry, "wrapper unreachable during resume", false
	}
	switch {
	case status >= 200 && status < 300:
		return DeliveryOK, "resumed session " + shortID(sessionID), true
	case status == http.StatusConflict:
		// ⚠️ 409 is ErrSessionLive, and NOT every ErrSessionLive means the
		// session is deliverable by this daemon. The wrapper returns it for a
		// resume already in flight or a session still in its own table
		// (transient), AND for a session that is held, held by a live process,
		// or live on the heartbeat/registry union but NOT a child this daemon
		// holds — where no child exists here and the message route keeps
		// answering 404 forever. Treating every 409 as "live again" is what
		// turned that refusal into the retry loop measured 2026-12-23 on a
		// headless session: the resume was refused 409, read as accepted, and
		// the message 404ed on every retry until the question closed. Only the
		// transient pair is retried; the rest is a refusal, surfaced with the
		// wrapper's own reason.
		message := wrapperErrorMessage(body)
		if resumeConflictIsTransient(message) {
			return DeliveryRetry, "session " + shortID(sessionID) + " is live again", false
		}
		if message == "" {
			message = "wrapper answered 409 to the resume"
		}
		return DeliveryRefuse, "resume refused: " + message, false
	default:
		return DeliveryRetry, "resume refused with " + itoa(status), false
	}
}

// wrapperErrorMessage extracts the wrapper's own error message from its JSON
// error envelope ({"error":{"code":...,"message":...}}), or "" when the body is
// not one.
func wrapperErrorMessage(body []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	return strings.TrimSpace(envelope.Error.Message)
}

// resumeConflictIsTransient reports whether a 409 resume refusal is the
// transient kind — a resume already in flight, or a child still in this daemon's
// table — that a later cycle can retry. Every other ErrSessionLive reason names
// a holder this daemon cannot deliver to.
func resumeConflictIsTransient(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "already being resumed") ||
		strings.Contains(lower, "is still running")
}

// postMessage posts one turn and reports the status, or false when the wrapper
// could not be reached.
func (c *claudeWrapperClient) postMessage(
	ctx context.Context,
	sessionID string,
	text string,
) (int, bool) {
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return 0, false
	}
	status, _, ok := c.request(ctx, "/api/1.0/sessions/"+sessionID+"/message", payload)
	if !ok {
		return 0, false
	}
	return status, true
}

// request performs one wrapper call and returns the status, body and whether
// the call completed.
//
// ⚠️ It never returns an error. An unreachable wrapper must degrade to "leave
// the gate for the operator"; failing here would take the whole delivery sweep
// down for every other card, which is a much worse failure than one unanswered
// gate. A POST's body is returned unparsed and a read failure on it is ignored:
// callers that do not read it lose nothing, and a response that already arrived
// is never turned into "unreachable" because its body was cut short.
func (c *claudeWrapperClient) request(
	ctx context.Context,
	path string,
	body []byte,
) (int, []byte, bool) {
	if c.baseURL == "" {
		return 0, nil, false
	}
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		method = http.MethodPost
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return 0, nil, false
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		glog.V(2).Infof("wrapper %s %s failed: %v", method, path, err)
		return 0, nil, false
	}
	defer resp.Body.Close()
	if body != nil {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if readErr != nil {
			// The response arrived; only its diagnostic body did not. Reporting
			// ok=false here would turn a delivered POST into "unreachable".
			return resp.StatusCode, nil, true
		}
		return resp.StatusCode, raw, true
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, false
	}
	return resp.StatusCode, raw, true
}

// isUUID reports whether the value has the canonical 8-4-4-4-12 shape.
//
// ⚠️ A session id that is not a UUID cannot be a wrapper key, so the probe
// reports `none` without a request rather than asking the wrapper about a value
// it will never hold.
func isUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i, r := range value {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !isHexRune(r) {
				return false
			}
		}
	}
	return true
}

func isHexRune(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

// shortID renders the first eight characters of an id for a log line.
func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// itoa renders an int without pulling strconv into the call sites.
func itoa(value int) string {
	return strconv.Itoa(value)
}

// Compile-time guards: the client must satisfy both of its interfaces.
var (
	_ ClaudeWrapperClient     = (*claudeWrapperClient)(nil)
	_ WrapperMessageDeliverer = (*claudeWrapperClient)(nil)
)
