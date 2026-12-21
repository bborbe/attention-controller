// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"regexp"
	"strings"
)

var (
	// approveFenceRe captures the command from a fenced code block in the card
	// payload. It tolerates a language tag, which the helper does not emit today
	// but a hand-written card may carry.
	approveFenceRe = regexp.MustCompile("(?s)```[a-zA-Z0-9_-]*\n(.*?)\n```")
	// approveCwdRe captures the `cwd: `...`` line of the payload.
	approveCwdRe = regexp.MustCompile("(?m)^cwd: `([^`]+)`$")
)

// CommandApprovalDedupPrefix is the dedup-key prefix cmd/approve-run puts on
// every command-approval card it posts (`command-approval:<key>`). It is what
// proves a cited card is an approve-run card.
//
// ⚠️ The answer to such a card is consumed by the approve-run helper or its
// executor (the command it carries runs), never typed into a pane as prose, so
// the attention watcher must not carry it: the answer is not a message.
const CommandApprovalDedupPrefix = "command-approval:"

// CommandApprovalApproveLabel is the answer option label that releases a
// command-approval card's command. The helper posts it as the card's
// recommended option and only an answer starting with it runs anything.
const CommandApprovalApproveLabel = "run it"

// CommandApprovalHelperCarrier is the delivery-attempt carrier the in-wait
// approve-run helper records when it consumes an approved card.
const CommandApprovalHelperCarrier = "approve-run:client"

// CommandApprovalExecutorCarrier is the delivery-attempt carrier the resident
// approve-run executor records its lifecycle outcomes under.
const CommandApprovalExecutorCarrier = "approve-run:executor"

// CommandApprovalWatcherCarrier is the delivery-attempt carrier the attention
// watcher records a declined / hidden / skipped command-approval answer under
// before settling the card: nothing runs, so the answer needs no delivery.
const CommandApprovalWatcherCarrier = "approve-run:watcher"

// IsCommandApprovalCard reports whether the item is an approve-run card whose
// answer the approve-run helper or its resident executor consumes. Both the
// dedup-key prefix and the approve interrupt class must match, the same
// predicate the executor's isApproveRunCard applies.
func IsCommandApprovalCard(item Item) bool {
	return strings.HasPrefix(string(item.DedupKey), CommandApprovalDedupPrefix) &&
		item.InterruptClass == ApproveInterruptClass
}

// commandApprovalAnswerApproved reports whether the card's answer is the
// approve label, read the way the helper's verdict reads it: the answer text
// starts with CommandApprovalApproveLabel. Any other answer — declined, hidden
// or skipped — can never release a command.
func commandApprovalAnswerApproved(item Item) bool {
	if item.Answer == nil {
		return false
	}
	text := strings.TrimSpace(item.Answer.Value)
	if len(item.Answer.Values) > 0 {
		text = strings.TrimSpace(strings.Join(item.Answer.Values, ", "))
	}
	return strings.HasPrefix(strings.ToLower(text), CommandApprovalApproveLabel)
}

// ParseApprovePayload returns the command and cwd an approve card's payload
// carries, and whether it carries a command at all.
//
// ⚠️ This is the ONE parser for the approve payload. The helper that renders the
// card and the store that tiers it both call it, so the command the store rates
// and the command the helper executes cannot drift. They used to be two copies:
// `parsePayload` in `cmd/approve-run` carried its own patterns, and a second copy
// is exactly what would let a card be tiered on one command and run another —
// which is the mismatch `TestApprovePayloadCommandIsTheExecutedCommand` pins.
func ParseApprovePayload(payload Payload) (command string, cwd string, ok bool) {
	body := payload.String()
	match := approveFenceRe.FindStringSubmatch(body)
	if match == nil {
		return "", "", false
	}
	command = strings.TrimSpace(match[1])
	if command == "" {
		return "", "", false
	}
	if found := approveCwdRe.FindStringSubmatch(body); found != nil {
		cwd = strings.TrimSpace(found[1])
	}
	return command, cwd, true
}

// approveCommandIsOperatorOnly reports whether the command an approve card
// carries names an operator-only form, so the card is the operator's whatever
// the classifier rated it.
//
// ⚠️ The rule is the store's ONE operator-word set — `operatorOnlyWords` in
// operator-tier.go — applied to the fenced COMMAND, never to the card's prose.
// The reason text sits above the fence and a producer writes it freely, so
// reading it would let an alarming reason steal the tier from a routine command
// and a benign one soften an operator-only command. The command is the string
// the helper executes, so it is the string that decides.
//
// ⚠️ This is a superset check on the classifier, not a replacement: it can only
// move a card TOWARD the operator. A command with no operator word still needs
// the classifier's manager/allowlist verdict (`approveCommandManagerVerdict`) to
// reach a manager.
//
// A payload carrying no command returns false; `approveCommandManagerVerdict` then
// returns false too and the card stays with the operator, so the fail-open
// direction is unchanged.
func approveCommandIsOperatorOnly(payload Payload) bool {
	command, _, ok := ParseApprovePayload(payload)
	if !ok {
		return false
	}
	return operatorOnlyWords.MatchString(command)
}
