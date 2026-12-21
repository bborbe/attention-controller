// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	"github.com/bborbe/collection"
	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// DeliveryOutcome is what an attempting arm observed about one answer. It holds
// four values, and each is a distinct thing an arm can report: it delivered the
// answer, it tried and failed to, it saw the gate and declined to answer it, or
// it looked and could not reach the session YET and is still trying.
//
// ⚠️ The other two states a reader needs — `never_attempted` and
// `pre_trail_unknown` — are NOT outcomes and are never stored. Nobody is
// present to write them: an item no arm ever picked up has no writer by
// definition. They are derived at read time; see DeliveryStatus.
type DeliveryOutcome string

const (
	// DeliveredOutcome is an attempt that reached the asking session.
	DeliveredOutcome DeliveryOutcome = "delivered"
	// FailedOutcome is an attempt that did not: the target was unresolvable,
	// the name was ambiguous, or the send itself failed.
	FailedOutcome DeliveryOutcome = "failed"
	// HeldOutcome is an arm that SAW the gate and deliberately did not answer
	// it, leaving it open for the operator.
	//
	// ⚠️ It is neither of the other two, and collapsing it into either is the
	// defect it exists to prevent. It is not `delivered` — nothing was answered.
	// It is not `failed` — nothing went wrong, and reading it as a failure puts a
	// broken card in front of an operator for a gate a rule held on purpose. The
	// rule that held it is named in the carrier, because this record carries no
	// free-text field of its own.
	HeldOutcome DeliveryOutcome = "held"
	// RetriedOutcome is an arm that RAN and could not reach the session yet —
	// the pane's composer was busy or unreadable, the menu had not drawn, the
	// wrapper was mid-turn. It is still trying.
	//
	// ⚠️ It exists because the other three cannot carry it and silence was
	// strictly worse. A retry used to write nothing at all, so a card an arm had
	// tried and failed to carry closed reading `never_attempted` — *no arm ever
	// looked* — which is the opposite of what happened, and it is exactly the
	// absence the lost-answer counter counts. Measured 2026-11-18: 14 of the 24
	// closes in the counter's 12.7 h window were retries that wrote no record.
	//
	// ⚠️ It is NOT `failed`. `failed` is the operator's cue that the answer did
	// not arrive and someone should look; a busy composer is a transient the arm
	// itself retries, and recording it failed would paint the undeliverable
	// marker on a card that delivers a moment later. It is not `held` either:
	// nothing was declined on purpose.
	RetriedOutcome DeliveryOutcome = "retried"
	// ExpiredOutcome is an arm that found the park its answer belonged to
	// already gone — the owning process holds no park, or the card names a gate
	// the session has since left behind. The answer can never be delivered
	// because the thing it answers no longer exists.
	//
	// ⚠️ It is NOT `failed`. Nothing went wrong with the arm or the transport:
	// the answer arrived after its gate was already settled or abandoned, which
	// is the ordinary end of a slow answer. Recording it `failed` put a card in
	// the undeliverable badge for a session that had simply moved on, and the
	// record carried no reason to say which of the two conditions fired
	// (2026-12-11: 3 cards read `carrier claude-wrapper:board:park-gone reported
	// failed without a reason`).
	ExpiredOutcome DeliveryOutcome = "expired"
	// ApprovedOutcome is an approve-run card the operator answered `run it`:
	// the command is queued for the approve-run executor. Written before the
	// command runs, so a card whose command never ran never reads `delivered`.
	ApprovedOutcome DeliveryOutcome = "approved"
	// AcceptedOutcome is the approve-run executor claiming the answered card.
	AcceptedOutcome DeliveryOutcome = "accepted"
	// ExecutingOutcome is the approve-run executor starting the command.
	ExecutingOutcome DeliveryOutcome = "executing"
	// CompletedOutcome is the approve-run executor observing the command exit;
	// the exit code is carried in the attempt's reason.
	CompletedOutcome DeliveryOutcome = "completed"
	// DeclinedOutcome is a command-approval card the operator answered
	// something other than `run it` (declined, hidden or skipped): nothing runs,
	// so the answer needs no delivery. The record exists so the card does not
	// read `never_attempted` (no arm ever looked) and the lost-answer metric
	// does not count a deliberately declined answer as lost.
	DeclinedOutcome DeliveryOutcome = "declined"
)

