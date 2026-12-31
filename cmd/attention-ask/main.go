// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command attention-ask is the Go replacement for claude-supervisor's
// attention-ask.py — a thin client of the attention store's HTTP API.
//
// It ports the `poll` verb — the read half of the board-answers pair:
// `poll <item-id>` fetches one card and prints a single terminal token the
// caller gates on — and the `post` verb: the core store POST, pane-ask,
// store-verified manager-decline, reload-route, wide-reach and manager-settleable
// refusals, producer_kind resolution, the manager-first gate and the
// posted-closer record. It also ports `post-batch` (one numbered-list card from
// repeated --task flags) and `decline` (the manager's answer/decline carriers
// the manager-first gate reads), so the whole Python script is covered.
//
// OUTPUT TOKENS — the vocabulary is the store's, not this command's, and a
// caller must read every non-ANSWERED token the same way: the gate is NOT
// released.
//
//	OPEN                      still unanswered
//	ANSWERED: <content>       the operator accepted — the only token that releases
//	DECLINED: <content>       the bottom Dismiss: a deliberate decline, not an accept
//	HIDDEN                    the corner X: handled elsewhere, nothing routed back
//	NOT_OPERATOR_ANSWERED: …  the card moved on evidence the operator did not give
//	FAILED: <reason>          store unreachable, or the item is unreadable
//	REFUSED: <reason>         a bad argument (a non-item-id), not a failed lookup
//
// Exit codes: 0 for every card terminal (OPEN through NOT_OPERATOR_ANSWERED — a
// poll that reached the store and read the card succeeded, whatever the card
// says), 1 for a store/transport failure, 2 for a refused argument. The split
// matters: a non-zero exit on OPEN would read as a broken poll and invite a
// retry against a card that is simply still waiting.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

const (
	// storeItemIDLen is the length of a store item id — 32 hex characters, the
	// shape the store mints. A poll refuses anything else here rather than at the
	// store's 404, so a caller can tell "you polled the wrong id" (REFUSED) from
	// "the card is gone" (FAILED: no such item).
	storeItemIDLen = 32

	// defaultStoreTimeout mirrors attention-ask.py's ATTENTION_STORE_TIMEOUT
	// default (10 s), distinct from approve-run's 5 s: poll runs unattended on a
	// loop tick and would rather wait than misread a slow store as gone.
	defaultStoreTimeout = 10 * time.Second
)

const hexDigits = "0123456789abcdefABCDEF"

// main dispatches the subcommands. An unknown verb is a refused argument, never
// a guess.
func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}

// run is the testable entry point: it takes the argument vector and an output
// writer so a golden test can capture the exact bytes each terminal prints.
func run(args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(
			os.Stderr,
			"usage: attention-ask {poll <item-id> [--answered-at] [--claim] | consume <item-id> --answer-id … --claim-token … | post --dedup-key … --payload … | post-batch --dedup-key … --task … | decline --worker … --dedup-key …}",
		)
		return 2
	}
	switch args[0] {
	case "poll":
		return runPoll(args[1:], out)
	case "consume":
		return runConsume(args[1:], out)
	case "post":
		return runPost(args[1:], out)
	case "post-batch":
		return runPostBatch(args[1:], out)
	case "decline":
		return runDecline(args[1:], out)
	default:
		fmt.Fprintf(
			os.Stderr,
			"attention-ask: unknown subcommand %q (have: poll, consume, post, post-batch, decline)\n",
			args[0],
		)
		return 2
	}
}

// runPoll implements `poll <item-id> [--answered-at]`. attention-ask.py accepts
// the flag before or after the positional (argparse allows interspersed), so the
// flag is pulled out first and the remainder treated as positionals — stdlib
// flag.Parse stops at the first non-flag argument, which would refuse the
// documented `poll <id> --answered-at` form with a spurious two-arg error.
// takeFlagValue returns the value following a flag at args[i]. ok is false when
// the value is missing or looks like another flag, so a bare `--session` is
// refused instead of silently swallowing the next argument.
func takeFlagValue(args []string, i int) (value string, next int, ok bool) {
	if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
		return "", i, false
	}
	return args[i+1], i + 1, true
}

