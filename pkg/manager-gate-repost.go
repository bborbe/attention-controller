// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"strings"

	libtime "github.com/bborbe/time"
)

// ManagerOpenView is the store's OPEN items, projected to the fields the
// re-post and retract decisions read. A nil view means the store read FAILED.
type ManagerOpenView struct {
	// Producers holds every open item's producer_id (the full session id).
	Producers map[string]struct{}
	// DedupKeys holds every open item's dedup key.
	DedupKeys map[string]struct{}
	// ParkItems maps each open `park:<sid8>` dedup key to its ItemID, so a card
	// whose session has stopped being parked can be closed by the retract leg.
	ParkItems map[string]ItemID
}

// ManagerParkAnswer is one answered `park:<sid8>` history row.
type ManagerParkAnswer struct {
	ItemID ItemID
	// CreatedAt is when the card was ASKED. Never compare it to a park clock.
	CreatedAt libtime.DateTime
	// AnsweredAt is when the operator answered — the only timestamp the
	// suppression may compare against `park_since`.
	AnsweredAt libtime.DateTime
	Answer     string
}

// ManagerAnswerView is the answered park rows, keyed by the 8-char session
// prefix AND by the full producer id. A nil view means the store read FAILED.
type ManagerAnswerView struct {
	ByProducer map[string]ManagerParkAnswer
}

// managerTrackedEntry is one tracked session reduced to the two facts a re-post
// needs: the full id that becomes the producer, and the label the card shows.
type managerTrackedEntry struct {
	FullID string
	Label  string
	// Prompt is what an ack-class park is waiting on (ManagerGateState.Prompt).
	Prompt string
}

// managerRepostInput is one pass's re-post decision input.
type managerRepostInput struct {
	// Parked is the 8-char prefixes of the sessions parked THIS pass.
	Parked []string
	// Entries is the tracked set keyed by the 8-char prefix.
	Entries map[string]managerTrackedEntry
	// Open is the store's open items; nil means the read FAILED.
	Open *ManagerOpenView
	// Answered is the answered park rows; nil means the read FAILED.
	Answered *ManagerAnswerView
	// ParkSince is when each park in progress started, keyed by prefix.
	ParkSince map[string]libtime.DateTime
	// Reasons is the gate reason observed this pass, keyed by prefix.
	Reasons map[string]string
}

// ManagerRepostRequest is one card to re-post for a parked worker whose card the
// store lost.
type ManagerRepostRequest struct {
	ProducerID      string
	DedupKey        DedupKey
	Payload         Payload
	AnswerMechanism AnswerMechanism
	Options         AnswerOptions // always empty for an ack card
}

// ManagerRetractRequest is one open `park:<sid8>` card to close because its
// session is tracked by this manager but is no longer parked. ItemID is the
// store handle the wake job closes by.
type ManagerRetractRequest struct {
	ItemID   ItemID
	DedupKey DedupKey
}

// managerRepostCandidate is one parked session that survived the open-card test.
type managerRepostCandidate struct {
	session string
	entry   managerTrackedEntry
}

// managerRepostPlan returns the cards to re-post. An empty slice with a non-nil
// reason to re-post nothing is the normal suppressed case; a failed store read
// returns an empty slice and never fires.
//
// ⚠️ A failed read is NOT "the store holds nothing". `Open == nil` and
// `Answered == nil` both suppress the re-post rather than firing it for every
// parked worker — an empty result is a positive claim the re-post acts on.
func managerRepostPlan(in managerRepostInput) []ManagerRepostRequest {
	// ⚠️ The store is not read at all when nothing is parked: an idle arm must
	// not depend on the store being up.
	if len(in.Parked) == 0 || in.Open == nil {
		return nil
	}
	candidates := managerRepostCandidates(in)
	if len(candidates) == 0 || in.Answered == nil {
		return nil
	}
	requests := make([]ManagerRepostRequest, 0, len(candidates))
	for _, candidate := range candidates {
		if managerAnswerSuppresses(
			in.Answered,
			candidate.session,
			candidate.entry.FullID,
			in.ParkSince,
		) {
			continue
		}
		requests = append(requests, managerRepostRequest(candidate, in.Reasons))
	}
	return requests
}

