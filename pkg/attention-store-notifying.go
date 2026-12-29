// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"io"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// NewNotifyingAttentionStore wraps an AttentionStore so every successful write
// signals an AttentionChangeNotifier.
//
// It is a decorator rather than a change to the store. The store's interface,
// its read path and the attention item schema are all untouched, and only the
// write path gains a side effect — so the live view's transport stays out of
// the store, which remains the durable home for items and nothing else.
//
// The signal is emitted only after the write returns without error, so a
// rejected transition never wakes a subscriber to re-read an unchanged store.
// It is emitted for a write that changed nothing observable as well — a push
// that updated an existing open item in place, say — because the notifier
// carries no payload and a redundant wake-up costs one read rather than a
// missed update.
func NewNotifyingAttentionStore(
	store AttentionStore,
	notifier AttentionChangeNotifier,
) AttentionStore {
	return &notifyingAttentionStore{store: store, notifier: notifier}
}

type notifyingAttentionStore struct {
	store    AttentionStore
	notifier AttentionChangeNotifier
}

// Push delegates and signals on success.
func (n *notifyingAttentionStore) Push(
	ctx context.Context,
	request PushRequest,
) (*Item, error) {
	item, err := n.store.Push(ctx, request)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// AdvanceTarget delegates and signals when it moved something: the item's
// target changed, so every surface rendering it must re-read.
func (n *notifyingAttentionStore) AdvanceTarget(
	ctx context.Context,
	itemID ItemID,
	from Target,
	to Target,
	escalateAt *libtime.DateTime,
) (bool, error) {
	moved, err := n.store.AdvanceTarget(ctx, itemID, from, to, escalateAt)
	if err != nil {
		return false, err
	}
	if moved {
		n.notifier.Notify()
	}
	return moved, nil
}

// Get delegates and never signals: a read cannot change the store.
func (n *notifyingAttentionStore) Get(ctx context.Context, itemID ItemID) (*Item, error) {
	return n.store.Get(ctx, itemID)
}

// Read delegates and never signals. It is not side-effect free — it prunes
// EXPIRED items — but that prune is driven by an item's own `expires_at` rather
// than by this call, and signalling from a read would make each live view's own
// re-read wake every other one.
func (n *notifyingAttentionStore) Read(ctx context.Context) (Items, error) {
	return n.store.Read(ctx)
}

// ReadBoard delegates and never signals, on the same reasoning as Read: it is a
// read, and the prune it shares with Read is driven by an item's `expires_at`
// rather than by this call. Signalling from it would make each live view's own
// re-read wake every other one — the read is what the board does on every
// change, so a signal here would be a feedback loop.
func (n *notifyingAttentionStore) ReadBoard(ctx context.Context) (Items, error) {
	return n.store.ReadBoard(ctx)
}

// History delegates and never signals: it is a counting read.
func (n *notifyingAttentionStore) History(
	ctx context.Context,
	limit int,
	offset int,
	filters ...HistoryFilter,
) (Items, error) {
	return n.store.History(ctx, limit, offset, filters...)
}

// HistoryEach delegates and never signals: it is the same counting read, folded.
func (n *notifyingAttentionStore) HistoryEach(
	ctx context.Context,
	visit func(Item) error,
) error {
	return n.store.HistoryEach(ctx, visit)
}

// HistoryJSON delegates and never signals: it is the same counting read, encoded.
func (n *notifyingAttentionStore) HistoryJSON(
	ctx context.Context,
	limit int,
	offset int,
	filters ...HistoryFilter,
) ([]byte, error) {
	return n.store.HistoryJSON(ctx, limit, offset, filters...)
}

// AnsweredByProducersJSON delegates and never signals: it is a counting read.
func (n *notifyingAttentionStore) AnsweredByProducersJSON(
	ctx context.Context,
	producers []ProducerID,
) ([]byte, error) {
	return n.store.AnsweredByProducersJSON(ctx, producers)
}

// HistoryCreatedSince delegates and never signals: it is a counting read.
func (n *notifyingAttentionStore) HistoryCreatedSince(
	ctx context.Context,
	since libtime.DateTime,
) (Items, error) {
	return n.store.HistoryCreatedSince(ctx, since)
}

// Answer delegates and signals on success.
func (n *notifyingAttentionStore) Answer(
	ctx context.Context,
	itemID ItemID,
	answeredBy string,
	resolvedBy string,
	decision Decision,
	answer *Answer,
	answers Answers,
	answeredClient *AnsweredClient,
	route ...AnswerRoute,
) (*Item, error) {
	item, err := n.store.Answer(
		ctx, itemID, answeredBy, resolvedBy, decision, answer, answers, answeredClient, route...,
	)
	if err != nil {
		// ⚠️ ErrQuestionAnsweredElsewhere commits a write (the newly answered
		// card closed as a duplicate), so the board must be woken to show the
		// new state even though the answer returns an error.
		if errors.Is(err, ErrQuestionAnsweredElsewhere) {
			n.notifier.Notify()
		}
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// Escalate delegates and signals on success.
func (n *notifyingAttentionStore) Escalate(
	ctx context.Context,
	itemID ItemID,
	escalatedBy string,
) (*Item, error) {
	item, err := n.store.Escalate(ctx, itemID, escalatedBy)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// Flag delegates and signals on success.
func (n *notifyingAttentionStore) Flag(
	ctx context.Context,
	itemID ItemID,
	reason string,
) (*Item, error) {
	item, err := n.store.Flag(ctx, itemID, reason)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// Unflag delegates and signals on success.
func (n *notifyingAttentionStore) Unflag(ctx context.Context, itemID ItemID) (*Item, error) {
	item, err := n.store.Unflag(ctx, itemID)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// Hide delegates and signals on success, so the card leaves every open board
// rather than only the one that clicked.
func (n *notifyingAttentionStore) Hide(ctx context.Context, itemID ItemID) (*Item, error) {
	item, err := n.store.Hide(ctx, itemID)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// Unhide delegates and signals on success.
func (n *notifyingAttentionStore) Unhide(ctx context.Context, itemID ItemID) (*Item, error) {
	item, err := n.store.Unhide(ctx, itemID)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// Rate delegates and signals on success. The signal re-renders the board row
// so the highlight follows the stored value; it reaches the board's stream
// only, never a producer.
func (n *notifyingAttentionStore) Rate(
	ctx context.Context,
	itemID ItemID,
	rating Rating,
) (*Item, error) {
	item, err := n.store.Rate(ctx, itemID, rating)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// MarkSeen delegates and deliberately does NOT signal.
//
// ⚠️ Every other write here wakes the board's stream so a row re-renders with
// the new value. This one must not: the call is made once per card on every
// page load, so a signal would turn one page load into one full board render
// per card, and the row swap that followed would paint the same card again.
// The value it writes decorates the info panel, which the next load or the
// next unrelated change renders anyway.
func (n *notifyingAttentionStore) MarkSeen(ctx context.Context, itemID ItemID) (*Item, error) {
	return n.store.MarkSeen(ctx, itemID)
}

// Close delegates and signals on success.
func (n *notifyingAttentionStore) Close(
	ctx context.Context,
	itemID ItemID,
	answeredBy string,
	answeredClient *AnsweredClient,
) (*Item, error) {
	item, err := n.store.Close(ctx, itemID, answeredBy, answeredClient)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// CloseIfOpen notifies only when it actually closed something. ⚠️ An
// already-closed no-op is not a write, so signalling it would run a wake pass
// for a store that did not change — the exact amplification the retract leg's
// idempotency exists to stop.
func (n *notifyingAttentionStore) CloseIfOpen(
	ctx context.Context,
	itemID ItemID,
) (bool, error) {
	closed, err := n.store.CloseIfOpen(ctx, itemID)
	if err != nil {
		return false, err
	}
	if closed {
		n.notifier.Notify()
	}
	return closed, nil
}

// CloseWithReason delegates and signals only when it actually closed something.
// An already-closed no-op is not a write, so signalling it would run a wake pass
// for a store that did not change — the same amplification CloseIfOpen's
// idempotency exists to stop.
func (n *notifyingAttentionStore) CloseWithReason(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
) (*Item, error) {
	item, err := n.store.CloseWithReason(ctx, itemID, reason)
	if err != nil {
		return nil, err
	}
	if item != nil {
		n.notifier.Notify()
	}
	return item, nil
}

// CloseUndeliveredQuestionEnded delegates and signals only when the item
// actually changed state — an idempotent no-op on an already-closed card is not
// a write.
func (n *notifyingAttentionStore) CloseUndeliveredQuestionEnded(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	before, err := n.store.Get(ctx, itemID)
	if err != nil {
		return nil, err
	}
	item, err := n.store.CloseUndeliveredQuestionEnded(ctx, itemID, reason, expectedAnsweredAt)
	if err != nil {
		return nil, err
	}
	if item != nil && before != nil && item.State != before.State {
		n.notifier.Notify()
	}
	return item, nil
}

// CloseUndeliveredPointerFallback delegates and signals only when the item
// actually changed state — the atomic claim/receipt refusal leaves it open.
func (n *notifyingAttentionStore) CloseUndeliveredPointerFallback(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	before, err := n.store.Get(ctx, itemID)
	if err != nil {
		return nil, err
	}
	item, err := n.store.CloseUndeliveredPointerFallback(
		ctx, itemID, reason, expectedAnsweredAt,
	)
	if err != nil {
		return nil, err
	}
	if item != nil && before != nil && item.State != before.State {
		n.notifier.Notify()
	}
	return item, nil
}

// MarkSessionEnded delegates and signals only when the session-ended time was
// actually written.
func (n *notifyingAttentionStore) MarkSessionEnded(
	ctx context.Context,
	itemID ItemID,
	at *libtime.DateTime,
) (*Item, error) {
	before, err := n.store.Get(ctx, itemID)
	if err != nil {
		return nil, err
	}
	item, err := n.store.MarkSessionEnded(ctx, itemID, at)
	if err != nil {
		return nil, err
	}
	if item != nil && before != nil && before.SessionEndedAt == nil && item.SessionEndedAt != nil {
		n.notifier.Notify()
	}
	return item, nil
}

// ClearSessionEnded delegates and signals only when the session-ended time was
// actually cleared.
func (n *notifyingAttentionStore) ClearSessionEnded(
	ctx context.Context,
	itemID ItemID,
) (*Item, error) {
	before, err := n.store.Get(ctx, itemID)
	if err != nil {
		return nil, err
	}
	item, err := n.store.ClearSessionEnded(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if item != nil && before != nil && before.SessionEndedAt != nil && item.SessionEndedAt == nil {
		n.notifier.Notify()
	}
	return item, nil
}

// ReconcileSessionEndedHeld delegates and signals when the card's state, its
// session-ended time or its answer delivery changed.
func (n *notifyingAttentionStore) ReconcileSessionEndedHeld(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	before, err := n.store.Get(ctx, itemID)
	if err != nil {
		return nil, err
	}
	item, err := n.store.ReconcileSessionEndedHeld(ctx, itemID, reason, expectedAnsweredAt)
	if err != nil {
		return nil, err
	}
	if item != nil && before != nil && (item.State != before.State ||
		item.AnswerDelivery != before.AnswerDelivery ||
		(before.SessionEndedAt == nil) != (item.SessionEndedAt == nil) ||
		(before.KeptAnswerNoticeAt == nil) != (item.KeptAnswerNoticeAt == nil) ||
		(before.SessionReturnedAt == nil) != (item.SessionReturnedAt == nil)) {
		n.notifier.Notify()
	}
	return item, nil
}

// PrepareUndeliveredNotices delegates and signals only when it retired a notice.
func (n *notifyingAttentionStore) PrepareUndeliveredNotices(ctx context.Context) (bool, error) {
	changed, err := n.store.PrepareUndeliveredNotices(ctx)
	if err != nil {
		return false, err
	}
	if changed {
		n.notifier.Notify()
	}
	return changed, nil
}

// BindGate delegates and signals only when the card actually changed — an
// idempotent no-op on a card already bound is not a write.
func (n *notifyingAttentionStore) BindGate(
	ctx context.Context,
	itemID ItemID,
	requestID string,
) (*Item, error) {
	item, err := n.store.BindGate(ctx, itemID, requestID)
	if err != nil {
		return nil, err
	}
	if item != nil {
		n.notifier.Notify()
	}
	return item, nil
}

// BindQuestionID delegates and signals when it filled an empty question id.
func (n *notifyingAttentionStore) BindQuestionID(
	ctx context.Context,
	itemID ItemID,
	questionID string,
) (*Item, error) {
	item, err := n.store.BindQuestionID(ctx, itemID, questionID)
	if err != nil {
		return nil, err
	}
	if item != nil {
		n.notifier.Notify()
	}
	return item, nil
}

// RecordAttempt delegates and signals on success. It is a write, so it wakes
// subscribers exactly as every other write here does — a board rendering a
// delivery outcome should not have to wait for the next unrelated change to
// see it.
func (n *notifyingAttentionStore) RecordAttempt(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	targetSession string,
) (*DeliveryAttempt, error) {
	attempt, err := n.store.RecordAttempt(ctx, itemID, carrier, outcome, targetSession)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return attempt, nil
}

// RecordAttemptWithReason delegates and signals on success, for the same reason
// RecordAttempt does.
func (n *notifyingAttentionStore) RecordAttemptWithReason(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
) (*DeliveryAttempt, error) {
	attempt, err := n.store.RecordAttemptWithReason(
		ctx, itemID, carrier, outcome, reason, targetSession,
	)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return attempt, nil
}

func (n *notifyingAttentionStore) RecordAttemptForAnswer(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
	expectedAnsweredAt *libtime.DateTime,
) (*DeliveryAttempt, error) {
	attempt, err := n.store.RecordAttemptForAnswer(
		ctx, itemID, carrier, outcome, reason, targetSession, expectedAnsweredAt,
	)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return attempt, nil
}

// RecordAttemptForAnswerWithExecutor delegates and signals on success, for the
// same reason RecordAttempt does.
func (n *notifyingAttentionStore) RecordAttemptForAnswerWithExecutor(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	outcome DeliveryOutcome,
	reason string,
	targetSession string,
	executedBy string,
	expectedAnsweredAt *libtime.DateTime,
) (*DeliveryAttempt, error) {
	attempt, err := n.store.RecordAttemptForAnswerWithExecutor(
		ctx, itemID, carrier, outcome, reason, targetSession, executedBy, expectedAnsweredAt,
	)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return attempt, nil
}

// RecordAcceptance delegates and signals on success: a card whose status moved
// to `accepted` is exactly the change a watching board must see promptly.
func (n *notifyingAttentionStore) RecordAcceptance(
	ctx context.Context,
	itemID ItemID,
	carrier string,
	requestID string,
	reason string,
	targetSession string,
) (*DeliveryAttempt, error) {
	attempt, err := n.store.RecordAcceptance(
		ctx, itemID, carrier, requestID, reason, targetSession,
	)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return attempt, nil
}

// RecordAttemptCount delegates and signals on success, for the same reason
// RecordAttempt does: it is a write, and a board showing how often an item has
// been tried should not wait for the next unrelated change to see it.
func (n *notifyingAttentionStore) RecordAttemptCount(
	ctx context.Context,
	itemID ItemID,
	verdict DeliveryVerdict,
	reason string,
) (int, error) {
	count, err := n.store.RecordAttemptCount(ctx, itemID, verdict, reason)
	if err != nil {
		return 0, err
	}
	n.notifier.Notify()
	return count, nil
}

// NoteAttemptReason delegates and signals on success: it changes what the card
// renders as the reason, which is a visible board change.
func (n *notifyingAttentionStore) NoteAttemptReason(
	ctx context.Context,
	itemID ItemID,
	reason string,
) error {
	if err := n.store.NoteAttemptReason(ctx, itemID, reason); err != nil {
		return err
	}
	n.notifier.Notify()
	return nil
}

// DeliveryAttemptCounts delegates and never signals: it is a read.
func (n *notifyingAttentionStore) DeliveryAttemptCounts(
	ctx context.Context,
) (map[ItemID]DeliveryAttemptCount, error) {
	return n.store.DeliveryAttemptCounts(ctx)
}

// PutPendingWake delegates and never signals.
//
// ⚠️ It is a write, but not one any live view renders: a pending wake is
// delivery bookkeeping, not item state, so a board re-read would show nothing
// changed. Signalling here would wake every subscriber once per busy-composer
// deferral — one per ManagerWakeBatchWindow per busy manager — to re-read an
// unchanged store.
func (n *notifyingAttentionStore) PutPendingWake(
	ctx context.Context,
	managerSession string,
	itemID ItemID,
	since libtime.DateTime,
) error {
	return n.store.PutPendingWake(ctx, managerSession, itemID, since)
}

// DrainPendingWakes delegates and never signals, for the same reason
// PutPendingWake does not: draining a record changes no rendered item.
func (n *notifyingAttentionStore) DrainPendingWakes(
	ctx context.Context,
	managerSession string,
) (Items, error) {
	return n.store.DrainPendingWakes(ctx, managerSession)
}

// PendingWakes delegates and never signals: it is a read.
func (n *notifyingAttentionStore) PendingWakes(
	ctx context.Context,
	managerSession string,
) (Items, error) {
	return n.store.PendingWakes(ctx, managerSession)
}

// ClearPendingWakes delegates and never signals, for the same reason
// PutPendingWake does not: clearing bookkeeping changes no rendered item.
func (n *notifyingAttentionStore) ClearPendingWakes(
	ctx context.Context,
	managerSession string,
	itemIDs []ItemID,
) error {
	return n.store.ClearPendingWakes(ctx, managerSession, itemIDs)
}

// ParkDelivery delegates and signals: a park is a board-visible state change.
func (n *notifyingAttentionStore) ParkDelivery(ctx context.Context, park DeliveryPark) error {
	if err := n.store.ParkDelivery(ctx, park); err != nil {
		return err
	}
	n.notifier.Notify()
	return nil
}

// DeliveryParks delegates and never signals: it is a read.
func (n *notifyingAttentionStore) DeliveryParks(
	ctx context.Context,
) (map[ItemID]DeliveryPark, error) {
	return n.store.DeliveryParks(ctx)
}

// ClearDeliveryPark delegates and signals: ending a park is a board-visible
// state change.
func (n *notifyingAttentionStore) ClearDeliveryPark(ctx context.Context, itemID ItemID) error {
	if err := n.store.ClearDeliveryPark(ctx, itemID); err != nil {
		return err
	}
	n.notifier.Notify()
	return nil
}

// IsSessionLive delegates and never signals: it is a read of the session
// registry, and it changes nothing a subscriber renders.
func (n *notifyingAttentionStore) IsSessionLive(ctx context.Context, sessionID string) bool {
	return n.store.IsSessionLive(ctx, sessionID)
}

// Delivery delegates and never signals: it is a read, and the record it reads
// was written by an arm outside this store's write path.
func (n *notifyingAttentionStore) Delivery(
	ctx context.Context,
	itemID ItemID,
) (*DeliveryReport, error) {
	return n.store.Delivery(ctx, itemID)
}

// DeliveryAttempts delegates unchanged. It is a read and signals nothing.
func (n *notifyingAttentionStore) DeliveryAttempts(
	ctx context.Context,
) (map[ItemID]DeliveryAttempt, error) {
	return n.store.DeliveryAttempts(ctx)
}

// DeliveryAttemptsEach delegates unchanged. It is a read and signals nothing.
func (n *notifyingAttentionStore) DeliveryAttemptsEach(
	ctx context.Context,
	visit func(ItemID, DeliveryAttempt) error,
) error {
	return n.store.DeliveryAttemptsEach(ctx, visit)
}

// StageDeltaObservationsEach delegates unchanged. It is a read and signals
// nothing.
func (n *notifyingAttentionStore) StageDeltaObservationsEach(
	ctx context.Context,
	visit func(pairID uint8, seconds float64) error,
) error {
	return n.store.StageDeltaObservationsEach(ctx, visit)
}

// BackfillStageDeltaObservations delegates unchanged. It writes only derived
// records no board row renders, so it signals nothing.
func (n *notifyingAttentionStore) BackfillStageDeltaObservations(
	ctx context.Context,
	onBatch func(StageDeltaBackfillResult) error,
) (StageDeltaBackfillResult, error) {
	return n.store.BackfillStageDeltaObservations(ctx, onBatch)
}

// DeliveryReports delegates unchanged. It is a read and signals nothing.
func (n *notifyingAttentionStore) DeliveryReports(
	ctx context.Context,
	items Items,
) (map[ItemID]*DeliveryReport, error) {
	return n.store.DeliveryReports(ctx, items)
}

// SettleAnswer delegates and signals on success: the card leaving the open set
// is a board-visible change.
func (n *notifyingAttentionStore) SettleAnswer(ctx context.Context, itemID ItemID) (*Item, error) {
	item, err := n.store.SettleAnswer(ctx, itemID)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// ClaimAnswer delegates and never signals: a claim changes no item state, so
// no live view renders a difference.
func (n *notifyingAttentionStore) ClaimAnswer(
	ctx context.Context,
	itemID ItemID,
	answerID AnswerID,
	sessionID string,
) (*AnswerClaimGrant, error) {
	return n.store.ClaimAnswer(ctx, itemID, answerID, sessionID)
}

// ConsumeAnswer delegates and signals on success: the consumption receipt and
// the card's settlement are a board-visible change.
func (n *notifyingAttentionStore) ConsumeAnswer(
	ctx context.Context,
	itemID ItemID,
	answerID AnswerID,
	claimToken string,
) (*AnswerConsumption, error) {
	receipt, err := n.store.ConsumeAnswer(ctx, itemID, answerID, claimToken)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return receipt, nil
}

// AnswerConsumptionFor delegates: a read-only lookup.
func (n *notifyingAttentionStore) AnswerConsumptionFor(
	ctx context.Context,
	itemID ItemID,
) (*AnswerConsumption, error) {
	return n.store.AnswerConsumptionFor(ctx, itemID)
}

// AnswerClaimFor delegates: a read-only lookup, the pointer route's at-most-once
// guard. ⚠️ It is NOT part of AttentionStore (it is the optional
// answerClaimReader), so the decorator must forward it explicitly: production
// wraps the raw store in the notifying and emitting decorators, and a type
// assertion on the outer store succeeds only when every decorator forwards it.
func (n *notifyingAttentionStore) AnswerClaimFor(
	ctx context.Context,
	itemID ItemID,
) (*AnswerClaim, error) {
	reader, ok := n.store.(answerClaimReader)
	if !ok {
		return nil, nil
	}
	return reader.AnswerClaimFor(ctx, itemID)
}

// ReopenAfterFailedDelivery delegates and signals on success: a card returning
// to the answerable set is a board-visible change.
func (n *notifyingAttentionStore) ReopenAfterFailedDelivery(
	ctx context.Context,
	itemID ItemID,
	attemptID string,
	reason string,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	item, err := n.store.ReopenAfterFailedDelivery(
		ctx,
		itemID,
		attemptID,
		reason,
		expectedAnsweredAt,
	)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// MarkSentUnrecorded delegates and signals on success: an answer becoming
// `sent_unrecorded` changes the card's row, so a watching board must see it.
func (n *notifyingAttentionStore) MarkSentUnrecorded(
	ctx context.Context,
	itemID ItemID,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	item, err := n.store.MarkSentUnrecorded(ctx, itemID, expectedAnsweredAt)
	if err != nil {
		return nil, err
	}
	n.notifier.Notify()
	return item, nil
}

// RecordSubmitIntent delegates and never signals: the intent is delivery
// bookkeeping, not item state, so no live view renders a difference.
func (n *notifyingAttentionStore) RecordSubmitIntent(
	ctx context.Context,
	itemID ItemID,
	line string,
	offset int64,
	hasOffset bool,
) error {
	return n.store.RecordSubmitIntent(ctx, itemID, line, offset, hasOffset)
}

// RecordSubmitIntentSession delegates and never signals, like RecordSubmitIntent.
func (n *notifyingAttentionStore) RecordSubmitIntentSession(
	ctx context.Context,
	itemID ItemID,
	line string,
	offset int64,
	hasOffset bool,
	offsetSessionID string,
) error {
	if sessionStore, ok := n.store.(SubmitIntentSessionStore); ok {
		return sessionStore.RecordSubmitIntentSession(
			ctx, itemID, line, offset, hasOffset, offsetSessionID,
		)
	}
	return n.store.RecordSubmitIntent(ctx, itemID, line, offset, hasOffset)
}

// RecordSubmitIntentEnter delegates and never signals, for the same reason
// RecordSubmitIntent does not: it changes no rendered item.
func (n *notifyingAttentionStore) RecordSubmitIntentEnter(
	ctx context.Context,
	itemID ItemID,
	line string,
	offset int64,
	hasOffset bool,
) error {
	return n.store.RecordSubmitIntentEnter(ctx, itemID, line, offset, hasOffset)
}

// SubmitIntent delegates and never signals: it is a read.
func (n *notifyingAttentionStore) SubmitIntent(
	ctx context.Context,
	itemID ItemID,
) (*SubmitIntent, error) {
	return n.store.SubmitIntent(ctx, itemID)
}

// ClearSubmitIntent delegates and never signals, for the same reason
// RecordSubmitIntent does not: it changes no rendered item.
func (n *notifyingAttentionStore) ClearSubmitIntent(ctx context.Context, itemID ItemID) error {
	return n.store.ClearSubmitIntent(ctx, itemID)
}

// RecordTypedLine delegates and never signals: the per-pane typed line is
// delivery bookkeeping, not item state.
func (n *notifyingAttentionStore) RecordTypedLine(
	ctx context.Context,
	pane int,
	line PaneTypedLine,
) error {
	return n.store.RecordTypedLine(ctx, pane, line)
}

// TypedLines delegates and never signals: it is a read.
func (n *notifyingAttentionStore) TypedLines(
	ctx context.Context,
) (map[int]PaneTypedLine, error) {
	return n.store.TypedLines(ctx)
}

// ClearTypedLine delegates and never signals, for the same reason
// RecordTypedLine does not.
func (n *notifyingAttentionStore) ClearTypedLine(ctx context.Context, pane int) error {
	return n.store.ClearTypedLine(ctx, pane)
}

// SweepAnswered delegates and signals ONLY when it closed something.
//
// ⚠️ The conditional is the point, not a micro-optimisation. Every other write
// here signals unconditionally because a caller asked for it; this one runs on a
// ticker, so an unconditional signal would wake every live view to re-read an
// unchanged store once per interval for the life of the process — a permanent
// false alarm that no caller caused.
func (n *notifyingAttentionStore) SweepAnswered(
	ctx context.Context,
	maxAge libtime.Duration,
) (int, error) {
	closed, err := n.store.SweepAnswered(ctx, maxAge)
	if err != nil {
		return 0, err
	}
	if closed > 0 {
		n.notifier.Notify()
	}
	return closed, nil
}

// RenewLive delegates and NEVER signals, on a stricter reasoning than
// SweepAnswered's conditional.
//
// ⚠️ It runs on the same ticker and moves nothing a view renders: a renewal
// writes `expires_at` on an item that is still open and still inside its window,
// so the set of cards and their content are unchanged. Signalling would wake
// every live view to re-read an unchanged store once per interval for the life of
// the process — and unlike the sweep, it would do so on EVERY pass, because a
// renewal happens whenever a defaulted deadline crosses the threshold.
func (n *notifyingAttentionStore) RenewLive(ctx context.Context) (int, error) {
	return n.store.RenewLive(ctx)
}

// AppendWakeEvent delegates and never signals: it is wake bookkeeping, not item
// state, so no live view would render a difference.
func (n *notifyingAttentionStore) AppendWakeEvent(
	ctx context.Context,
	event WakeEvent,
) error {
	return n.store.AppendWakeEvent(ctx, event)
}

// WakeEvents delegates and never signals: it is a read.
func (n *notifyingAttentionStore) WakeEvents(
	ctx context.Context,
	itemID ItemID,
) ([]WakeEvent, error) {
	return n.store.WakeEvents(ctx, itemID)
}

// PruneWakeEvents delegates and never signals: it removes wake bookkeeping, not
// item state.
func (n *notifyingAttentionStore) PruneWakeEvents(
	ctx context.Context,
	now libtime.DateTime,
) (int, error) {
	return n.store.PruneWakeEvents(ctx, now)
}

// WakeDeliveredSince delegates and never signals: it is a read.
func (n *notifyingAttentionStore) WakeDeliveredSince(
	ctx context.Context,
	itemID ItemID,
	managerSession string,
	since libtime.DateTime,
) (bool, error) {
	return n.store.WakeDeliveredSince(ctx, itemID, managerSession, since)
}

// WakeReplayLine delegates and never signals: it is a read.
func (n *notifyingAttentionStore) WakeReplayLine(
	ctx context.Context,
	itemID ItemID,
	managerSession string,
) (string, bool, error) {
	return n.store.WakeReplayLine(ctx, itemID, managerSession)
}

// ReserveWake delegates and never signals: it is wake bookkeeping, not item
// state.
func (n *notifyingAttentionStore) ReserveWake(
	ctx context.Context,
	itemID ItemID,
	managerSession string,
	carrier string,
	stateAtEmission string,
	now libtime.DateTime,
) (bool, error) {
	return n.store.ReserveWake(ctx, itemID, managerSession, carrier, stateAtEmission, now)
}

// ListPendingBySession delegates and never signals: it is a read.
func (n *notifyingAttentionStore) ListPendingBySession(
	ctx context.Context,
	targetSession string,
) (PendingDeliveries, error) {
	return n.store.ListPendingBySession(ctx, targetSession)
}

// PendingDeliveriesFor delegates and never signals: it is a read.
func (n *notifyingAttentionStore) PendingDeliveriesFor(
	ctx context.Context,
	items Items,
) (map[ItemID]*PendingDelivery, error) {
	return n.store.PendingDeliveriesFor(ctx, items)
}

// PendingDeliveryFor delegates and never signals: it is a read.
func (n *notifyingAttentionStore) PendingDeliveryFor(
	ctx context.Context,
	itemID ItemID,
) (*PendingDelivery, error) {
	return n.store.PendingDeliveryFor(ctx, itemID)
}

// SetPendingDeliveryWaiting delegates and signals on success: the pending
// state changed, so a live view re-reads.
func (n *notifyingAttentionStore) SetPendingDeliveryWaiting(
	ctx context.Context,
	itemID ItemID,
	reasonCode PendingReasonCode,
	reason string,
	nextAttemptAt *libtime.DateTime,
) error {
	if err := n.store.SetPendingDeliveryWaiting(
		ctx, itemID, reasonCode, reason, nextAttemptAt,
	); err != nil {
		return err
	}
	n.notifier.Notify()
	return nil
}

// MarkPendingDeliveryDelivered delegates and signals on success.
func (n *notifyingAttentionStore) MarkPendingDeliveryDelivered(
	ctx context.Context,
	itemID ItemID,
) error {
	if err := n.store.MarkPendingDeliveryDelivered(ctx, itemID); err != nil {
		return err
	}
	n.notifier.Notify()
	return nil
}

// MarkPendingDeliveryCancelled delegates and signals on success.
func (n *notifyingAttentionStore) MarkPendingDeliveryCancelled(
	ctx context.Context,
	itemID ItemID,
) error {
	if err := n.store.MarkPendingDeliveryCancelled(ctx, itemID); err != nil {
		return err
	}
	n.notifier.Notify()
	return nil
}

// MarkPendingDeliveryExpired delegates and signals on success.
func (n *notifyingAttentionStore) MarkPendingDeliveryExpired(
	ctx context.Context,
	itemID ItemID,
) error {
	if err := n.store.MarkPendingDeliveryExpired(ctx, itemID); err != nil {
		return err
	}
	n.notifier.Notify()
	return nil
}

// ExpirePendingDeliveries delegates and signals when an entry expired.
func (n *notifyingAttentionStore) ExpirePendingDeliveries(ctx context.Context) (int, error) {
	count, err := n.store.ExpirePendingDeliveries(ctx)
	if err != nil {
		return 0, err
	}
	if count > 0 {
		n.notifier.Notify()
	}
	return count, nil
}

// ReconcileBacklog delegates and signals when it re-armed anything: it is a
// write path for the unconsumed backlog items.
func (n *notifyingAttentionStore) ReconcileBacklog(
	ctx context.Context,
	w io.Writer,
) (int, error) {
	count, err := n.store.ReconcileBacklog(ctx, w)
	if err != nil {
		return 0, err
	}
	if count > 0 {
		n.notifier.Notify()
	}
	return count, nil
}

// ReportBacklog delegates read-only: the report re-arms nothing, so there is
// nothing to signal.
func (n *notifyingAttentionStore) ReportBacklog(
	ctx context.Context,
	w io.Writer,
) (int, error) {
	return n.store.ReportBacklog(ctx, w)
}