// DeliveryOutcomes is a collection of DeliveryOutcome.
type DeliveryOutcomes []DeliveryOutcome

// AvailableDeliveryOutcomes holds every legal outcome.
var AvailableDeliveryOutcomes = DeliveryOutcomes{
	DeliveredOutcome,
	FailedOutcome,
	HeldOutcome,
	RetriedOutcome,
	ExpiredOutcome,
	ApprovedOutcome,
	AcceptedOutcome,
	ExecutingOutcome,
	CompletedOutcome,
	DeclinedOutcome,
}

// String returns the outcome as a string.
func (o DeliveryOutcome) String() string {
	return string(o)
}

// Validate returns an error when the outcome is not one of
// AvailableDeliveryOutcomes.
func (o DeliveryOutcome) Validate(ctx context.Context) error {
	if !AvailableDeliveryOutcomes.Contains(o) {
		return errors.Wrapf(ctx, validation.Error, "unknown delivery outcome '%s'", o)
	}
	return nil
}

// Contains reports whether the collection holds the given outcome.
func (o DeliveryOutcomes) Contains(outcome DeliveryOutcome) bool {
	return collection.Contains(o, outcome)
}

// DeliveryStatus is the reader-visible answer to "did my answer reach the
// session?" — the six values the read surface may return.
//
// ⚠️ DeliveredStatus, FailedStatus, HeldStatus and RetryingStatus are STORED,
// one per outcome an arm can write. The other two are
// derived by the store from the item's own CreatedAt against
// DeliveryTrailEpoch, because an absent record is otherwise the only encoding
// available for both of them — and that is precisely what the operator could
// not read: *no carrier ever looked* and *this predates the trail* are
// different answers, and a record that renders them identically fails the
// question it was built for.
type DeliveryStatus string