// managerRepostCandidates keeps the parked sessions with no open card of their
// own: no `park:<sid8>` dedup key and no item already produced by the worker.
func managerRepostCandidates(in managerRepostInput) []managerRepostCandidate {
	candidates := make([]managerRepostCandidate, 0, len(in.Parked))
	for _, session := range in.Parked {
		if _, open := in.Open.DedupKeys["park:"+session]; open {
			continue
		}
		entry, tracked := in.Entries[session]
		if !tracked || entry.FullID == "" {
			continue
		}
		if _, open := in.Open.Producers[entry.FullID]; open {
			continue
		}
		candidates = append(candidates, managerRepostCandidate{session: session, entry: entry})
	}
	return candidates
}

// managerAnswerSuppresses reports whether an answered row silences this
// candidate. A row that is not there suppresses nothing.
func managerAnswerSuppresses(
	answered *ManagerAnswerView,
	session string,
	fullID string,
	parkSince map[string]libtime.DateTime,
) bool {
	if answered == nil {
		return false
	}
	var since *libtime.DateTime
	if value, ok := parkSince[session]; ok {
		since = &value
	}
	// ⚠️ BOTH keys, and the producer one is the load-bearing half: an answer to
	// the session's QUESTION card carries a hashed dedup key, so a view keyed on
	// `park:` alone cannot see it and re-posts the park as if unanswered.
	for _, key := range []string{session, fullID} {
		if key == "" {
			continue
		}
		row, found := answered.ByProducer[key]
		if found && managerAnswerCoversCurrentPark(row, since) {
			return true
		}
	}
	return false
}

// managerRepostRequest renders one card. The card's SHAPE follows the park.
func managerRepostRequest(
	candidate managerRepostCandidate,
	reasons map[string]string,
) ManagerRepostRequest {
	reason := reasons[candidate.session]
	return ManagerRepostRequest{
		ProducerID:      candidate.entry.FullID,
		DedupKey:        DedupKey("park:" + candidate.session),
		Payload:         managerRepostPayload(candidate, reason),
		AnswerMechanism: managerRepostMechanism(reason),
	}
}

// managerRepostPayload renders the card's operator-facing text.
//
// ⚠️ A permission-class park posts an `ack` card with NO input field and no
// options, because a free-text field on a native permission modal is a lie: the
// modal is answered by a keystroke in its own pane, so the text says where the
// gate actually lives.
func managerRepostPayload(candidate managerRepostCandidate, reason string) Payload {
	label := candidate.entry.Label
	if label == "" {
		label = candidate.session
	}
	if managerRepostMechanism(reason) == AckAnswerMechanism {
		text := label + ": this session is parked on a prompt in its own pane. " +
			"Answer it in the pane (the card's jump link opens it) — a board answer " +
			"cannot release a prompt raised in another session. This card closes " +
			"on its own once the prompt is answered."
		if candidate.entry.Prompt != "" {
			text += "\n\n" + candidate.entry.Prompt
		}
		return Payload(text)
	}
	return Payload(label + ": this session is parked on the operator and the attention " +
		"store holds no open item for it. Re-registered by the tracked-set watcher — " +
		"answer it and the session can continue.")
}

