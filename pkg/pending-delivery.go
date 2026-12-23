// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the PENDING-DELIVERY record: the durable inbox entry that
// keeps an accepted answer pending per producer session until it is delivered,
// explicitly expires, or the operator closes the card.

import (
	"context"
	"strings"

	"github.com/bborbe/collection"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// PendingDeliveryStatus is the durable state of one pending-delivery record.
type PendingDeliveryStatus string

const (
	// PendingWaiting is an accepted answer waiting for delivery.
	PendingWaiting PendingDeliveryStatus = "waiting"
	// PendingDelivered is an answer whose delivery was observed.
	PendingDelivered PendingDeliveryStatus = "delivered"
	// PendingCancelled is a pending entry the operator closed the card on.
	PendingCancelled PendingDeliveryStatus = "cancelled"
	// PendingExpiredBeforeDelivery is a time-sensitive answer whose validity
	// deadline passed before delivery. ⚠️ Distinct from the attempt-record
	// outcome `expired` (an arm found the park already gone).
	PendingExpiredBeforeDelivery PendingDeliveryStatus = "expired_before_delivery"
)

// PendingDeliveryStatuses is a collection of PendingDeliveryStatus.
type PendingDeliveryStatuses []PendingDeliveryStatus

// AvailablePendingDeliveryStatuses holds every legal pending-delivery status.
var AvailablePendingDeliveryStatuses = PendingDeliveryStatuses{
	PendingWaiting,
	PendingDelivered,
	PendingCancelled,
	PendingExpiredBeforeDelivery,
}

// String returns the status as a string.
func (s PendingDeliveryStatus) String() string {
	return string(s)
}

// Validate returns an error when the status is not one of the legal values.
func (s PendingDeliveryStatus) Validate(ctx context.Context) error {
	if !AvailablePendingDeliveryStatuses.Contains(s) {
		return errors.Wrapf(ctx, validation.Error, "unknown pending-delivery status '%s'", s)
	}
	return nil
}

// Contains reports whether the collection holds the given status.
func (s PendingDeliveryStatuses) Contains(status PendingDeliveryStatus) bool {
	return collection.Contains(s, status)
}

// PendingReasonCode names why a pending-delivery entry is waiting (or stopped).
type PendingReasonCode string

const (
	// PendingReasonDelivering is a delivery attempt in progress.
	PendingReasonDelivering PendingReasonCode = "delivering"
	// PendingReasonSessionBusy is an interactive session mid-turn.
	PendingReasonSessionBusy PendingReasonCode = "session_busy"
	// PendingReasonComposerBusy is a composer holding a draft.
	PendingReasonComposerBusy PendingReasonCode = "composer_busy"
	// PendingReasonDetached is a dtach session detached with its process alive.
	PendingReasonDetached PendingReasonCode = "detached"
	// PendingReasonSessionExited is a producer process that exited.
	PendingReasonSessionExited PendingReasonCode = "session_exited"
	// PendingReasonAccepted is a headless answer the wrapper accepted.
	PendingReasonAccepted PendingReasonCode = "accepted"
	// PendingReasonHeadlessBusy is a headless session mid-turn.
	PendingReasonHeadlessBusy PendingReasonCode = "headless_busy"
	// PendingReasonSessionResuming is a resumable headless session being resumed.
	PendingReasonSessionResuming PendingReasonCode = "session_resuming"
	// PendingReasonOperatorHold is a deliberate operator hold.
	PendingReasonOperatorHold PendingReasonCode = "operator_hold"
	// PendingReasonHoldUnverifiable is an unreadable hold state — fail closed.
	PendingReasonHoldUnverifiable PendingReasonCode = "hold_unverifiable"
	// PendingReasonTTYAmbiguous is an ambiguous or reused TTY — send nothing.
	PendingReasonTTYAmbiguous PendingReasonCode = "tty_ambiguous"
	// PendingReasonWrapperUnavailable is an unreachable wrapper.
	PendingReasonWrapperUnavailable PendingReasonCode = "wrapper_unavailable"
	// PendingReasonSubmissionUncertain is a typed answer that may have submitted.
	PendingReasonSubmissionUncertain PendingReasonCode = "submission_uncertain"
	// PendingReasonAnswerExpired is a time-sensitive answer past its validity deadline.
	PendingReasonAnswerExpired PendingReasonCode = "answer_expired"
)

// PendingReasonCodes is a collection of PendingReasonCode.
type PendingReasonCodes []PendingReasonCode

// AvailablePendingReasonCodes holds every legal pending reason code.
var AvailablePendingReasonCodes = PendingReasonCodes{
	PendingReasonDelivering,
	PendingReasonSessionBusy,
	PendingReasonComposerBusy,
	PendingReasonDetached,
	PendingReasonSessionExited,
	PendingReasonAccepted,
	PendingReasonHeadlessBusy,
	PendingReasonSessionResuming,
	PendingReasonOperatorHold,
	PendingReasonHoldUnverifiable,
	PendingReasonTTYAmbiguous,
	PendingReasonWrapperUnavailable,
	PendingReasonSubmissionUncertain,
	PendingReasonAnswerExpired,
}

// String returns the reason code as a string.
func (c PendingReasonCode) String() string {
	return string(c)
}

// Validate returns an error when the reason code is not one of the legal values.
// An empty code validates: it is absent rather than unknown.
func (c PendingReasonCode) Validate(ctx context.Context) error {
	if c == "" {
		return nil
	}
	if !AvailablePendingReasonCodes.Contains(c) {
		return errors.Wrapf(ctx, validation.Error, "unknown pending reason code '%s'", c)
	}
	return nil
}

// Contains reports whether the collection holds the given reason code.
func (c PendingReasonCodes) Contains(code PendingReasonCode) bool {
	return collection.Contains(c, code)
}

// BoardText is the board presentation string for the reason code.
func (c PendingReasonCode) BoardText() string {
	switch c {
	case PendingReasonDelivering:
		return "Delivering"
	case PendingReasonSessionBusy:
		return "Waiting for session to become idle"
	case PendingReasonComposerBusy:
		return "Waiting for composer"
	case PendingReasonDetached:
		return "Waiting for terminal attachment"
	case PendingReasonSessionExited:
		return "Waiting for session to resume"
	case PendingReasonAccepted:
		return "Accepted, awaiting consumption"
	case PendingReasonHeadlessBusy:
		return "Waiting for current turn"
	case PendingReasonSessionResuming:
		return "Resuming session"
	case PendingReasonOperatorHold:
		return "Operator hold"
	case PendingReasonHoldUnverifiable:
		return "Cannot verify operator hold"
	case PendingReasonTTYAmbiguous:
		return "Cannot verify session ownership"
	case PendingReasonWrapperUnavailable:
		return "Wrapper unavailable"
	case PendingReasonSubmissionUncertain:
		return "Delivery confirmation pending"
	case PendingReasonAnswerExpired:
		return "Expired before delivery"
	default:
		return ""
	}
}

// PendingDelivery is the durable pending-delivery record of one accepted answer.
type PendingDelivery struct {
	// ItemID is the item whose answer is pending. The record's key.
	ItemID ItemID `json:"item_id"`
	// TargetSession is the producer session the answer routes back to.
	TargetSession string `json:"target_session"`
	// Status is the pending-delivery state.
	Status PendingDeliveryStatus `json:"status"`
	// ReasonCode names why the answer is waiting or stopped.
	ReasonCode PendingReasonCode `json:"reason_code,omitempty"`
	// Reason is the arm's own words for the last blocker, if any.
	Reason string `json:"reason,omitempty"`
	// NextAttemptAt is the earliest instant the next delivery attempt may run.
	NextAttemptAt *libtime.DateTime `json:"next_attempt_at,omitempty"`
	// ExpiresAt is the delivery deadline. Null for an ordinary message (no
	// deadline); the item's own expires_at for a time-sensitive answer.
	ExpiresAt *libtime.DateTime `json:"expires_at,omitempty"`
	// AnsweredAt is the answer generation this entry belongs to.
	AnsweredAt *libtime.DateTime `json:"answered_at,omitempty"`
	// AnswerID is the immutable identity of the answer generation this entry
	// belongs to, copied from the item when the entry is written. It is carried
	// unchanged across retries and waiting updates so a consumption receipt can
	// name exactly one decision.
	AnswerID AnswerID `json:"answer_id,omitempty"`
	// WaitingCount is how many consecutive waiting verdicts this entry has
	// recorded. It is the exponent of the delivery backoff: a waiting verdict
	// does not spend the failure-attempt counter, so the backoff must not read
	// that frozen counter or it would never escalate past its base.
	WaitingCount int `json:"waiting_count,omitempty"`
	// UpdatedAt is when the record last changed.
	UpdatedAt *libtime.DateTime `json:"updated_at,omitempty"`
}

// Validate returns an error when the record is malformed.
func (p PendingDelivery) Validate(ctx context.Context) error {
	return validation.All{
		validation.Name("ItemID", validation.NotEmptyString(p.ItemID)),
		validation.Name("TargetSession", SessionID(p.TargetSession)),
		validation.Name("Status", p.Status),
		validation.Name("ReasonCode", p.ReasonCode),
	}.Validate(ctx)
}

// PendingDeliveries is a list of PendingDelivery records.
type PendingDeliveries []PendingDelivery

// TimeSensitiveAnswer reports whether the item's answer carries a strict
// validity deadline: a `permission` gate or an `approve`/`decision` approval.
// Every other item is an ordinary message.
func TimeSensitiveAnswer(item Item) bool {
	if item.AnswerMechanism == PermissionAnswerMechanism {
		return true
	}
	return item.InterruptClass == ApproveInterruptClass ||
		item.InterruptClass == InterruptClass("decision")
}

// PendingDeliveryExpiryFor returns the pending-delivery deadline for an answer
// on item: the item's own expires_at for a time-sensitive answer, nil (no
// deadline) for an ordinary message.
func PendingDeliveryExpiryFor(item Item) *libtime.DateTime {
	if !TimeSensitiveAnswer(item) {
		return nil
	}
	return item.ExpiresAt
}

// PendingReasonForReport maps a delivery report to the pending-delivery reason
// code that describes the blocker it names.
func PendingReasonForReport(report *DeliveryReport) PendingReasonCode {
	if report == nil {
		return PendingReasonDelivering
	}
	if report.Status == HeldStatus {
		return PendingReasonOperatorHold
	}
	return pendingReasonForText(report.Reason)
}

// pendingReasonForText maps a carrier's own reason words to the reason code.
//
// ⚠️ Order matters. A resumable pane-less session's reason names BOTH its exit
// and its resumability ("is pane-less and its process exited — resumable"), and
// the resumable class is the one the table names; the no-pane prefix is checked
// AFTER the exit classes so a pane-less exit is not mislabelled as a detached
// interactive pane.
func pendingReasonForText(text string) PendingReasonCode {
	reason := strings.ToLower(text)
	switch {
	case IsUnverifiableHoldReason(reason):
		return PendingReasonHoldUnverifiable
	case IsOperatorHoldReason(reason):
		return PendingReasonOperatorHold
	case IsAmbiguousTTYReason(reason):
		return PendingReasonTTYAmbiguous
	case strings.Contains(reason, "composer"):
		return PendingReasonComposerBusy
	case strings.Contains(reason, "wrapper unreachable"):
		return PendingReasonWrapperUnavailable
	case strings.Contains(reason, "resum"):
		return PendingReasonSessionResuming
	case strings.Contains(reason, "has no live process with a tty"),
		strings.Contains(reason, "ended its turn and its process exited"),
		strings.Contains(reason, "is pane-less and its process exited"):
		return PendingReasonSessionExited
	case strings.Contains(reason, noPaneReasonPrefix):
		return PendingReasonDetached
	case strings.Contains(reason, "headless"), strings.Contains(reason, "pane-less"):
		return PendingReasonHeadlessBusy
	default:
		return PendingReasonSessionBusy
	}
}

// PendingReasonForVerdict maps a delivery verdict and its reason to the
// pending-delivery reason code.
func PendingReasonForVerdict(verdict DeliveryVerdict, reason string) PendingReasonCode {
	switch verdict {
	case DeliveryOK:
		return PendingReasonDelivering
	case DeliveryNoPane, DeliveryRefuse, DeliveryRetry:
		// The reason is passed through as the carrier wrote it: prefixing it
		// with the no-pane marker would force every pane-less reason into the
		// detached class before its own words could be read.
		return pendingReasonForText(reason)
	default:
		return PendingReasonSessionBusy
	}
}

// IsOperatorHoldReason reports whether a delivery reason names a deliberate
// operator hold.
func IsOperatorHoldReason(reason string) bool {
	lower := strings.ToLower(reason)
	return strings.Contains(lower, "operator hold") ||
		strings.Contains(lower, "held for manager") ||
		strings.Contains(lower, "held for operator") ||
		strings.HasPrefix(strings.TrimSpace(lower), "held")
}

// IsWaitingReason reports whether a delivery reason names a recoverable
// blocker: the session exists (or may return) and the answer must stay pending
// without spending the failure-attempt budget.
func IsWaitingReason(reason string) bool {
	lower := strings.ToLower(reason)
	for _, blocker := range []string{
		"wrapper unreachable",
		noPaneReasonPrefix,
		"has no live process with a tty",
		"ended its turn and its process exited",
		"is pane-less and its process exited",
		"composer",
		"session busy",
		"headless busy",
		"operator hold",
		"held",
	} {
		if strings.Contains(lower, blocker) {
			return true
		}
	}
	return false
}

// IsAmbiguousTTYReason reports whether a delivery reason names an ambiguous or
// reused TTY — a condition that must send nothing.
func IsAmbiguousTTYReason(reason string) bool {
	lower := strings.ToLower(reason)
	return strings.Contains(lower, "ambiguous") ||
		strings.Contains(lower, "reused tty") ||
		strings.Contains(lower, "tty reused")
}

// IsUnverifiableHoldReason reports whether a delivery reason names an
// unreadable hold state — a condition that must fail closed and send nothing.
func IsUnverifiableHoldReason(reason string) bool {
	lower := strings.ToLower(reason)
	return strings.Contains(lower, "hold unreadable") ||
		strings.Contains(lower, "hold unverifiable") ||
		strings.Contains(lower, "cannot verify operator hold")
}
