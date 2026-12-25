// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the close transition for a HELD card whose question provably
// ended before its answer could be delivered. It lives beside
// attention-store-close.go rather than inside attention-store-impl.go because
// that file sits at the repository's 2000-line ceiling.

import (
	"context"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
	"github.com/golang/glog"
)

// QuestionEndedCarrier names the delivery-trail record written when a question
// provably ended before a held card's answer could be delivered.
//
// ⚠️ Distinct from both the watcher's undeliverable carrier and its plain
// carrier on purpose. The undeliverable carrier means the bound ran out while
// the question might still be open (the reopen contract); the plain carrier's
// `failed` is a REFUSE verdict on the answer. This one means the question is
// gone and the answer can never be typed — the terminal shape a closed
// `failed_closed` card carries.
const QuestionEndedCarrier = "watcher:question-ended"

// AnswerQuestionEndedCarrier names the attempt record written when an answer
// arrives for a question that is already over: the board click was refused, so
// the record says the answer was never attempted on the wire.
const AnswerQuestionEndedCarrier = "answer:question-ended"

// UndeliveredNoticeProducerID names the controller's undelivered-answer notice
// cards.
//
// ⚠️ It is deliberately NOT the asking session: the notice is the controller's
// report to the operator, not the session's open question, so the open-card
// census and the supervisor's open-set reader must not attribute it to the
// session the lost answer belonged to.
const UndeliveredNoticeProducerID ProducerID = "attention-controller-undelivered"

// UndeliveredNoticeDedupPrefix prefixes an undelivered notice's dedup key; the
// lost item's id follows it, so one lost answer can only ever raise one notice.
const UndeliveredNoticeDedupPrefix = "answer-undelivered:"

// undeliveredNoticeQuestionLimit bounds the question text the notice names.
const undeliveredNoticeQuestionLimit = 120

// WithTranscriptLineReader attaches the transcript reader the question-ended
// close consults to tell whether the answer already reached the session (its
// rendered line is in the transcript). A transcript that carries the line means
// the answer arrived by another route, so no undelivered notice is raised.
func WithTranscriptLineReader(reader TranscriptReader) AttentionStoreOption {
	return transcriptLineReaderOption{reader: reader}
}

type transcriptLineReaderOption struct {
	reader TranscriptReader
}

func (o transcriptLineReaderOption) applyAttentionStoreOption(store *attentionStore) {
	if store.transcriptLineReader == nil {
		store.transcriptLineReader = o.reader
	}
}