const (
	// DeliveredStatus is an attempt record whose arm reported success.
	DeliveredStatus DeliveryStatus = "delivered"
	// FailedStatus is an attempt record whose arm reported failure.
	FailedStatus DeliveryStatus = "failed"
	// NeverAttemptedStatus is an item with no attempt record, created after the
	// trail shipped — no arm ever picked its answer up. Derived, never written.
	NeverAttemptedStatus DeliveryStatus = "never_attempted"
	// PreTrailUnknownStatus is an item created before the trail shipped. Its
	// answer's fate was never measured, and this reports that honestly rather
	// than guessing. Derived, never written.
	PreTrailUnknownStatus DeliveryStatus = "pre_trail_unknown"
	// HeldStatus is an attempt record whose arm declined to answer the gate and
	// left it for the operator. Stored, like the other two, because it is a
	// fact some arm observed rather than one derived from absence.
	//
	// ⚠️ It is NOT FailedStatus. A held gate is working as designed: the card
	// still needs the operator, and telling them the delivery failed would send
	// them looking for a fault that is not there.
	HeldStatus DeliveryStatus = "held"
	// RetryingStatus is an attempt record whose arm ran and could not reach the
	// session YET. Stored, like the other three, because it is a fact an arm
	// observed rather than one derived from absence.
	//
	// ⚠️ It is NOT NeverAttemptedStatus, and that is the whole point: before this
	// value existed, an arm that retried wrote no record at all, so the read
	// surface said *no arm ever picked this answer up* about an answer an arm was
	// actively retrying. It is not FailedStatus either — the retry is still
	// running, and the undeliverable marker must not fire on a busy composer that
	// clears a moment later.
	RetryingStatus DeliveryStatus = "retrying"
	// AcceptedStatus is an attempt record whose arm handed the answer to the
	// session's own process and saw it ACCEPTED, but has not yet confirmed that
	// the gate was released — or, for an approve-run card, the executor's
	// `accepted` outcome claiming the answered card before the command starts.
	//
	// ⚠️ It is not RetryingStatus. A retry means the answer has not landed
	// anywhere; an accepted answer is inside the wrapper and only the release
	// confirmation is outstanding. Reporting it as `retrying` hides the one fact
	// that must survive a restart: the answer must never be posted a second
	// time. Reporting it as `failed` would be worse still — nothing failed, and
	// the operator's verdict is held by the process that owns the gate.
	AcceptedStatus DeliveryStatus = "accepted"
	// ExpiredStatus is an attempt record whose arm found the park gone — the
	// answer arrived after its gate was settled or abandoned. Stored via its
	// outcome, like the other arm-observed statuses.
	//
	// ⚠️ It is NOT FailedStatus, for the same reason HeldStatus is not: the arm
	// did its job, and the session simply moved on. Counting it as a failure
	// tells the operator to look for a fault that is not there.
	ExpiredStatus DeliveryStatus = "expired"
	// NotDeliverableStatus is a card that was NEVER going to be delivered to a
	// session: its producer is a cron producer, whose answers are drained by the
	// producer itself through the history route rather than typed into a pane.
	// The target is the producer's own label, so no session id can exist for it
	// and the arm's refusal is the design working.
	//
	// ⚠️ Derived from the producer kind and the target shape, never from an
	// outcome, so it holds whether the arm refused, never ran, or ran and wrote
	// nothing. Reading these cards `failed` painted the undeliverable badge red
	// on correct behaviour and trained the operator to ignore it (2026-12-11: 11
	// of the board's 14 `failed` cards were exactly this).
	NotDeliverableStatus DeliveryStatus = "not_deliverable"
	// ApprovedStatus is an approve-run card the operator answered `run it` and
	// the executor has not yet accepted.
	ApprovedStatus DeliveryStatus = "approved"
	// ExecutingStatus is an approve-run card whose command the executor has
	// started and not yet seen exit.
	ExecutingStatus DeliveryStatus = "executing"
	// CompletedStatus is an approve-run card whose command the executor saw
	// exit (the exit code is in the attempt's reason).
	CompletedStatus DeliveryStatus = "completed"
	// DeclinedStatus is a command-approval card the operator answered something
	// other than `run it`: nothing runs, so there is nothing to deliver.
	DeclinedStatus DeliveryStatus = "declined"
)

// DeliveryTrailEpoch is the instant the delivery-attempt record first shipped.
//
// It is the whole of the never-attempted / pre-trail distinction: an item
// created before this instant has no attempt record because none could have
// been written, and one created after it has none because no arm ever picked
// the answer up.
//
// ⚠️ It is deliberately a fixed instant rather than "now" or a store-start
// time — a value that moved would reclassify history on every restart, and an
// item's fate is not a function of when the store was last bounced.
//
// ⚠️ **It is the ship INSTANT, not the ship date, and the difference is not
// cosmetic.** The first cut used midnight on the ship date — ~19h44m too early.
// Every item answered between midnight and the moment the endpoint actually went
// live would then read `never_attempted`, *"no arm ever picked its answer up"*,
// for a window in which the attempt route did not exist. That is the conflation
// this record exists to prevent, running in the opposite direction, and it is
// silent: the wrong answer is a plausible one.
var DeliveryTrailEpoch = time.Date(2026, 9, 29, 19, 44, 38, 0, time.UTC)