func runPoll(args []string, out io.Writer) int {
	answeredAt := false
	claim := false
	session := ""
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--answered-at", "-answered-at":
			answeredAt = true
		case "--claim", "-claim":
			claim = true
		case "--session", "-session":
			value, next, ok := takeFlagValue(args, i)
			if !ok {
				fmt.Fprintln(out, "REFUSED: --session needs a session id")
				return 2
			}
			session = value
			i = next
		default:
			positional = append(positional, args[i])
		}
	}
	if session != "" && !claim {
		fmt.Fprintln(out, "REFUSED: --session is only valid with --claim")
		return 2
	}
	if len(positional) != 1 {
		fmt.Fprintln(os.Stderr, "attention-ask poll: exactly one item id is required")
		return 2
	}
	itemID := positional[0]
	if !isStoreItemID(itemID) {
		// Match attention-ask.py's message shape (single-quoted id) so a caller
		// grepping the token sees the same line.
		fmt.Fprintf(out,
			"REFUSED: '%s' is not a store item id — one is %d hex characters, and "+
				"this is %d. A store id truncated by hand and the open-items "+
				"ledger's own display id both land here. Neither is pollable and "+
				"NEITHER MEANS THE ITEM IS GONE: poll the id from the post's "+
				"`ITEM_ID:` line.\n",
			itemID, storeItemIDLen, len(itemID))
		return 2
	}

	cfg := loadConfig()
	item, code := fetchItem(context.Background(), cfg, itemID, out)
	if code != 0 {
		return code
	}
	// ⚠️ A plain poll is READ-ONLY. Only an explicit --claim claims the answer
	// generation and prints the lease token; consuming it is a separate
	// `attention-ask consume` call.
	if claim && item.AnsweredAt != nil {
		if session == "" {
			session = strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))
		}
		if session == "" {
			fmt.Fprintln(
				out,
				"REFUSED: --claim needs a session id (--session or CLAUDE_CODE_SESSION_ID)",
			)
			return 2
		}
		if code := claimAnswer(cfg, itemID, item.AnswerID, session, out); code != 0 {
			return code
		}
	}
	return renderPoll(item, answeredAt, out)
}

// claimAnswer POSTs the claim for the item's current answer generation and
// prints the CLAIMED line carrying the lease token a consume must present.
func claimAnswer(
	cfg config,
	itemID string,
	answerID pkg.AnswerID,
	session string,
	out io.Writer,
) int {
	body, err := json.Marshal(map[string]string{
		"answer_id":  string(answerID),
		"session_id": session,
	})
	if err != nil {
		fmt.Fprintf(out, "FAILED: encoding the claim failed -- %v\n", err)
		return 1
	}
	endpoint := cfg.baseURL + "/api/1.0/attention/" + url.PathEscape(itemID) + "/claim-answer"
	data, status, err := postJSON(cfg, endpoint, body)
	if err != nil {
		fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", cfg.baseURL, err)
		return 1
	}
	if status < 200 || status >= 300 {
		fmt.Fprintf(out, "FAILED: claim refused (%d) -- %s\n",
			status, sanitizeOneLine(string(data)))
		return 1
	}
	var claim struct {
		ItemID         string `json:"item_id"`
		AnswerID       string `json:"answer_id"`
		SessionID      string `json:"session_id"`
		ClaimToken     string `json:"claim_token"`
		LeaseExpiresAt string `json:"lease_expires_at"`
	}
	if err := json.Unmarshal(data, &claim); err != nil {
		fmt.Fprintf(out, "FAILED: store returned an unreadable claim -- %v\n", err)
		return 1
	}
	fmt.Fprintf(out,
		"CLAIMED: item_id=%s answer_id=%s session_id=%s claim_token=%s lease_expires_at=%s\n",
		claim.ItemID, claim.AnswerID, claim.SessionID, claim.ClaimToken, claim.LeaseExpiresAt)
	return 0
}