// CloseUndeliveredQuestionEnded closes a HELD card (open with answered_at set)
// whose question provably ended before its answer could be delivered.
//
// ⚠️ It is NOT a reopen and NOT a plain close. The old contract skipped a held
// card on question-ended evidence because "the hold owns that transition" — but
// a question that has provably ended has no menu left to type the answer into,
// so the hold could only retry to the delivery bound and reopen a card nobody
// could ever answer. Measured 2026-12-16 on item 7fb12c2e…: answered on the
// board at 08:19:05Z after the question's approve-by deadline had passed, the
// menu was already gone, and the card reopened as `failed_returned` with the
// operator's selections lost.
//
// It records answer_delivery=failed_closed, preserves the answer fields on the
// closed card, writes a `failed` attempt under QuestionEndedCarrier carrying
// the last safety-gate refusal that held the answer, and raises ONE operator
// notice card for the lost answer (see mintUndeliveredNotice). It is idempotent:
// an already-closed, already-delivered, already-accepted, un-answered, or
// ambiguous (`sent_unrecorded`) card is returned unchanged. expectedAnsweredAt
// is a compare-and-set so a fresher answer is never closed by a stale snapshot.
func (a *attentionStore) CloseUndeliveredQuestionEnded(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	if reason == "" {
		return nil, errors.Wrapf(ctx, validation.Error, "close reason is required")
	}
	if err := reason.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate close reason failed")
	}
	// ⚠️ The cheap read-only precheck runs FIRST. The transcript read (file I/O)
	// and the write transaction (fdatasync) are both pointless when the card is
	// not closeable — and a held card whose delivery attempt is already
	// delivered or accepted stays on the board forever, so the reconciler asks
	// again on every tick. Measured 2026-12-24: the stuck held cards paid a
	// transcript scan and an fdatasync every 15 s, 1.06 s of a 30 s profile
	// (18.4%) in CloseUndeliveredQuestionEnded. A non-closeable card now returns
	// after one short read transaction and opens no write.
	pre, closeable, err := a.questionEndedCandidateRead(ctx, itemID, expectedAnsweredAt)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "close undelivered question-ended card failed")
	}
	if !closeable {
		return pre, nil
	}
	defer a.historyPage.invalidate()
	// ⚠️ The transcript read is file I/O and runs BEFORE the write transaction,
	// never under bbolt's single writer lock. A transcript that already holds
	// the rendered answer line proves the answer arrived by another route.
	reached := a.answerReachedTranscript(pre)
	var result *Item
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, closeable, lastRefusal, err := a.questionEndedCandidate(
			ctx, tx, itemID, expectedAnsweredAt,
		)
		if err != nil {
			return err
		}
		result = item
		if !closeable {
			return nil
		}
		// ⚠️ A transcript that already holds the rendered answer line proves the
		// answer ARRIVED — it was delivered by another route. Closing it
		// failed_closed (or counting it lost) would report a loss that did not
		// happen, so it settles delivered instead.
		if reached {
			return a.settleReachedAnswer(ctx, tx, item, a.currentDateTimeGetter.Now())
		}
		return a.applyQuestionEndedClose(
			ctx, tx, item, reason, QuestionEndedCarrier, lastRefusal,
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "close undelivered question-ended card failed")
	}
	return result, nil
}

// CloseUndeliveredPointerFallback closes a pointer-ready held card after the
// pointer fallback bound, ONLY when no live answer claim and no consumption
// receipt for its current answer generation exists.
//
// ⚠️ The claim and receipt checks run INSIDE the close transaction, so a claim
// already committed before the close is honoured and the card stays open (a
// read-then-close in the reconciler would have closed it failed_closed). It
// does not stop a claim that arrives AFTER this transaction commits —
// ClaimAnswer does not reject a closed card — but that claim finds the card
// closed and no answer left to deliver. It otherwise behaves exactly like
// CloseUndeliveredQuestionEnded.
func (a *attentionStore) CloseUndeliveredPointerFallback(
	ctx context.Context,
	itemID ItemID,
	reason CloseReason,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, error) {
	if reason == "" {
		return nil, errors.Wrapf(ctx, validation.Error, "close reason is required")
	}
	if err := reason.Validate(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "validate close reason failed")
	}
	pre, closeable, err := a.questionEndedCandidateRead(ctx, itemID, expectedAnsweredAt)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "close pointer fallback card failed")
	}
	if !closeable {
		return pre, nil
	}
	defer a.historyPage.invalidate()
	reached := a.answerReachedTranscript(pre)
	var result *Item
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, closeable, lastRefusal, err := a.questionEndedCandidate(
			ctx, tx, itemID, expectedAnsweredAt,
		)
		if err != nil {
			return err
		}
		result = item
		if !closeable {
			return nil
		}
		claimed, err := a.answerClaimedOrConsumed(ctx, tx, item)
		if err != nil {
			return err
		}
		if claimed {
			// The pointer route owns the answer: leave the card open.
			return nil
		}
		if reached {
			return a.settleReachedAnswer(ctx, tx, item, a.currentDateTimeGetter.Now())
		}
		return a.applyQuestionEndedClose(
			ctx, tx, item, reason, QuestionEndedCarrier, lastRefusal,
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "close pointer fallback card failed")
	}
	return result, nil
}

// answerClaimedOrConsumed reports whether the pointer route holds a live answer
// claim on the item's current answer generation or a consumption receipt for it,
// read in the caller's transaction.
func (a *attentionStore) answerClaimedOrConsumed(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
) (bool, error) {
	if item.AnswerID == "" {
		return false, nil
	}
	_, live, err := a.liveAnswerClaim(
		ctx, tx, item.ItemID, item.AnswerID, a.currentDateTimeGetter.Now(),
	)
	if err != nil {
		return false, errors.Wrap(ctx, err, "read answer claim failed")
	}
	if live {
		return true, nil
	}
	_, found, err := a.existingConsumption(ctx, tx, item.ItemID, item.AnswerID)
	if err != nil {
		return false, errors.Wrap(ctx, err, "read answer consumption failed")
	}
	return found, nil
}