// DeliveryAttempt is the record an attempting arm writes: which arm tried, and
// what it observed.
//
// ⚠️ It is a sibling record keyed by ItemID rather than a field on Item. Every
// store-written field on an item is per-question state written on the
// `open` -> `answered` transition; an attempt is a per-answer event written
// later by a DIFFERENT arm — the one that actually tries to deliver. Folding it
// into the item would put two writers on one record, and give a field that
// names an actor the job of carrying machine data.
type DeliveryAttempt struct {
	ItemID ItemID `json:"item_id"`
	// AttemptID is this write's own identity, generated by the store when the
	// attempt is recorded.
	//
	// ⚠️ It exists so a REFUSED write can be named. A write refused as superseded
	// stores no attempt record — the refusal must not settle the card — so an id
	// generated before the guard is the only thing that can identify the attempt
	// that lost. Without it the trail names an answer but not the writer, and the
	// only evidence of which attempt was refused is the caller's transcript.
	//
	// ⚠️ Empty on records written before this field existed, and empty validates.
	// Those records read as "id unknown" rather than carrying an invented one.
	AttemptID   string           `json:"attempt_id,omitempty"`
	Carrier     string           `json:"carrier"`
	Outcome     DeliveryOutcome  `json:"outcome"`
	AttemptedAt libtime.DateTime `json:"attempted_at"`
	// TargetSession is the session the arm resolved and typed into — written by
	// that arm at attempt time, never re-derived at read time.
	//
	// ⚠️ It is the difference between "the answer was delivered" and "the answer
	// was delivered to the session that asked". A value computed from the item's
	// current liveness reference cannot disagree with the item, so it would hide
	// exactly the wrong-pane delivery it exists to expose: the item is read AFTER
	// the attempt, and a misrouted answer leaves the item unchanged.
	TargetSession string `json:"target_session,omitempty"`

	// ExecutedBy is the session that CONSUMED the answer when it is not the one
	// that asked — carried beside the target, never in place of it.
	//
	// ⚠️ It exists because an arm that acts on the answer from another session
	// used to write ITSELF as TargetSession, so a card answered by the operator
	// and executed elsewhere read `delivered` to the executor and the asking
	// session never appeared in its own card's trail. Measured 2026-12-08 over a
	// 7-day window: 8 of 4,127 answered cards misrouted, every one carrier
	// `approve-run:client` (worked example item 93ab4e84…: producer
	// 6c50d121…, target_session cdb3707a…).
	//
	// ⚠️ Empty is the normal case for a pane-typing arm, which delivers INTO the
	// asking session and so has no executor to name. It is therefore "nobody
	// acted on this beyond its asker", never "unknown" — an arm that knows its
	// executor writes it even when it equals the asker, so the two cannot be
	// confused.
	ExecutedBy string `json:"executed_by,omitempty"`

	// Settled is the first write that actually reached the asking session.
	//
	// ⚠️ It is written once and never overwritten, so a redundant carrier that
	// arrives after the gate is already settled cannot erase a real delivery.
	// The top-level Carrier/Outcome/AttemptedAt keep their last-write meaning,
	// so both writes stay visible with their own writer and timestamp: "the
	// delivery happened, then this arm reported a failure" is distinguishable
	// from "nothing was ever delivered".
	//
	// ⚠️ Only DeliveredOutcome settles. A later delivered still upgrades an
	// earlier failed/held write, which is the one direction that must keep
	// working: the first arm to reach the session is the one whose outcome the
	// reader needs, and a failed-then-delivered sequence is a real recovery.
	Settled *DeliverySettlement `json:"settled,omitempty"`

	// Held is the hold that made this gate a manager's to answer, kept beside
	// the last write rather than replaced by it.
	//
	// ⚠️ The top-level Carrier/Outcome are last-write-wins, so a later arm's
	// `failed`/`retried` write erases the evidence that the settle job held the
	// gate — and the manager-tier grace reads exactly that evidence. Measured
	// 2026-12-03 on item 4864d5f1: `claude-wrapper`'s failed attempt overwrote
	// the `tier-manager`/`held` record, and a `supervisor` answer landed 30 s
	// into a 120 s grace with no refusal line. A hold is therefore first-write-
	// wins against every non-hold write, exactly as Settled is.
	Held *DeliveryHold `json:"held,omitempty"`

	// Accepted is the first write that handed the answer to the session's own
	// process and had it accepted — before the release was confirmed.
	//
	// ⚠️ It is first-write-wins for the same reason Settled is, and it exists so
	// an accepted answer is never posted twice. A permission answer that the
	// wrapper accepted is INSIDE the wrapper; a later cycle that re-posts it gets
	// `request already answered` back (409), which the client reads as a refusal
	// and the card settles `failed` — a delivered verdict recorded as a failure.
	// The record is what lets the next cycle resume CONFIRMATION instead of
	// re-sending the answer, across cycles and across a restart.
	Accepted *DeliveryAcceptance `json:"accepted,omitempty"`

	// Reason is why the attempt ended as it did, in the arm's own words.
	//
	// ⚠️ Last-write-wins, beside Carrier/Outcome: it describes the LAST attempt,
	// which is the one the operator is looking at. It is free text and is
	// rendered as-is, so an arm must write something an operator can act on
	// ("wrapper refused the answer (tier)"), never an internal identifier.
	Reason string `json:"reason,omitempty"`
}