// runConsume implements `consume <item-id> --answer-id <id> --claim-token <token>`:
// it records the durable consumption receipt for the claimed answer and
// settles the card, printing the CONSUMED line with the recorded receipt.
func runConsume(args []string, out io.Writer) int {
	answerID := ""
	claimToken := ""
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--answer-id", "-answer-id":
			value, next, ok := takeFlagValue(args, i)
			if !ok {
				fmt.Fprintln(out, "REFUSED: --answer-id needs an answer id")
				return 2
			}
			answerID = value
			i = next
		case "--claim-token", "-claim-token":
			value, next, ok := takeFlagValue(args, i)
			if !ok {
				fmt.Fprintln(out, "REFUSED: --claim-token needs a token")
				return 2
			}
			claimToken = value
			i = next
		default:
			positional = append(positional, args[i])
		}
	}
	if len(positional) != 1 {
		fmt.Fprintln(os.Stderr, "attention-ask consume: exactly one item id is required")
		return 2
	}
	itemID := positional[0]
	if !isStoreItemID(itemID) {
		fmt.Fprintf(out,
			"REFUSED: '%s' is not a store item id — one is %d hex characters, and this is %d.\n",
			itemID, storeItemIDLen, len(itemID))
		return 2
	}
	if answerID == "" || claimToken == "" {
		fmt.Fprintln(
			os.Stderr,
			"attention-ask consume: --answer-id and --claim-token are required",
		)
		return 2
	}
	cfg := loadConfig()
	body, err := json.Marshal(map[string]string{
		"answer_id":   answerID,
		"claim_token": claimToken,
	})
	if err != nil {
		fmt.Fprintf(out, "FAILED: encoding the consume failed -- %v\n", err)
		return 1
	}
	endpoint := cfg.baseURL + "/api/1.0/attention/" + url.PathEscape(itemID) + "/consume-answer"
	data, status, err := postJSON(cfg, endpoint, body)
	if err != nil {
		fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", cfg.baseURL, err)
		return 1
	}
	if status < 200 || status >= 300 {
		fmt.Fprintf(out, "FAILED: consume refused (%d) -- %s\n",
			status, sanitizeOneLine(string(data)))
		return 1
	}
	var receipt struct {
		ItemID     string `json:"item_id"`
		AnswerID   string `json:"answer_id"`
		SessionID  string `json:"session_id"`
		Carrier    string `json:"carrier"`
		ConsumedAt string `json:"consumed_at"`
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		fmt.Fprintf(out, "FAILED: store returned an unreadable receipt -- %v\n", err)
		return 1
	}
	fmt.Fprintf(out,
		"CONSUMED: item_id=%s answer_id=%s session_id=%s carrier=%s consumed_at=%s\n",
		receipt.ItemID, receipt.AnswerID, receipt.SessionID, receipt.Carrier, receipt.ConsumedAt)
	return 0
}

// postJSON POSTs one JSON body and returns the response body and status code.
func postJSON(cfg config, endpoint string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequestWithContext( // #nosec G704 -- host is trusted env config; itemID is validated 32-hex and url-escaped
		context.Background(),
		http.MethodPost,
		endpoint,
		bytes.NewReader(body),
	)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	client := &http.Client{Timeout: cfg.timeout}
	resp, err := client.Do(
		req,
	) // #nosec G704 -- host is trusted env config; itemID is validated 32-hex and url-escaped
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	glog.V(2).Infof("job=attention-ask action=post status=%d", resp.StatusCode)
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

// config carries the store endpoint settings, resolved once per invocation.
type config struct {
	baseURL string
	token   string
	timeout time.Duration
}

// loadConfig resolves the store URL, token and timeout from the same environment
// variables attention-ask.py reads, so a caller repointed at this binary keeps
// its configuration.
func loadConfig() config {
	return config{
		baseURL: storeURL(),
		token:   strings.TrimSpace(os.Getenv("ATTENTION_STORE_TOKEN")),
		timeout: storeTimeout(),
	}
}

// storeURL prefers ATTENTION_STORE_URL, then ATTENTION_BOARD_URL, then the
// localhost default — the same precedence approve-run uses.
func storeURL() string {
	for _, name := range []string{"ATTENTION_STORE_URL", "ATTENTION_BOARD_URL"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return strings.TrimRight(value, "/")
		}
	}
	return "http://localhost:18080"
}

// storeTimeout reads ATTENTION_STORE_TIMEOUT (seconds, float) and falls back to
// the 10 s default on any unparseable or non-positive value.
func storeTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("ATTENTION_STORE_TIMEOUT"))
	if raw == "" {
		return defaultStoreTimeout
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || seconds <= 0 {
		return defaultStoreTimeout
	}
	return time.Duration(seconds * float64(time.Second))
}