// questionEndedCandidateRead answers whether itemID is closeable from one
// short read transaction, so the caller can skip the transcript read and the
// write transaction when it is not.
func (a *attentionStore) questionEndedCandidateRead(
	ctx context.Context,
	itemID ItemID,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, bool, error) {
	var (
		item      *Item
		closeable bool
	)
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		var err error
		item, closeable, _, err = a.questionEndedCandidate(ctx, tx, itemID, expectedAnsweredAt)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return item, closeable, nil
}

// answerReachedTranscript reports whether the session's transcript already
// carries the rendered board-answer line for item. A nil reader answers false
// (no check wired).
func (a *attentionStore) answerReachedTranscript(item *Item) bool {
	if a.transcriptLineReader == nil || item == nil {
		return false
	}
	line, ok := renderedBoardAnswerLine(*item)
	if !ok {
		return false
	}
	sessionID := sessionIDFromRef(string(item.LivenessRef))
	if sessionID == "" {
		sessionID = string(item.ProducerID)
	}
	if sessionID == "" {
		return false
	}
	zero := int64(0)
	// ⚠️ Resolve the transcript path from the cached Paths() snapshot and scan
	// that path: HoldsLine calls Path, which globs every project directory on
	// each call, and the reconciler asks this for every held card every 15 s.
	// A reader that cannot scan a given path (a test fake) falls back to
	// HoldsLine. A missing session in the snapshot costs no glob at all; the
	// snapshot itself re-walks only when the project-directory set moved.
	if scanner, ok := a.transcriptLineReader.(interface {
		HoldsLineAt(path string, line string, since *int64) bool
	}); ok {
		path := a.transcriptLineReader.Paths()[sessionID]
		if path == "" {
			return false
		}
		return scanner.HoldsLineAt(path, line, &zero)
	}
	return a.transcriptLineReader.HoldsLine(sessionID, line, &zero)
}

// renderedBoardAnswerLine renders the exact line the delivery carriers type for
// an item's answer (see paneCarrier.renderLine), so the transcript check looks
// for the same text the carrier would have written.
func renderedBoardAnswerLine(item Item) (string, bool) {
	text, ok := deliveryText(item)
	if !ok {
		return "", false
	}
	delivery := &PaneDelivery{StoreItemID: string(item.ItemID)}
	if IsManagerAnswered(item) {
		delivery.Answerer = ManagerAnswerer
	}
	if item.AnsweredAt != nil {
		delivery.AnswerStamp = item.AnsweredAt.Time().UTC().Format(time.RFC3339)
	}
	return renderBoardAnswerLine(delivery, text, false), true
}

// undeliveredNoticeEligible reports whether a held card closed by the
// question-ended transition should raise an operator notice: it must carry an
// operator's answer that was not a dismissal, the answer must not have reached
// the session by another route, and there must be text to carry.
func undeliveredNoticeEligible(item Item) bool {
	if item.AnsweredAt == nil || !operatorArm(item.AnsweredBy) {
		return false
	}
	if item.AnswerDelivery == DeliveredAnswerDelivery ||
		item.AnswerDelivery == SentUnrecordedAnswerDelivery {
		return false
	}
	if item.HiddenAt != nil {
		return false
	}
	if item.Answer != nil && item.Answer.Kind == HiddenAnswerKind {
		return false
	}
	if _, ok := deliveryText(item); !ok {
		return false
	}
	return true
}