// managerAnswerCoversCurrentPark reports whether row's answer is about the park
// IN PROGRESS rather than an earlier one.
//
// ⚠️ This is the predicate that keeps the answered read from silencing a FAULT.
// `park:<sid8>` rows have exactly one producer — the re-post — so an answered
// row is the newest row for its key forever, and a naive read would suppress a
// LATER lost park on the same session. An answered row PREDATING `park_since`
// therefore belongs to a previous park and must not suppress a later one.
//
// ⚠️ A `since` the caller does not have means DO NOT SUPPRESS: an answer that
// cannot be dated against the park is not evidence the park is answered, and the
// safe side is the noisy one — re-post.
func managerAnswerCoversCurrentPark(row ManagerParkAnswer, since *libtime.DateTime) bool {
	if since == nil {
		return false
	}
	// ⚠️ AnsweredAt, never CreatedAt: the ask predates the park clock in the
	// normal first-park case, so a CreatedAt comparison suppresses nothing.
	return row.AnsweredAt.Time().After(since.Time())
}

// managerRepostMechanism is the card shape a park reason gets.
//
// `registry:waiting` and `busy+parked-modal` are permission-class: the worker is
// parked on a native modal, so the card is an `ack` with no answer control.
// Every other reason is a question whose free-text field IS the answer path.
func managerRepostMechanism(reason string) AnswerMechanism {
	if reason == "registry:waiting" || reason == "busy+parked-modal" {
		return AckAnswerMechanism
	}
	return MessageAnswerMechanism
}

// managerPendingPromptMax bounds the prompt text a park card carries, in runes.
// A question card is a few hundred runes; the bound only stops a pathological
// input (a Bash heredoc, a Write body) from becoming the card.
const managerPendingPromptMax = 2000

// managerPendingQuestion is the part of an AskUserQuestion input the card names.
type managerPendingQuestion struct {
	Question string `json:"question"`
	Options  []struct {
		Label string `json:"label"`
	} `json:"options"`
}

// managerPendingPrompt renders a pending tool call as the text the operator
// needs to decide without opening the pane.
//
// An AskUserQuestion names each question and every option label verbatim. Any
// other call — a permission-class park — names the tool and its command (or the
// file it targets). An input that does not decode still names the tool: the
// card then says what is pending even when it cannot say more.
func managerPendingPrompt(pending PendingToolInput) string {
	if pending.Name == "" {
		return ""
	}
	if pending.Name == "AskUserQuestion" {
		if text := managerAskPrompt(pending.Input); text != "" {
			return managerBoundPrompt(text)
		}
	}
	var fields struct {
		Command     string `json:"command"`
		FilePath    string `json:"file_path"`
		Description string `json:"description"`
	}
	text := "Pending: " + pending.Name
	if err := json.Unmarshal(pending.Input, &fields); err == nil {
		switch {
		case fields.Command != "":
			text += "\n" + fields.Command
		case fields.FilePath != "":
			text += " " + fields.FilePath
		case fields.Description != "":
			text += " — " + fields.Description
		}
	}
	return managerBoundPrompt(text)
}

// managerAskPrompt renders an AskUserQuestion input, or "" when it carries no
// question.
//
// ⚠️ The QUESTION only — never its option lines. A `park:` card carries no answer
// control (the prompt lives in another session's pane), so rendering `1. … 2. …`
// under it produces a menu the operator cannot click: "it looks like a question
// that needs an answer, but I can't answer it in this form" (2026-12-12). The
// question text is the representation; the pane is the answer channel.
func managerAskPrompt(input json.RawMessage) string {
	var ask struct {
		Questions []managerPendingQuestion `json:"questions"`
	}
	if err := json.Unmarshal(input, &ask); err != nil {
		return ""
	}
	parts := make([]string, 0, len(ask.Questions))
	for _, question := range ask.Questions {
		if question.Question == "" {
			continue
		}
		parts = append(parts, "Question: "+question.Question)
	}
	return strings.Join(parts, "\n\n")
}

// managerBoundPrompt truncates text to managerPendingPromptMax runes.
func managerBoundPrompt(text string) string {
	runes := []rune(text)
	if len(runes) <= managerPendingPromptMax {
		return text
	}
	return string(runes[:managerPendingPromptMax]) + "…"
}