// fetchItem GETs one item. On success it returns the decoded item and code 0;
// on any failure it prints the matching FAILED line and returns a non-zero code.
func fetchItem(
	ctx context.Context,
	cfg config,
	itemID string,
	out io.Writer,
) (pkg.Item, int) {
	req, err := http.NewRequestWithContext( // #nosec G704 -- host is trusted env config; itemID is validated 32-hex and url-escaped
		ctx,
		http.MethodGet,
		cfg.baseURL+"/api/1.0/attention/"+url.PathEscape(itemID),
		nil,
	)
	if err != nil {
		fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", cfg.baseURL, err)
		return pkg.Item{}, 1
	}
	req.Header.Set("Accept", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}

	client := &http.Client{Timeout: cfg.timeout}
	resp, err := client.Do(
		req,
	) // #nosec G704 -- request host is trusted env config; itemID validated 32-hex
	if err != nil {
		printTransportFailure(cfg, err, out)
		return pkg.Item{}, 1
	}
	defer func() { _ = resp.Body.Close() }()
	glog.V(2).Infof("job=attention-ask action=poll item=%s status=%d", itemID, resp.StatusCode)

	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		fmt.Fprintf(out,
			"FAILED: reading store response for %s (status %d) failed -- %v\n",
			itemID, resp.StatusCode, readErr)
		return pkg.Item{}, 1
	}
	if resp.StatusCode == http.StatusNotFound {
		// The ordinary case: the item was answered, closed or pruned between ticks.
		fmt.Fprintf(out, "FAILED: no such item %s\n", itemID)
		return pkg.Item{}, 1
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Collapse the echoed body to one bounded line: an embedded newline would
		// let a store/proxy body carrying a line beginning `ANSWERED:` print a
		// second stdout line a line-grepping caller reads as the releasing token.
		fmt.Fprintf(out,
			"FAILED: store returned %d for %s -- %s\n",
			resp.StatusCode, itemID, sanitizeOneLine(string(body)))
		return pkg.Item{}, 1
	}

	var item pkg.Item
	if err := json.Unmarshal(body, &item); err != nil {
		fmt.Fprintf(out, "FAILED: store returned an unreadable item %s -- %v\n", itemID, err)
		return pkg.Item{}, 1
	}
	return item, 0
}

// printTransportFailure names a timeout as a timeout. A poll writes nothing, so
// a timeout here carries no ambiguity about the store's state (unlike post) and
// must not claim one — the message therefore omits the item_may_exist clause.
func printTransportFailure(cfg config, err error, out io.Writer) {
	if isTimeout(err) {
		fmt.Fprintf(out,
			"FAILED: attention store at %s did not answer within %gs "+
				"(timed out — which is NOT proof the store is unreachable).\n",
			cfg.baseURL, cfg.timeout.Seconds())
		return
	}
	fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", cfg.baseURL, err)
}

// isTimeout reports whether err is a deadline/timeout, the one transport failure
// whose message differs from "unreachable".
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) {
		return timeoutErr.Timeout()
	}
	return false
}

// renderPoll maps one item to its terminal token, exactly as attention-ask.py's
// cmd_poll does. The verdict comes from the store-side classifier so the two
// arms cannot drift.
func renderPoll(item pkg.Item, answeredAt bool, out io.Writer) int {
	verdict, reason := pkg.ClassifyAnswerAttribution(context.Background(), item)
	described := describeAnswer(item)

	// OPEN is the one terminal meaning "still unanswered": reached only when the
	// record is still open AND carries neither an answer nor an act. An item that
	// moved but whose mover cannot be attributed falls through to
	// NOT_OPERATOR_ANSWERED rather than reading as open — failing closed.
	if verdict == pkg.AttributionVerdictNothing && described == "" && item.State == pkg.OpenState {
		fmt.Fprintln(out, "OPEN")
		return 0
	}

	answeredBy := item.AnsweredBy
	answeredClient := describeClient(item)
	content := described
	if content == "" {
		content = fmt.Sprintf("(no answer content recorded; item is %s)", item.State)
	}

	switch verdict {
	case pkg.AttributionVerdictAttributed:
		fmt.Fprintf(out, "ANSWERED: %s\n", content)
		printAttribution(answeredBy, answeredClient, out)
		if answeredAt && item.AnsweredAt != nil {
			fmt.Fprintf(out, "ANSWERED_AT: %s\n", item.AnsweredAt.String())
		}
		return 0
	case pkg.AttributionVerdictDeclined:
		fmt.Fprintf(out, "DECLINED: %s\n", content)
		printAttribution(answeredBy, answeredClient, out)
		return 0
	case pkg.AttributionVerdictHidden:
		fmt.Fprintln(out, "HIDDEN")
		printAttribution(answeredBy, answeredClient, out)
		return 0
	default:
		// NOTHING-with-content, UNATTRIBUTED, AUTOMATED: the poll succeeded and the
		// item moved, but not on the operator's evidence. Return 0 — a non-zero
		// exit would read as a broken poll and invite a retry.
		fmt.Fprintf(out, "NOT_OPERATOR_ANSWERED: %s -- %s\n", content, reason)
		printAttribution(answeredBy, answeredClient, out)
		return 0
	}
}