// DeliveryAcceptance is the attempt that got the answer accepted by the
// session's own process, kept beside the last write rather than replaced by it.
type DeliveryAcceptance struct {
	// RequestID is the gate the accepted answer was bound to. Confirmation is
	// only resumable while the wrapper still reports THIS request as the
	// session's pending question; a different one means the accepted answer was
	// for a gate that has since been replaced, and it must not be re-posted.
	RequestID     string           `json:"request_id"`
	Carrier       string           `json:"carrier"`
	AttemptedAt   libtime.DateTime `json:"attempted_at"`
	TargetSession string           `json:"target_session,omitempty"`
}

// DeliverySettlement is the attempt that reached the asking session — kept
// beside the last write rather than replacing it, so a settled delivery is
// never lost to a later carrier's failure.
type DeliverySettlement struct {
	Carrier     string           `json:"carrier"`
	AttemptedAt libtime.DateTime `json:"attempted_at"`
	// TargetSession is the session the settling arm delivered into, carried so a
	// settled report names the arm that actually delivered rather than the target
	// of a later, redundant write.
	TargetSession string `json:"target_session,omitempty"`
	// ExecutedBy is the session that consumed the answer, carried with the
	// settlement for the same reason TargetSession is: the report must name the
	// delivering write's own executor, not a later carrier's.
	ExecutedBy string `json:"executed_by,omitempty"`
}

// DeliveryHold is the hold that made a gate a manager's to answer — kept beside
// the last write rather than replacing it, so a later carrier's failure cannot
// erase the evidence the manager-tier grace reads.
type DeliveryHold struct {
	Carrier     string           `json:"carrier"`
	AttemptedAt libtime.DateTime `json:"attempted_at"`
	// TargetSession is the session the holding arm resolved, carried so a hold
	// report names the arm that declined rather than the target of a later,
	// redundant write.
	TargetSession string `json:"target_session,omitempty"`
	// ExecutedBy is the session that consumed the answer, carried with the hold
	// for the same reason TargetSession is.
	ExecutedBy string `json:"executed_by,omitempty"`
}

// when one exists, otherwise the last write.
//
// ⚠️ Every reader that asks "did this answer reach the session?" must use this
// rather than Outcome. Reading Outcome directly is the false negative this
// record exists to remove — a delivered card read as failed after a redundant
// carrier's late write.
func (d DeliveryAttempt) EffectiveOutcome() DeliveryOutcome {
	if d.Settled != nil {
		return DeliveredOutcome
	}
	return d.Outcome
}

// EffectiveCarrier is the arm that produced the effective outcome.
func (d DeliveryAttempt) EffectiveCarrier() string {
	if d.Settled != nil {
		return d.Settled.Carrier
	}
	return d.Carrier
}

// EffectiveTargetSession is the session the effective attempt reached: the
// settled delivery's target when one exists, otherwise the last write's.
//
// ⚠️ It reads the record, never the item. Recomputing it from
// item.LivenessRef would make the report agree with the item by construction and
// so could never expose a wrong-pane delivery.
func (d DeliveryAttempt) EffectiveTargetSession() string {
	if d.Settled != nil {
		return d.Settled.TargetSession
	}
	return d.TargetSession
}