// questionEndedCandidate reads the item and reports whether the
// question-ended close applies to it. A non-closeable item is returned
// unchanged with closeable=false (the idempotent no-op shapes). The last
// safety-gate refusal that held the answer is returned so the terminal record
// and the operator notice can name it.
func (a *attentionStore) questionEndedCandidate(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	expectedAnsweredAt *libtime.DateTime,
) (*Item, bool, string, error) {
	item, err := a.store.Get(ctx, tx, itemID.String())
	if err != nil {
		if isNotFound(err) {
			return nil, false, "", errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
		}
		return nil, false, "", errors.Wrap(ctx, err, "get item failed")
	}
	// Not a held card: an unanswered open card is the reconciler's
	// CloseWithReason path, and a closed card is terminal.
	if item.State != OpenState || item.AnsweredAt == nil {
		return item, false, "", nil
	}
	// Compare-and-set: a fresher answer landed since the snapshot; never close
	// it on the stale answer's evidence.
	if expectedAnsweredAt != nil && !item.AnsweredAt.Time().Equal(expectedAnsweredAt.Time()) {
		return item, false, "", nil
	}
	// Ambiguous: the answer may already be inside the session. Never mark an
	// ambiguous answer as failed. A delivered answer is not undelivered either —
	// another route already recorded that it reached the session.
	if item.AnswerDelivery == SentUnrecordedAnswerDelivery ||
		item.AnswerDelivery == DeliveredAnswerDelivery {
		return item, false, "", nil
	}
	attempt, attemptErr := a.attempts.Get(ctx, tx, itemID.String())
	if attemptErr != nil && !isNotFound(attemptErr) {
		return nil, false, "", errors.Wrap(ctx, attemptErr, "get delivery attempt failed")
	}
	// The answer already reached its consumer (delivered), or is inside the
	// wrapper awaiting release (accepted): there is nothing to mark undelivered.
	if attemptErr == nil && attempt != nil &&
		(attempt.EffectiveOutcome() == DeliveredOutcome || attempt.Accepted != nil) {
		return item, false, "", nil
	}
	return item, true, lastRefusalReason(ctx, tx, a, itemID, attempt, attemptErr), nil
}

// lastRefusalReason returns the last safety-gate refusal that held the answer:
// the attempt-count record's LastReason when present (the delivery arm updates
// it on every retry, so it is the freshest reason), else the attempt record's
// own Reason.
func lastRefusalReason(
	ctx context.Context,
	tx libkv.Tx,
	a *attentionStore,
	itemID ItemID,
	attempt *DeliveryAttempt,
	attemptErr error,
) string {
	if count, countErr := a.attemptCounts.Get(ctx, tx, itemID.String()); countErr == nil &&
		count.LastReason != "" {
		return count.LastReason
	}
	if attemptErr == nil && attempt != nil {
		return attempt.Reason
	}
	return ""
}

// applyQuestionEndedClose performs the close write for a candidate item.
//
// ⚠️ Order matters: State and ClosedAt are set and persisted BEFORE
// countLostAnswer, because that helper returns early while ClosedAt is nil (it
// keys the pending candidate on the close time) — calling it first silently
// recorded no lost-answer candidate. countLostAnswer then runs BEFORE the
// attempt record is written, because its condition is the ABSENCE of a record.
func (a *attentionStore) applyQuestionEndedClose(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	reason CloseReason,
	carrier string,
	lastRefusal string,
) error {
	now := a.currentDateTimeGetter.Now()
	item.AnswerDelivery = FailedClosedAnswerDelivery
	item.CloseReason = reason
	item.State = ClosedState
	item.ClosedAt = &now
	if err := a.putItem(ctx, tx, *item); err != nil {
		return errors.Wrap(ctx, err, "update item failed")
	}
	// ⚠️ This close path bypasses closeItem, so it must cancel the
	// pending-delivery entry itself: a closed card's answer can never be
	// delivered, and a waiting entry would keep it on the board's awaiting
	// section and keep the delivery arm trying.
	if err := a.cancelPendingDelivery(ctx, tx, item.ItemID); err != nil {
		return err
	}
	if err := a.countLostAnswer(ctx, tx, item); err != nil {
		return err
	}
	if err := a.recordQuestionEndedAttempt(
		ctx, tx, item, reason, now, carrier, lastRefusal,
	); err != nil {
		return err
	}
	// The notice rides the same transaction as the close, so a lost answer and
	// its notice can never disagree: a committed close always has its one
	// notice, and a rolled-back close has none. ⚠️ It is called for every
	// question-ended close, not only the eligible ones: an OPEN kept-answer
	// notice is always updated to the final wording (a hidden or dismissed card
	// must not leave "your answer is kept" standing after its card closed); a
	// NEW notice is minted only when the card is eligible (see
	// undeliveredNoticeEligible inside mintUndeliveredNotice).
	if carrier == QuestionEndedCarrier {
		if err := a.mintUndeliveredNotice(ctx, tx, item, reason, lastRefusal, now); err != nil {
			return err
		}
	}
	return nil
}