// printAttribution emits the actor and client lines a terminal names, when the
// store recorded them.
func printAttribution(answeredBy, answeredClient string, out io.Writer) {
	if answeredBy != "" {
		fmt.Fprintf(out, "ANSWERED_BY: %s\n", answeredBy)
	}
	if answeredClient != "" {
		fmt.Fprintf(out, "ANSWERED_CLIENT: %s\n", answeredClient)
	}
}

// describeAnswer renders the stored answer content: a multi-question item's
// `answers` first, else the single `answer`. Mirrors attention-ask.py's
// describe_answer — the two fields are mutually exclusive by construction, and a
// reader that stops at one reads half the schema.
func describeAnswer(item pkg.Item) string {
	if len(item.Answers) > 0 {
		rendered := make([]string, 0, len(item.Answers))
		for _, qa := range item.Answers {
			if d := describeOne(qa.Answer); d != "" {
				rendered = append(rendered, qa.Question+": "+d)
			}
		}
		if len(rendered) > 0 {
			return strings.Join(rendered, "; ")
		}
	}
	if item.Answer != nil {
		return describeOne(*item.Answer)
	}
	return ""
}

// describeOne renders one answer entry: `kind: v1, v2` when it carries values,
// `kind: value` when it carries one, else the bare kind. A `skip` renders as the
// bare word rather than `skip ` with nothing after it, which would read as a
// truncated option answer.
func describeOne(answer pkg.Answer) string {
	if answer.Kind == "" {
		return ""
	}
	if len(answer.Values) > 0 {
		return fmt.Sprintf("%s: %s", answer.Kind, strings.Join(answer.Values, ", "))
	}
	if answer.Value != "" {
		return fmt.Sprintf("%s: %s", answer.Kind, answer.Value)
	}
	return string(answer.Kind)
}

// describeClient renders the store-recorded answering client, or "" when none
// was recorded. `forwarded_for` rides in its own parenthetical and never
// replaces `remote_addr` — the header is caller-set and a weaker class.
func describeClient(item pkg.Item) string {
	client := item.AnsweredClient
	if client == nil {
		return ""
	}
	parts := make([]string, 0, 2)
	if client.UserAgent != "" {
		parts = append(parts, client.UserAgent)
	}
	if client.RemoteAddr != "" {
		parts = append(parts, "@ "+client.RemoteAddr)
	}
	rendered := strings.Join(parts, " ")
	if client.ForwardedFor != "" {
		if rendered != "" {
			rendered = fmt.Sprintf("%s (forwarded_for: %s)", rendered, client.ForwardedFor)
		} else {
			rendered = "forwarded_for: " + client.ForwardedFor
		}
	}
	return rendered
}

// sanitizeOneLineMax is the longest response body echoed into a FAILED line.
const sanitizeOneLineMax = 300

// sanitizeOneLine collapses s to a single bounded line so a response body echoed
// into a FAILED message cannot smuggle a second stdout line past a caller that
// greps for a terminal token.
func sanitizeOneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if len(s) > sanitizeOneLineMax {
		s = s[:sanitizeOneLineMax] + "…"
	}
	return s
}

// isStoreItemID reports whether candidate has the shape the store mints for an
// item id — 32 hex characters. Shape only: a well-formed but unknown id still
// reaches the store to be told it is absent.
func isStoreItemID(candidate string) bool {
	if len(candidate) != storeItemIDLen {
		return false
	}
	for _, c := range candidate {
		if !strings.ContainsRune(hexDigits, c) {
			return false
		}
	}
	return true
}

// defaultAskTTLHours mirrors attention-ask.py's DEFAULT_ASK_TTL_HOURS: a card
// posted without --expires-at is bounded to now + 24 h, so it cannot outlive a
// dead producer forever.
const defaultAskTTLHours = 24.0

// multiFlag collects a repeated string flag (--option a --option b).
type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }

func (m *multiFlag) Set(value string) error {
	*m = append(*m, value)
	return nil
}

// postOption is one entry of the store's `options` list.
type postOption struct {
	Label       string `json:"label"`
	Recommended bool   `json:"recommended"`
}

