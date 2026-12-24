// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"fmt"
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

// ManagerAnswerView is the answered rows, keyed by the 8-char session prefix
// AND by the full producer id. A nil view means the store read FAILED.
type ManagerAnswerView struct {
	ByProducer map[string]ManagerParkAnswer
	// AliasProducer maps each 8-char session-alias key in ByProducer to the
	// producer id its `park:` row carried, so a per-manager filter can keep an
	// alias only for the manager whose producer wrote it — a prefix match would
	// admit another manager's alias when two producer ids share an 8-char prefix.
	AliasProducer map[string]string
}

// managerTrackedEntry is one tracked session reduced to the facts a re-post
// needs: the full id that becomes the producer, the label the card shows, and
// what the park is waiting on.
type managerTrackedEntry struct {
	FullID string
	Label  string
	// Prompt is what an ack-class park is waiting on (ManagerGateState.Prompt).
	Prompt string
	// AskTool is `AskUserQuestion` when the park is a question the board can
	// answer, empty otherwise (ManagerGateState.AskTool).
	AskTool string
	// Options are that question's option labels (ManagerGateState.Options).
	Options AnswerOptions
	// Cardinality is that question's pick count (ManagerGateState.Cardinality).
	Cardinality AnswerCardinality
	// QuestionID is that question's stable id (ManagerGateState.QuestionID).
	QuestionID string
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
	// Options are the pending question's option labels. Non-empty only for a
	// park whose pending tool is `AskUserQuestion`; an ack card carries none.
	Options AnswerOptions
	// AskTool is `AskUserQuestion` when the card is answerable from the board.
	// The menu arm requires it to prove a menu is actually open in the pane.
	AskTool string
	// Cardinality is the pending question's pick count. It must travel with the
	// options: a multi-select menu answered with one digit never submits.
	Cardinality AnswerCardinality
	// QuestionID is the question's stable id, the same value the hook card
	// carries, so the store can close the twin card when one of the two is
	// answered.
	QuestionID string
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
	mechanism := managerRepostMechanism(reason, candidate.entry.AskTool)
	request := ManagerRepostRequest{
		ProducerID:      candidate.entry.FullID,
		DedupKey:        DedupKey("park:" + candidate.session),
		Payload:         managerRepostPayload(candidate, mechanism),
		AnswerMechanism: mechanism,
	}
	if mechanism == MessageAnswerMechanism {
		request.Options = candidate.entry.Options
		request.AskTool = candidate.entry.AskTool
		request.Cardinality = candidate.entry.Cardinality
		request.QuestionID = candidate.entry.QuestionID
	}
	return request
}