// recordQuestionEndedAttempt writes the terminal delivery record for a held
// card closed because its question ended.
//
// ⚠️ It overwrites any prior `retried`/`failed` record on purpose: the attempts
// bucket holds ONE record per item, and the reason the card ended is the
// question ending, not the arm's last look at a pane that no longer had a menu.
// The prior refusal is carried in the terminal reason so the operator still
// learns WHY the answer was held (a busy turn, an open menu, a foreign draft)
// when the question ended first. A delivered record never reaches here —
// CloseUndeliveredQuestionEnded returns early for one.
func (a *attentionStore) recordQuestionEndedAttempt(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	reason CloseReason,
	now libtime.DateTime,
	carrier string,
	lastRefusal string,
) error {
	// The count record is written below; the commit hook invalidates the cached
	// count population once this transaction commits.
	a.attemptCountsDirty.Store(true)
	attemptReason := questionEndedAttemptReason(reason, lastRefusal)
	attempt := DeliveryAttempt{
		ItemID:      item.ItemID,
		Carrier:     carrier,
		Outcome:     FailedOutcome,
		AttemptedAt: now,
		Reason:      attemptReason,
	}
	if err := attempt.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate question-ended attempt failed")
	}
	if err := a.attempts.Add(ctx, tx, item.ItemID.String(), attempt); err != nil {
		return errors.Wrap(ctx, err, "add question-ended attempt failed")
	}
	// The reason travels on the attempt-count record too — the fallback the
	// delivery report reads when the attempt record carries none.
	count := DeliveryAttemptCount{ItemID: item.ItemID, LastAttemptedAt: now}
	if existing, getErr := a.attemptCounts.Get(ctx, tx, item.ItemID.String()); getErr == nil {
		count = *existing
	}
	count.LastAttemptedAt = now
	count.LastReason = attemptReason
	if err := a.attemptCounts.Add(ctx, tx, item.ItemID.String(), count); err != nil {
		return errors.Wrap(ctx, err, "add question-ended attempt reason failed")
	}
	glog.V(2).Infof(
		"job=attention-watcher action=close_question_ended item=%s carrier=%s reason=%q",
		item.ItemID,
		carrier,
		attemptReason,
	)
	return nil
}

// questionEndedAttemptReason composes the terminal reason: the question-ended
// cause, plus the last refusal that held the answer when one was recorded.
func questionEndedAttemptReason(reason CloseReason, lastRefusal string) string {
	reasonText := "question ended before the answer was delivered (" + reason.String() + ")"
	refusal := strings.TrimSpace(lastRefusal)
	if refusal == "" ||
		strings.Contains(refusal, "question ended before the answer was delivered") {
		return reasonText
	}
	return reasonText + "; last refusal: " + refusal
}

