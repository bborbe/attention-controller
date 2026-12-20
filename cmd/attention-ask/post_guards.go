// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

const (
	// approveDedupPrefix is the dedup-key prefix an approve-run card carries —
	// cmd/approve-run builds `command-approval:<key>`. It is what proves a cited
	// card came from the approve-run helper rather than another approve-class
	// card, and it is the first check managerDeclineVerdict makes.
	approveDedupPrefix = "command-approval:"

	// releasingAnswerPrefix is where an answer that RELEASES the command starts.
	// cmd/approve-run's verdict() is the authority; this mirrors it narrowly for
	// the decline check.
	releasingAnswerPrefix = "run it"

	// decliningDecision is the `decision` value that means declined.
	decliningDecision = "deny"
)

// paneAskPattern matches a card asking the operator to type into a pane — a
// thing the asking session owns (pane text goes through claude-wrapper).
var paneAskPattern = regexp.MustCompile(
	`(?i)\btype\s+(?:anything|something|this|that)\s+in(?:to)?\s+pane\s+(\d+)\b` +
		`|\bin\s+pane\s+(\d+)\s+and\s+press\s+enter\b`,
)

// paneAskRefusal refuses a card whose text asks the operator to type into a
// pane, ported from attention-ask.py's pane_ask_refusal.
//
// BOTH pane states refuse: a live pane is still not the operator's to poke —
// the keystroke is the session's own — and a dead pane has nothing to poke at,
// so there is no card worth posting either way.
func paneAskRefusal(payload, context string) string {
	parts := make([]string, 0, 2)
	if payload != "" {
		parts = append(parts, payload)
	}
	if context != "" {
		parts = append(parts, context)
	}
	match := paneAskPattern.FindStringSubmatch(strings.Join(parts, " "))
	if match == nil {
		return ""
	}
	pane := match[1]
	if pane == "" {
		pane = match[2]
	}
	return fmt.Sprintf(
		"this card asks the operator to type into pane %s, which is the asking "+
			"session's own action: send the text through claude-wrapper's pane "+
			"route (POST /api/1.0/panes/%s/text) and press Enter yourself, or "+
			"drop the ask if that pane is gone.",
		pane, pane,
	)
}

// managerDeclineVerdict reports (declined, refusal) for a cited approve card,
// from its stored record — the pure half of attention-ask.py's
// manager_decline_verdict. (true, "") only when the card is a real store item,
// approve-class, manager-tier, NOT released, and bound to this post.
//
// ⚠️ Fail closed on every branch: the cited id is a string the caller typed, so
// an unverified input would let any worker skip its manager by naming a card it
// holds no decline for. Unknown is not consent.
func managerDeclineVerdict(card pkg.Item, producerID, dedupKey string) (bool, string) {
	itemID := card.ItemID.String()
	if itemID == "" {
		return false, "the cited card did not resolve in the store"
	}
	key := card.DedupKey.String()
	if !strings.HasPrefix(key, approveDedupPrefix) {
		return false, fmt.Sprintf(
			"card %s is not approve-class: its dedup_key does not start '%s'",
			itemID, approveDedupPrefix,
		)
	}
	target := card.Target.String()
	if !isManagerTarget(target) {
		return false, fmt.Sprintf(
			"card %s is not manager-tier: its target is '%s', which is not "+
				"goal:/topic:/fleet",
			itemID, truncateRunes(target, 40),
		)
	}
	if producerID == "" || dedupKey == "" {
		return false, fmt.Sprintf(
			"card %s cannot be bound: the post names no producer or no dedup "+
				"key to bind it to",
			itemID,
		)
	}
	owner := card.ProducerID.String()
	if owner != producerID {
		return false, fmt.Sprintf(
			"card %s belongs to another producer ('%s'), not the session citing it",
			itemID, truncateRunes(owner, 20),
		)
	}
	if key != dedupKey {
		return false, fmt.Sprintf(
			"card %s answers a different question: its dedup_key is '%s', not '%s'",
			itemID, truncateRunes(key, 40), truncateRunes(dedupKey, 40),
		)
	}
	if refusal := checkDeclineAnswer(card, itemID); refusal != "" {
		return false, refusal
	}
	if refusal := checkDeclineResolver(card, itemID, producerID); refusal != "" {
		return false, refusal
	}
	return true, ""
}