// managerRepostPayload renders the card's operator-facing text.
//
// ⚠️ A permission-class park posts an `ack` card with NO input field and no
// options, because a free-text field on a native permission modal is a lie: the
// modal is answered by a keystroke in its own pane, so the text says where the
// gate actually lives.
//
// ⚠️ A QUESTION park is the exception and posts a `message` card carrying the
// question's own option labels, so the operator can answer it from the board.
// The menu arm already types a board answer into an open AskUserQuestion menu
// (`pkg/menu-answer.go`); what was missing was a card whose payload carries the
// options it needs to be picked up at all.
func managerRepostPayload(candidate managerRepostCandidate, mechanism AnswerMechanism) Payload {
	label := candidate.entry.Label
	if label == "" {
		label = candidate.session
	}
	if mechanism == AckAnswerMechanism {
		text := label + ": this session is parked on a prompt in its own pane. " +
			"Answer it in the pane (the card's jump link opens it) — a board answer " +
			"cannot release a prompt raised in another session. This card closes " +
			"on its own once the prompt is answered."
		if candidate.entry.Prompt != "" {
			text += "\n\n" + candidate.entry.Prompt
		}
		return Payload(text)
	}
	if candidate.entry.AskTool == AskUserQuestionTool {
		text := label + ": this session is parked on a question. Answer it here and " +
			"the answer is typed into its pane — the card closes once the menu closes."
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

// managerRepostMechanism is the card shape a park gets.
//
// `registry:waiting` and `busy+parked-modal` are permission-class: the worker is
// parked on a native modal, so the card is an `ack` with no answer control.
// Every other reason is a question whose free-text field IS the answer path.
//
// ⚠️ The pending TOOL overrides the reason for one case, and it has to: a park
// waiting on an AskUserQuestion is a question whatever reason produced it, and
// `registry:waiting` covers question parks as well as permission ones. Keying on
// the reason alone would leave every `registry:waiting` question unanswerable.
func managerRepostMechanism(reason string, askTool string) AnswerMechanism {
	if askTool == AskUserQuestionTool {
		return MessageAnswerMechanism
	}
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
	// MultiSelect is the ask's own cardinality declaration. It is load-bearing:
	// a multi-select menu is answered by toggling boxes and then submitting, so
	// a card that drops it renders single-pick controls and the arm sends ONE
	// digit into a menu where that digit only toggles a box and never submits —
	// the operator's answer is lost. Carried through to `answer_cardinality`.
	MultiSelect bool `json:"multiSelect"`
	Options     []struct {
		Label string `json:"label"`
	} `json:"options"`
}

// managerPendingContent renders a pending tool call as what the operator needs
// to decide without opening the pane — and, for a single question, the option
// labels the card must carry to be answerable from the board.
//
// An AskUserQuestion names each question and every option label verbatim. Any
// other call — a permission-class park — names the tool and its command (or the
// file it targets). An input that does not decode still names the tool: the
// card then says what is pending even when it cannot say more.
func managerPendingContent(pending PendingToolInput) managerParkContent {
	if pending.Name == "" {
		return managerParkContent{}
	}
	if pending.Name == AskUserQuestionTool {
		if content := managerAskContent(pending.Input); content.Prompt != "" {
			content.Prompt = managerBoundPrompt(content.Prompt)
			return content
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
	return managerParkContent{Prompt: managerBoundPrompt(text)}
}

// managerAskContent renders an AskUserQuestion input, or an empty content when
// it carries no question.
//
// ⚠️ Options are offered only for a SINGLE-question ask. A multi-question ask
// renders as tabs on the board, and flattening its labels into one option list
// would submit the first question's pick as if it answered all of them — so a
// multi-question park keeps the ack shape and the pane jump. Widening that is a
// separate change, not a silent flattening here.
//
// ⚠️ The numbered labels are emitted into the prompt ONLY when no controls
// carry them. On a single-question ask the board renders the options as radio
// or checkbox controls, and Options below is built from those same label
// strings — so writing `1. … 2. …` under the question shows the operator one
// choice twice, once clickable and once inert. On a multi-question ask there
// are no controls, so the labels are the only rendering of the choices and
// must stay.
func managerAskContent(input json.RawMessage) managerParkContent {
	var ask struct {
		Questions []managerPendingQuestion `json:"questions"`
	}
	if err := json.Unmarshal(input, &ask); err != nil {
		return managerParkContent{}
	}
	// withControls decides which surface carries the labels: the prompt text or
	// the board's answer controls. It is read before the loop because the prompt
	// is built there, and reused below to set those controls.
	withControls := len(ask.Questions) == 1
	parts := make([]string, 0, len(ask.Questions))
	options := make(AnswerOptions, 0, len(ask.Questions))
	for _, question := range ask.Questions {
		if question.Question == "" {
			continue
		}
		var b strings.Builder
		b.WriteString("Question: ")
		b.WriteString(question.Question)
		for i, option := range question.Options {
			if option.Label != "" {
				options = append(options, AnswerOption{Label: option.Label})
			}
			if !withControls {
				fmt.Fprintf(&b, "\n%d. %s", i+1, option.Label)
			}
		}
		parts = append(parts, b.String())
	}
	if len(parts) == 0 {
		return managerParkContent{}
	}
	content := managerParkContent{Prompt: strings.Join(parts, "\n\n")}
	// withControls is reused rather than re-tested: the prompt's label emission
	// above and this control surface must agree, or the card either repeats the
	// labels or loses them.
	if withControls && len(options) > 0 {
		content.AskTool = AskUserQuestionTool
		content.Options = options
		content.QuestionText = ask.Questions[0].Question
		// ⚠️ The cardinality travels with the options. Without it the board
		// renders a pick-one list and the arm sends a single digit into a
		// multi-select menu, where that digit only toggles a box and never
		// submits — the answer is lost, which is the exact failure this row
		// exists to remove.
		if ask.Questions[0].MultiSelect {
			content.Cardinality = MultipleAnswerCardinality
		}
	}
	return content
}

// managerBoundPrompt truncates text to managerPendingPromptMax runes.
func managerBoundPrompt(text string) string {
	runes := []rune(text)
	if len(runes) <= managerPendingPromptMax {
		return text
	}
	return string(runes[:managerPendingPromptMax]) + "…"
}