// mintUndeliveredNotice raises the ONE operator-visible notice card for a lost
// answer inside the close transaction.
//
// The notice is an ack card (it reports and asks nothing), keyed by the lost
// item's id in its dedup key so a lost answer can only ever have one notice,
// across restarts too. It names the asking session, the question in short and
// the last refusal reason, and says the answer did not arrive. It NEVER carries
// the answer text. It is produced by the controller's own non-session producer
// id with an owner liveness ref, so the open-card census does not count it as a
// question of the asking session.
func (a *attentionStore) mintUndeliveredNotice(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	reason CloseReason,
	lastRefusal string,
	now libtime.DateTime,
) error {
	sessionID := sessionIDFromRef(string(item.LivenessRef))
	if sessionID == "" {
		sessionID = string(item.ProducerID)
	}
	request := PushRequest{
		ProducerID:      UndeliveredNoticeProducerID,
		ProducerKind:    CronProducerKind,
		ProvenanceClass: ExplicitProvenanceClass,
		LivenessRef:     LivenessRef("owner:" + UndeliveredNoticeProducerID.String()),
		DedupKey:        DedupKey(UndeliveredNoticeDedupPrefix + item.ItemID.String()),
		InterruptClass:  AckInterruptClass,
		Payload: Payload(
			undeliveredNoticePayload(sessionID, string(item.Payload), lastRefusal),
		),
		Context: ItemContext(undeliveredNoticeContext(
			sessionID, item.ItemID, reason, lastRefusal,
		)),
		AnswerMechanism: AckAnswerMechanism,
		OperatorOnly:    true,
	}
	if err := request.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate undelivered notice request failed")
	}
	if err := a.ensureDedupIndex(ctx, tx); err != nil {
		return err
	}
	if existing, err := a.findOpenByDedupKey(ctx, tx, request); err != nil {
		return errors.Wrap(ctx, err, "check existing undelivered notice failed")
	} else if existing != nil {
		// A kept-answer notice raised earlier in the wait now turns into the
		// final "did not arrive" notice — the same card updated, never a second
		// notice for one lost answer.
		existing.Payload = request.Payload
		existing.Context = request.Context
		if err := a.putItem(ctx, tx, *existing); err != nil {
			return errors.Wrap(ctx, err, "update undelivered notice failed")
		}
		return nil
	}
	// Only a NEW notice is gated on eligibility: an acknowledged kept notice
	// (no open one left) is not re-minted for a hidden/dismissed card, while the
	// open kept notice above is always updated.
	if !undeliveredNoticeEligible(*item) {
		return nil
	}
	notice, err := a.newItem(
		ctx, request, now, OperatorTarget, RoutingReasonOperatorOnlyRequest, nil,
	)
	if err != nil {
		return errors.Wrap(ctx, err, "create undelivered notice failed")
	}
	if err := a.putItem(ctx, tx, *notice); err != nil {
		return errors.Wrap(ctx, err, "add undelivered notice failed")
	}
	glog.V(2).Infof(
		"job=attention-watcher action=undelivered_notice item=%s notice=%s",
		item.ItemID,
		notice.ItemID,
	)
	return nil
}

// undeliveredNoticePayload renders the notice's one-line ask. It names the
// asking session, the question in short and the last refusal, and says the
// answer did not arrive — never the answer text.
func undeliveredNoticePayload(sessionID, question, lastRefusal string) string {
	refusal := strings.TrimSpace(lastRefusal)
	if refusal == "" {
		refusal = "the question ended before delivery"
	}
	return "Answer not delivered — session " + shortID(sessionID) + ": " +
		shortNoticeQuestion(question) + " — your answer did not arrive (" + refusal +
		"); give the answer again if the session still needs it"
}

// undeliveredNoticeContext explains the loss on the notice card: the asking
// session, the close reason and the last refusal. It carries no answer text.
func undeliveredNoticeContext(
	sessionID string,
	itemID ItemID,
	reason CloseReason,
	lastRefusal string,
) string {
	text := "Your answer to item " + itemID.String() + " did not reach session " +
		sessionID + " — its question ended before the answer could be delivered (" +
		reason.String() + "). The card closed undelivered; give the answer again if " +
		"the session still needs it."
	if refusal := strings.TrimSpace(lastRefusal); refusal != "" {
		text += " Last refusal: " + refusal + "."
	}
	return text
}

// shortNoticeQuestion collapses the question to one line and cuts it to
// undeliveredNoticeQuestionLimit runes.
func shortNoticeQuestion(question string) string {
	fields := strings.Fields(question)
	joined := strings.Join(fields, " ")
	runes := []rune(joined)
	if len(runes) > undeliveredNoticeQuestionLimit {
		return string(runes[:undeliveredNoticeQuestionLimit]) + "…"
	}
	return joined
}