// checkDeclineAnswer verifies the card's stored answer is a DECLINE, mirroring
// cmd/approve-run's verdict(): a release wins over everything, a `deny` decision
// is the manager-decline field, and otherwise only a skip kind / `no…` label /
// bare `skip` text counts. It returns a refusal clause, or "" when ok.
func checkDeclineAnswer(card pkg.Item, itemID string) string {
	var kind, value string
	var values []string
	if card.Answer != nil {
		kind = string(card.Answer.Kind)
		value = card.Answer.Value
		values = card.Answer.Values
	}
	text := strings.TrimSpace(answerText(card))
	lowered := strings.ToLower(text)
	// Release check first, matching cmd/approve-run's verdict(): a case or
	// whitespace variant, or an Answer.Values release, still releases and is
	// NOT a manager decline.
	if strings.HasPrefix(lowered, releasingAnswerPrefix) {
		return fmt.Sprintf(
			"card %s was approved, not declined: its stored answer releases ('%s')",
			itemID, releasingAnswerPrefix,
		)
	}
	decision := string(card.Decision)
	// The verdict is stored in ONE OF TWO FIELDS, and both must be read:
	// attention-answer.py writes `--decision allow|deny` into `decision` and an
	// option label into `answer: {kind, value}`.
	if decision != "" {
		if decision != decliningDecision {
			return fmt.Sprintf(
				"card %s was decided '%s', not denied: only '%s' is a manager decline",
				itemID, decision, decliningDecision,
			)
		}
		return ""
	}
	if kind == "" && value == "" && len(values) == 0 {
		// A card can sit `closed` with NO answer recorded — a CLEAR, not a
		// decline. An absent answer is UNKNOWN and never licences the bypass.
		return fmt.Sprintf(
			"card %s carries no recorded answer: a cleared or unanswered card "+
				"is not a manager decline",
			itemID,
		)
	}
	if !isDeclineAnswer(kind, lowered) {
		// Mirror cmd/approve-run's verdict(): only a skip, a `no…` label or a
		// bare `skip` text is a decline. A hidden card or arbitrary typed text
		// is not a manager decline even when resolved_by is set.
		return fmt.Sprintf(
			"card %s carries an answer that is not a decline (kind '%s', text '%s')",
			itemID, kind, truncateRunes(text, 40),
		)
	}
	return ""
}

// checkDeclineResolver verifies the card records a manager resolver distinct
// from the posting producer. resolved_by is caller-declared, so the
// manager-tier target is the structural proof; this rejects an operator answer
// (no resolved_by) and a self-declared decline naming the producer itself.
func checkDeclineResolver(card pkg.Item, itemID, producerID string) string {
	resolvedBy := strings.TrimSpace(card.ResolvedBy)
	// WHO answered: the discriminator is `resolved_by`, not the answerer's
	// name — an absent resolved_by is the operator's own arm by construction.
	if resolvedBy == "" {
		return fmt.Sprintf(
			"card %s carries no resolved_by: an operator answer, not a manager "+
				"one — an operator decline keeps its cooldown and is not re-posted",
			itemID,
		)
	}
	if resolvedBy == producerID {
		return fmt.Sprintf(
			"card %s names the posting producer as resolved_by: a self-declared "+
				"decline is not a manager decline",
			itemID,
		)
	}
	return ""
}

// answerText mirrors cmd/approve-run's answerText: a multiple-values answer
// joins its values, else the single value.
func answerText(card pkg.Item) string {
	if card.Answer == nil {
		return ""
	}
	if len(card.Answer.Values) > 0 {
		return strings.Join(card.Answer.Values, ", ")
	}
	return card.Answer.Value
}