// EffectiveExecutedBy is the session that consumed the answer, read from the
// same write EffectiveTargetSession comes from.
func (d DeliveryAttempt) EffectiveExecutedBy() string {
	if d.Settled != nil {
		return d.Settled.ExecutedBy
	}
	return d.ExecutedBy
}

// EffectiveAttemptedAt is when the effective outcome was observed.
func (d DeliveryAttempt) EffectiveAttemptedAt() libtime.DateTime {
	if d.Settled != nil {
		return d.Settled.AttemptedAt
	}
	return d.AttemptedAt
}

// Validate returns an error when the record is not one an arm could have
// written.
//
// ⚠️ AttemptID is deliberately NOT required. Every record written before the
// field existed carries none, and an acceptance reuses such a record — requiring
// it would refuse to touch an old card at all, which is the opposite of the
// additive promise this field makes. An empty id reads as "unknown", never as a
// fabricated one.
func (d DeliveryAttempt) Validate(ctx context.Context) error {
	return validation.All{
		validation.Name("ItemID", validation.NotEmptyString(d.ItemID)),
		validation.Name("Carrier", validation.NotEmptyString(d.Carrier)),
		validation.Name("Outcome", d.Outcome),
	}.Validate(ctx)
}

// DeliveryReport is what the read surface returns for one item: the derived
// status, and — when an attempt was recorded — which arm attempted it and when.
//
// ⚠️ It carries the DERIVED status rather than the raw record, so a caller
// never has to know the epoch rule to read an answer's fate.
type DeliveryReport struct {
	ItemID ItemID         `json:"item_id"`
	Status DeliveryStatus `json:"status"`
	// Outcome is the effective attempt outcome the report was derived from,
	// before the status classification — which can override Status from the
	// item's shape (for example `not_deliverable`). Empty when no attempt was
	// recorded. A reader that must tell a terminal consumer outcome from an
	// in-flight one reads Outcome, never the shape-overridable Status.
	Outcome     DeliveryOutcome   `json:"outcome,omitempty"`
	Carrier     string            `json:"carrier,omitempty"`
	AttemptedAt *libtime.DateTime `json:"attempted_at,omitempty"`
	// TargetSession is the session the effective attempt resolved and typed
	// into, so a reader can compare it with the session that asked.
	TargetSession string `json:"target_session,omitempty"`
	// ExecutedBy is the session that consumed the answer when it was not the one
	// that asked, so a reader can see both sides: the answer reached the asker,
	// and this session is what acted on it.
	ExecutedBy string `json:"executed_by,omitempty"`
	// Reason is why the effective attempt ended as it did, in the arm's own
	// words. It is what turns a card reading `undeliverable` into one that says
	// WHY, and it is empty when the arm wrote none.
	Reason string `json:"reason,omitempty"`
	// Accepted is the acceptance record, when an arm got the answer accepted and
	// has not yet seen the release confirmed. Its presence is what tells the
	// undeliverable marker and the retry loop not to treat this card as lost.
	Accepted *DeliveryAcceptance `json:"accepted,omitempty"`
	// Refused is every delivery write this item refused because the answer it
	// named had been superseded, oldest first.
	//
	// ⚠️ It is carried on the report rather than folded into Status: a refusal is
	// not an attempt outcome, and a card can be `never_attempted` while carrying
	// refusals. Reading them here is what makes "which attempt was refused, and
	// against what" answerable without the caller's transcript.
	Refused []RefusedAttempt `json:"refused,omitempty"`
}

// deliveryAttemptBucketName is the bucket attempt records live in. It is a
// STORAGE layout, not a schema: [[Attention Item Schema]] § Delivery attempts
// describes the record, and this names where it is kept.
var deliveryAttemptBucketName = libkv.NewBucketName("attention-delivery-attempts")

