// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// BoardItem is one entry of the board read (GET /api/1.0/attention/board): the
// stored item, flat on the wire exactly as the arm read returns it, plus the
// render data the board derives for it at read time.
//
// The item is embedded so its fields stay top-level — a consumer that reads the
// board as a list of items keeps working — and the derived data sits under one
// `board` key, so a stored field and a render-time derivation can never be
// confused for one another.
type BoardItem struct {
	Item `tstype:",extends"`
	// Board is what the board renders for this item beyond its stored fields.
	Board BoardView `json:"board"`
}

// BoardView is the per-card render data the server-rendered board computed per
// row, carried in the board JSON so the React board renders the same card. Every
// value is derived at read time from the item, its resolved provenance and its
// delivery report; none of it is stored.
type BoardView struct {
	// JumpURL is the board-relative path (`/jump/{itemID}`) that hands the card
	// back to its session. Empty when no pane resolved.
	JumpURL string `json:"jump_url"`
	// JumpCommand is the copyable `/supervisor:jump <pane>` handover for a
	// non-`message` item. Empty when no pane resolved, and for a `message` item.
	JumpCommand string `json:"jump_command"`
	// NoJump explains why the card carries no jump target. Empty whenever
	// JumpURL or JumpCommand is set.
	NoJump string `json:"no_jump"`
	// Uncovered reports that no live manager can relay this card.
	Uncovered bool `json:"uncovered"`
	// Provenance is the navigation line and the info panel's machine identity.
	Provenance BoardProvenance `json:"provenance"`
	// Timeline is the info panel's stage lines, in stage order.
	Timeline []string `json:"timeline"`
	// DeliveryStatus is the derived delivery status of the card's answer.
	// Empty when the delivery read failed.
	DeliveryStatus string `json:"delivery_status"`
	// DeliveryOutcome is the info panel's delivery-outcome line. Empty when the
	// panel renders none (read failed, or a deliberate hold).
	DeliveryOutcome string `json:"delivery_outcome"`
	// Undeliverable reports that the card's answer failed to reach, or was never
	// attempted toward, the asking session.
	Undeliverable bool `json:"undeliverable"`
	// DeliveryReason is why the last delivery attempt ended as it did, in the
	// arm's own words. Empty when the arm wrote none.
	DeliveryReason string `json:"delivery_reason"`
	// FailedReason is why a reopened card's answer failed to reach its session.
	// Empty unless the card was reopened, so the renderer shows nothing.
	FailedReason string `json:"failed_reason"`
	// PendingDeliveryStatus is the durable pending-delivery state of this card's
	// answer: waiting, delivered, cancelled or expired_before_delivery. Empty
	// when no pending-delivery record exists.
	PendingDeliveryStatus string `json:"pending_delivery_status,omitempty"`
	// PendingDeliveryReason is the board presentation text for the waiting
	// reason, e.g. "Waiting for session to become idle".
	PendingDeliveryReason string `json:"pending_delivery_reason,omitempty"`
	// PendingDeliveryReasonCode is the machine reason code behind
	// PendingDeliveryReason.
	PendingDeliveryReasonCode string `json:"pending_delivery_reason_code,omitempty"`
	// SpeakEnabled reports whether a tts server is configured.
	SpeakEnabled bool `json:"speak_enabled"`
	// VaultStale reports that the vault picture this row was derived from could
	// not be refreshed, so any goal/topic link on it may be older than the vault.
	//
	// ⚠️ It is per-row rather than a top-level field on purpose: the board JSON
	// has no envelope of its own, and a consumer that renders one card should not
	// have to read a sibling field to know its links are degraded.
	VaultStale bool `json:"vault_stale"`
	// Risk is the derived risk class (RiskOf): the declared level, raised and
	// never lowered by the production-touching marker and the payload's
	// consequence class, so a producer that under-declares still cannot make a
	// destructive card read as routine.
	Risk Risk `json:"risk"`
	// BlastRadius is the consequence class's blast-radius statement
	// (BlastRadiusOf). Empty for a routine card.
	BlastRadius string `json:"blast_radius"`
	// CanRelease reports that this card's answer can be delivered by the board:
	// it is an open `permission` card whose hook invocation is live. When it is
	// false the card offers no Allow/Deny control at all, because a decision
	// taken there could not reach the prompt in the pane.
	CanRelease bool `json:"can_release"`
	// GateHoldReason is the plain text shown instead of answer controls while a
	// permission card is held waiting for its own park to register. Empty when
	// the card is not held.
	GateHoldReason string `json:"gate_hold_reason,omitempty"`
	// InvocationID is the live hook invocation holding this card, and it is what
	// the board sends back with a decision so a delayed click releases the prompt
	// it was made on and never its replacement. Empty when no claim is live.
	InvocationID string `json:"invocation_id"`
	// QuestionChannel is the record's `question.channel` for a card served from
	// the session record: the channel that can release the question right now.
	// The board renders only the controls that channel can execute. Empty for a
	// card that is not record-derived.
	QuestionChannel string `json:"question_channel,omitempty"`
	// QuestionKind is the record's `question.kind` for a record-derived card:
	// `permission`, `choice` or `closer`.
	QuestionKind string `json:"question_kind,omitempty"`
	// Activity is the record's projected activity for a record-derived card:
	// the stored activity inside the freshness window, or `unknown` when the
	// record is stale.
	Activity string `json:"activity,omitempty"`
	// QuestionBacked reports whether an attention-store item backs a
	// record-derived card. A card with no store item cannot be answered or
	// closed through the store routes, so it offers no answer control.
	QuestionBacked bool `json:"question_backed"`
}

// BoardProvenance is the subset of a resolved Provenance the board renders.
// Every value is empty when it did not resolve; an unresolvable value is absent
// rather than a stand-in.
type BoardProvenance struct {
	// TaskName and TaskHref are the vault task link leading the navigation line.
	TaskName string `json:"task_name"`
	TaskHref string `json:"task_href"`
	// GoalName and GoalHref link the goal the task names first.
	GoalName string `json:"goal_name"`
	GoalHref string `json:"goal_href"`
	// TopicName and TopicHref link the topic page that lists that goal.
	TopicName string `json:"topic_name"`
	TopicHref string `json:"topic_href"`
	// SubjectName and SubjectHref are the card's About line — what the card is
	// ABOUT, which for a manager's blocker card is a row it does not own. Empty
	// when the item declares no subject or the named page no longer exists.
	SubjectName string `json:"subject_name"`
	SubjectHref string `json:"subject_href"`
	// SessionName is the session's registry name, empty when it repeats the
	// task name the task link already carries.
	SessionName string `json:"session_name"`
	// Host, Cwd and Tool are the info panel's machine identity.
	Host string `json:"host"`
	Cwd  string `json:"cwd"`
	Tool string `json:"tool"`
	// Pane is the pane the info panel names: the validated pane, or the recorded
	// one when the pane listing was unreadable (then PaneUnvalidated is set).
	Pane            string `json:"pane"`
	PaneUnvalidated bool   `json:"pane_unvalidated"`
	// Unroutable reports a recorded pane that does not resolve to this session.
	Unroutable bool `json:"unroutable"`
}