// isDeclineAnswer mirrors cmd/approve-run's verdict() decline arm: a skip
// kind, a `no…` label prefix, or a bare `skip` text.
func isDeclineAnswer(kind, lowered string) bool {
	if kind == string(pkg.SkipAnswerKind) {
		return true
	}
	if kind == string(pkg.HiddenAnswerKind) {
		return false
	}
	return strings.HasPrefix(lowered, "no") || lowered == "skip"
}

// isManagerTarget reports whether target names a manager tier.
func isManagerTarget(target string) bool {
	return strings.HasPrefix(target, string(pkg.FleetTarget)) ||
		strings.HasPrefix(target, pkg.GoalTargetPrefix) ||
		strings.HasPrefix(target, pkg.TopicTargetPrefix)
}

// truncateRunes returns s cut to at most n runes (Python's s[:n]).
func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// verifyManagerDeclined validates the cited --manager-declined id against the
// store and returns (verified, exitCode): 0 when the card is a verified manager
// decline (the caller then sets operator_only on the POST), non-zero after
// printing the matching REFUSED line.
//
// A cited id that is malformed, unreadable, or does not verify is a REFUSED
// (exit 2), never a fall-through: an unreadable store refuses rather than
// quietly re-routing the question to the manager the caller says declined it.
func verifyManagerDeclined(
	cfg config,
	pa postArgs,
	producerID string,
	out io.Writer,
) (bool, int) {
	cited := strings.TrimSpace(pa.managerDeclined)
	if !isStoreItemID(cited) {
		fmt.Fprintf(out, "REFUSED: --manager-declined '%s' is not a store item id\n", cited)
		return false, 2
	}
	card, refusal := fetchDeclineCard(cfg, cited)
	if refusal != "" {
		fmt.Fprintf(out, "REFUSED: --manager-declined %s: %s\n", cited, refusal)
		return false, 2
	}
	declined, refusal := managerDeclineVerdict(card, producerID, pa.dedupKey)
	if !declined {
		fmt.Fprintf(out, "REFUSED: %s\n", refusal)
		return false, 2
	}
	return true, 0
}

// fetchDeclineCard reads one store item for the --manager-declined check,
// returning the card or the refusal clause naming why it could not be read.
func fetchDeclineCard(cfg config, itemID string) (pkg.Item, string) {
	req, err := http.NewRequestWithContext( // #nosec G704 -- host is trusted env config; itemID validated 32-hex and url-escaped
		context.Background(),
		http.MethodGet,
		cfg.baseURL+"/api/1.0/attention/"+url.PathEscape(itemID),
		nil,
	)
	if err != nil {
		return pkg.Item{}, fmt.Sprintf(
			"the store could not be read (%v); a decline must be verifiable", err,
		)
	}
	req.Header.Set("Accept", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	client := &http.Client{Timeout: cfg.timeout}
	resp, err := client.Do(
		req,
	) // #nosec G704 -- host is trusted env config; itemID validated 32-hex
	if err != nil {
		return pkg.Item{}, fmt.Sprintf(
			"the store could not be read (%v); a decline must be verifiable", err,
		)
	}
	defer func() { _ = resp.Body.Close() }()
	glog.V(2).Infof(
		"job=attention-ask action=manager_declined_check item=%s status=%d",
		itemID,
		resp.StatusCode,
	)
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return pkg.Item{}, fmt.Sprintf(
			"the store could not be read (%v); a decline must be verifiable", readErr,
		)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return pkg.Item{}, fmt.Sprintf(
			"the store answered %d; a decline must be verifiable", resp.StatusCode,
		)
	}
	var card pkg.Item
	if err := json.Unmarshal(body, &card); err != nil {
		return pkg.Item{}, fmt.Sprintf(
			"the store's reply did not parse (%v)", err,
		)
	}
	return card, ""
}