// postBody is the POST /api/1.0/attention request body. Omitted fields match
// attention-ask.py's post_question: risk/context/options/expires_at are sent
// only when present, so an absent field reads as "declared nothing" rather than
// a present field holding "".
type postBody struct {
	ProducerID      string       `json:"producer_id"`
	ProducerKind    string       `json:"producer_kind"`
	LivenessRef     string       `json:"liveness_ref"`
	DedupKey        string       `json:"dedup_key"`
	InterruptClass  string       `json:"interrupt_class"`
	Payload         string       `json:"payload"`
	AnswerMechanism string       `json:"answer_mechanism"`
	Risk            string       `json:"risk,omitempty"`
	Context         string       `json:"context,omitempty"`
	Options         []postOption `json:"options,omitempty"`
	ExpiresAt       string       `json:"expires_at,omitempty"`
	// OperatorOnly is the store's one producer lever over routing, set only
	// after --manager-declined verified against the store: a manager has
	// already declined, so the re-post must not resolve back to that manager.
	OperatorOnly bool `json:"operator_only,omitempty"`
}

// postedItem is the store's reply to a create — only the id is read.
type postedItem struct {
	ItemID string `json:"item_id"`
}

// runPost implements `post --dedup-key … --payload …`. It posts one card and
// prints `ITEM_ID:` + `POLL:` on success. Ported from attention-ask.py: the
// core store POST, the pane-ask refusal, the store-verified --manager-declined
// path, the reload-route / wide-reach / manager-settleable refusals,
// producer_kind resolution, and the manager-first gate.
func runPost(args []string, out io.Writer) int {
	pa, err := parsePostArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "attention-ask post: %v\n", err)
		return 2
	}
	body, refusal := buildPostBody(pa)
	if refusal != "" {
		fmt.Fprintf(out, "REFUSED: %s\n", refusal)
		return 2
	}
	routeRefusal, routeNote := reloadRouteVerdict(
		body.Options, pa.payload, pa.subject, supervisorScriptsDir(),
	)
	if routeRefusal != "" && !pa.force {
		fmt.Fprintf(out, "REFUSED: %s\n", routeRefusal)
		return 2
	}
	if routeNote != "" {
		fmt.Fprintln(out, routeNote)
	}
	if !pa.force && managerSettleableOnly(body.Options, body.ProducerID) {
		fmt.Fprintf(out, "REFUSED: %s\n", managerSettleableRefusal)
		return 2
	}
	if !pa.force {
		if refusal := managerTwoWayRefusal(body.Payload, pa.dedupKey, body.ProducerID); refusal != "" {
			fmt.Fprintf(out, "REFUSED: %s\n", refusal)
			return 2
		}
	}
	if refusal := paneAskRefusal(pa.payload, pa.context); refusal != "" {
		fmt.Fprintf(out, "REFUSED: %s\n", refusal)
		return 2
	}
	wideReach := wideReachRefusal(
		body.Options, body.ProducerID, supervisorScriptsDir(), obsidianRoot(),
	)
	if wideReach != "" && !pa.force {
		fmt.Fprintf(out, "REFUSED: %s\n", wideReach)
		return 2
	}
	cfg := loadConfig()
	managerDeclined := false
	if pa.managerDeclined != "" {
		verified, code := verifyManagerDeclined(cfg, pa, body.ProducerID, out)
		if code != 0 {
			return code
		}
		managerDeclined = verified
		body.OperatorOnly = verified
	}
	if code := applyManagerFirstGate(pa, &body, managerDeclined, out); code != 0 {
		return code
	}
	body.ProducerKind = producerKindFor(cfg, body.ProducerID, body.ProducerKind)
	itemID, code := postItem(cfg, body, out)
	if code != 0 {
		return code
	}
	recordPostedCloser(body.ProducerID, pa.closer, pa.dedupKey, itemID)
	fmt.Fprintf(out, "ITEM_ID: %s\n", itemID)
	fmt.Fprintf(out, "POLL: attention-ask poll %s\n", itemID)
	return 0
}

// postArgs is the parsed command line for `post`.
type postArgs struct {
	dedupKey        string
	payload         string
	context         string
	recommend       string
	producerID      string
	producerKind    string
	livenessRef     string
	interruptClass  string
	risk            string
	mechanism       string
	expiresAt       string
	optionLabels    []string
	managerDeclined string
	force           bool
	subject         string
	vault           string
	closer          string
}