// deliveryAttemptCountBucketName is the bucket attempt COUNTS live in. It is a
// STORAGE layout, not a schema: [[Attention Item Schema]] § Delivery attempts
// fixes the attempt record at five fields and derives `never_attempted` from
// that record's ABSENCE, so a count cannot ride on it — writing a record to
// carry a count would make `never_attempted` unreachable. The count is
// therefore a sibling record, and the two answer different questions: the
// attempt record says what an arm OBSERVED, this says how often anything TRIED.
var deliveryAttemptCountBucketName = libkv.NewBucketName("attention-delivery-attempt-counts")

// deliveryRefusalBucketName is the bucket refused-attempt records live in. It is
// a STORAGE layout, not a schema.
//
// ⚠️ One record per ITEM, holding that item's trail, rather than one record per
// attempt: the read surface is "this item's refusals", read once per item, and a
// per-attempt key would make every such read scan the whole bucket. A refused
// write gets its own ENTRY, never a field on the attempt record — the attempt
// record is what "did this answer reach the session?" is derived from, and a
// refusal written into it could read as an attempt that happened.
var deliveryRefusalBucketName = libkv.NewBucketName("attention-delivery-refusals")

// RefusedAttempts is one item's trail of delivery writes the store refused
// because the answer they named had been superseded.
//
// ⚠️ It is the trail an operator reads to answer "which attempt was refused, and
// against what". Every field is written at refusal time; nothing is re-derived
// at read time, because by then the item has moved on.
type RefusedAttempts struct {
	ItemID   ItemID           `json:"item_id"`
	Refusals []RefusedAttempt `json:"refusals"`
}

// RefusedAttempt is one refused write.
type RefusedAttempt struct {
	ItemID    ItemID `json:"item_id"`
	AttemptID string `json:"attempt_id"`
	Carrier   string `json:"carrier"`
	// SupersededAnsweredAt is the answer id the refused write named — the answer
	// it was bound to, which the card no longer carries.
	SupersededAnsweredAt *libtime.DateTime `json:"superseded_answered_at,omitempty"`
	// SurvivingAnsweredAt is the answer the card carries now. Nil when the card
	// was reopened and holds no answer.
	SurvivingAnsweredAt *libtime.DateTime `json:"surviving_answered_at,omitempty"`
	RefusedAt           libtime.DateTime  `json:"refused_at"`
}

// DeliveryAttemptCount is how many times one item's answer has been attempted.
//
// ⚠️ It counts EVERY verdict — `ok`, `refuse`, `no-pane` and `retry` alike —
// because the loop it exists to bound re-tries items no carrier can reach, and
// those are exactly the verdicts that write no attempt record at all. Measured
// 2026-11-16: 454,187 deliver lines over 647 items in 5.5 h, ~21 attempts per
// item, of which only the `ok` and `refuse` minority ever left a record.
//
// ⚠️ It is monotonic WITHIN one backoff cycle: a re-attempt increments and never
// resets, including after a delivery, because the count is evidence of traffic
// rather than of success. A park's re-open does reset it (see
// AttentionStore.ClearDeliveryPark), so the count never exceeds
// DeliveryAttemptParkThreshold between two parks and always reads as
// attempts-since-last-reopen.
type DeliveryAttemptCount struct {
	ItemID ItemID `json:"item_id"`
	Count  int    `json:"count"`
	// LastAttemptedAt is when the last attempt happened, from the store's own
	// clock. It is the backoff anchor: the next attempt is due once
	// DeliveryAttemptBackoff has elapsed since it.
	LastAttemptedAt libtime.DateTime `json:"last_attempted_at"`
	// LastVerdict and LastReason carry the last attempt's verdict so a park
	// written from the count alone — the crash-recovery branch — still names why
	// the item stopped.
	LastVerdict DeliveryVerdict `json:"last_verdict,omitempty"`
	LastReason  string          `json:"last_reason,omitempty"`
}