// parsePostArgs parses the flag vector. A parse error (or a stray positional) is
// returned to the caller as a refused argument.
func parsePostArgs(args []string) (postArgs, error) {
	flags := flag.NewFlagSet("post", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var pa postArgs
	flags.StringVar(&pa.dedupKey, "dedup-key", "", "")
	flags.StringVar(&pa.payload, "payload", "", "")
	flags.StringVar(&pa.context, "context", "", "")
	flags.StringVar(&pa.recommend, "recommend", "", "")
	flags.StringVar(&pa.producerID, "producer-id", "", "")
	flags.StringVar(&pa.producerKind, "producer-kind", "session", "")
	flags.StringVar(&pa.livenessRef, "liveness-ref", "", "")
	flags.StringVar(&pa.interruptClass, "interrupt-class", "pick", "")
	flags.StringVar(&pa.risk, "risk", "", "")
	flags.StringVar(&pa.mechanism, "mechanism", "message", "")
	flags.StringVar(&pa.expiresAt, "expires-at", "", "")
	flags.StringVar(&pa.managerDeclined, "manager-declined", "", "")
	flags.BoolVar(&pa.force, "force", false, "")
	flags.StringVar(&pa.subject, "subject", "", "")
	flags.StringVar(&pa.vault, "vault", "", "")
	flags.StringVar(&pa.closer, "closer", "", "")
	var opts multiFlag
	flags.Var(&opts, "option", "")
	if err := flags.Parse(args); err != nil {
		return postArgs{}, err
	}
	if flags.NArg() != 0 {
		return postArgs{}, errors.New("unexpected positional argument")
	}
	pa.optionLabels = opts
	return pa, nil
}

// buildPostBody validates the parsed args and assembles the store request, or
// returns a refusal message ("" when the body is ready).
func buildPostBody(pa postArgs) (postBody, string) {
	if pa.dedupKey == "" {
		return postBody{}, "--dedup-key is required"
	}
	if pa.payload == "" {
		return postBody{}, "--payload is required"
	}
	pid := resolveProducerID(pa)
	if pid == "" {
		return postBody{}, "no --producer-id and CLAUDE_CODE_SESSION_ID is unset, " +
			"so this item would have no producer to poll it back. Pass " +
			"--producer-id explicitly."
	}
	if refusal := validatePostEnums(pa); refusal != "" {
		return postBody{}, refusal
	}
	options, refusal := buildOptions(pa.optionLabels, pa.recommend)
	if refusal != "" {
		return postBody{}, refusal
	}
	expires, refusal := expiresAtOrDefault(pa.expiresAt)
	if refusal != "" {
		return postBody{}, refusal
	}
	lref := pa.livenessRef
	if lref == "" {
		lref = "owner:" + pid
	}
	return postBody{
		ProducerID:      pid,
		ProducerKind:    pa.producerKind,
		LivenessRef:     lref,
		DedupKey:        pa.dedupKey,
		InterruptClass:  pa.interruptClass,
		Payload:         pa.payload,
		AnswerMechanism: pa.mechanism,
		Risk:            pa.risk,
		Context:         pa.context,
		Options:         options,
		ExpiresAt:       expires,
	}, ""
}

// resolveProducerID returns the producer id a post names: --producer-id, else
// CLAUDE_CODE_SESSION_ID. Shared by the body builder and the manager-declined
// binding check so the two cannot disagree about whose card this is.
func resolveProducerID(pa postArgs) string {
	pid := strings.TrimSpace(pa.producerID)
	if pid == "" {
		pid = strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))
	}
	return pid
}

// validatePostEnums checks the closed-enum flags (producer-kind, mechanism,
// risk) and the ack-has-no-choices rule. It returns a refusal message, or "".
func validatePostEnums(pa postArgs) string {
	switch pa.producerKind {
	case "session", "manager", "agent", "cron", "dark-factory":
	default:
		return fmt.Sprintf("--producer-kind %q is not one of session, manager, agent, "+
			"cron, dark-factory", pa.producerKind)
	}
	switch pa.mechanism {
	case "message", "ack":
	default:
		return fmt.Sprintf("--mechanism %q is not one of message, ack", pa.mechanism)
	}
	if pa.mechanism == "ack" && (len(pa.optionLabels) > 0 || pa.recommend != "") {
		return "--mechanism ack asks nothing, so --option and --recommend are not " +
			"allowed — post the card with no choices, or drop the --mechanism flag " +
			"to ask a message question."
	}
	switch pa.risk {
	case "", "routine", "decision", "risk":
	default:
		return fmt.Sprintf("--risk %q is not one of routine, decision, risk", pa.risk)
	}
	return ""
}

// buildOptions returns the store `options` list, or a refusal message ("" when
// ok). It mirrors attention-ask.py's build_options: an empty label is refused,
// and a --recommend naming a label not in --option is refused.
func buildOptions(labels []string, recommend string) ([]postOption, string) {
	options := make([]postOption, 0, len(labels))
	for _, label := range labels {
		if strings.TrimSpace(label) == "" {
			return nil, "--option must not be empty"
		}
		options = append(options, postOption{Label: label, Recommended: label == recommend})
	}
	if recommend != "" {
		found := false
		for _, label := range labels {
			if label == recommend {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Sprintf("--recommend %q is not one of the --option labels", recommend)
		}
	}
	return options, ""
}

// expiresAtOrDefault returns the caller's --expires-at, or now + the TTL
// (ATTENTION_ASK_TTL_HOURS, default 24 h). A bad --expires-at is a refusal.
func expiresAtOrDefault(raw string) (string, string) {
	if raw != "" {
		if _, err := time.Parse(time.RFC3339, raw); err != nil {
			return "", fmt.Sprintf("--expires-at %q is not an RFC3339 timestamp.", raw)
		}
		return raw, ""
	}
	hours := askTTLHours()
	return time.Now().UTC().
		Add(time.Duration(hours * float64(time.Hour))).
		Format(time.RFC3339), ""
}

// askTTLHours reads ATTENTION_ASK_TTL_HOURS (float) and falls back to the 24 h
// default on any unparseable or non-positive value.
func askTTLHours() float64 {
	raw := strings.TrimSpace(os.Getenv("ATTENTION_ASK_TTL_HOURS"))
	if raw == "" {
		return defaultAskTTLHours
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || value <= 0 {
		return defaultAskTTLHours
	}
	return value
}

// postItem POSTs one card and returns its id, or a non-zero code after printing
// a FAILED line. On a transport timeout it names the item's existence as
// UNKNOWN — the store may have committed the card before the client gave up.
func postItem(cfg config, body postBody, out io.Writer) (string, int) {
	data, err := json.Marshal(body)
	if err != nil {
		fmt.Fprintf(out, "FAILED: encoding the request failed -- %v\n", err)
		return "", 1
	}
	req, err := http.NewRequestWithContext( // #nosec G704 -- host is trusted env config
		context.Background(),
		http.MethodPost,
		cfg.baseURL+"/api/1.0/attention",
		bytes.NewReader(data),
	)
	if err != nil {
		fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", cfg.baseURL, err)
		return "", 1
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}

	client := &http.Client{Timeout: cfg.timeout}
	resp, err := client.Do(req) // #nosec G704 -- host is trusted env config
	if err != nil {
		printPostTransportFailure(cfg, err, out)
		return "", 1
	}
	defer func() { _ = resp.Body.Close() }()
	glog.V(2).
		Infof("job=attention-ask action=post dedup=%s status=%d", body.DedupKey, resp.StatusCode)

	respBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		fmt.Fprintf(out, "FAILED: reading store response failed -- %v\n", readErr)
		return "", 1
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(out, "FAILED: store returned %d for the push -- %s\n",
			resp.StatusCode, sanitizeOneLine(string(respBody)))
		return "", 1
	}
	var item postedItem
	if err := json.Unmarshal(respBody, &item); err != nil {
		fmt.Fprintf(out, "FAILED: store returned an unreadable item -- %v\n", err)
		return "", 1
	}
	if item.ItemID == "" {
		fmt.Fprintln(out, "FAILED: store returned no item id")
		return "", 1
	}
	return item.ItemID, 0
}

// printPostTransportFailure names a timeout as a timeout AND, on the POST path,
// names the item's existence as UNKNOWN — the store may have committed the card
// before the client gave up. The retry is safe (same producer_id + dedup_key is
// suppressed), so the message says to re-post the same key.
func printPostTransportFailure(cfg config, err error, out io.Writer) {
	if isTimeout(err) {
		fmt.Fprintf(out,
			"FAILED: attention store at %s did not answer within %gs "+
				"(timed out — which is NOT proof the store is unreachable).\n",
			cfg.baseURL, cfg.timeout.Seconds())
		fmt.Fprintln(out,
			"  ⚠️ The item's existence is UNKNOWN: the store may have created the "+
				"card before this client gave up waiting. Re-post the SAME "+
				"--dedup-key to retry — the store suppresses a duplicate push on "+
				"the same producer_id + dedup_key, so the retry cannot post twice.")
		return
	}
	fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", cfg.baseURL, err)
}
