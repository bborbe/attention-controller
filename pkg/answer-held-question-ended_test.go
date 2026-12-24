// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// The 2026-12-23 defect, measured on a real card: a board answer to a
// dtach-held session was held by the socket route's safety gate (busy turn,
// then the operator's unsent composer text) and the question ended first. The
// card closed failed_closed, the terminal attempt dropped the refusal reason,
// and the operator was never told the answer did not arrive.
//
// These specs pin the two outcomes: the refusal reason survives on the terminal
// record, and ONE operator notice card names the session, the question in short
// and the refusal, without the answer text. A safe session before the question
// ends still delivers once and raises no notice.

import (
	"context"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

const (
	heldSessionID   = "11111111-2222-4333-8444-555555555555"
	heldBusyReason  = "dtach session 11111111 is session busy (status busy) — no socket write sent"
	heldDraftReason = "dtach session 11111111 composer holds text this delivery did not type — no socket write sent"
	heldQuestion    = "pick — 1. Option A (recommended) · 2. Option B · 3. Option C"
)

// heldQuestionOption is one option label of heldQuestion; it is also the
// answer the operator gave.
const heldQuestionOption = "Option C"

// newHeldStore builds a real store for the held-answer specs.
func newHeldStore(ctx context.Context, clock libtime.CurrentDateTime) pkg.AttentionStore {
	db, err := libboltkv.OpenTemp(ctx)
	Expect(err).To(BeNil())
	DeferCleanup(func() {
		Expect(db.Close()).To(BeNil())
	})
	liveness := &mocks.SessionLivenessChecker{}
	liveness.IsLiveReturns(true)
	return pkg.NewAttentionStore(
		db,
		pkg.NewItemIDGenerator(),
		liveness,
		clock,
		libtime.Duration(15*60*1e9),
	)
}

// pushHeldCard pushes the message pick card the operator answers.
func pushHeldCard(ctx context.Context, store pkg.AttentionStore, dedup string) pkg.Item {
	pushed, err := store.Push(ctx, pkg.PushRequest{
		ProducerID:      pkg.ProducerID(heldSessionID),
		ProducerKind:    pkg.SessionProducerKind,
		ProvenanceClass: pkg.ExplicitProvenanceClass,
		LivenessRef:     pkg.LivenessRef("session:" + heldSessionID),
		DedupKey:        pkg.DedupKey(dedup),
		InterruptClass:  "pick",
		Payload:         heldQuestion,
		AnswerMechanism: pkg.MessageAnswerMechanism,
		Options: pkg.AnswerOptions{
			{Label: "Option A", Recommended: true},
			{Label: "Option B"},
			{Label: heldQuestionOption},
		},
	})
	Expect(err).To(BeNil())
	return *pushed
}

// answerHeldCard answers the card on the board, leaving it held open.
func answerHeldCard(
	ctx context.Context,
	store pkg.AttentionStore,
	item pkg.Item,
	answeredBy string,
	answer pkg.Answer,
) pkg.Item {
	answered, err := store.Answer(
		ctx, item.ItemID, answeredBy, "", "", &answer, nil, nil,
	)
	Expect(err).To(BeNil())
	return *answered
}

// holdBy records the safety-gate refusal that holds the answer: a retried
// attempt record plus the attempt-count reason (the freshest one).
func holdBy(ctx context.Context, store pkg.AttentionStore, item pkg.Item, reason string) {
	_, err := store.RecordAttemptWithReason(
		ctx, item.ItemID, pkg.AttentionWatcherCarrier, pkg.RetriedOutcome, reason, heldSessionID,
	)
	Expect(err).To(BeNil())
	_, err = store.RecordAttemptCount(ctx, item.ItemID, pkg.DeliveryRetry, reason)
	Expect(err).To(BeNil())
}

// undeliveredNotices returns the notice cards on the board.
func undeliveredNotices(ctx context.Context, store pkg.AttentionStore) pkg.Items {
	board, err := store.ReadBoard(ctx)
	Expect(err).To(BeNil())
	var notices pkg.Items
	for _, item := range board {
		if strings.HasPrefix(item.DedupKey.String(), pkg.UndeliveredNoticeDedupPrefix) {
			notices = append(notices, item)
		}
	}
	return notices
}

var _ = Describe("an answer held by the dtach safety gate when its question ends", func() {
	var (
		ctx   context.Context
		clock libtime.CurrentDateTime
		store pkg.AttentionStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		store = newHeldStore(ctx, clock)
	})

	It("keeps the refusal reason and raises one notice when the session is busy", func() {
		item := pushHeldCard(ctx, store, "held-busy-1")
		held := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		Expect(held.State).To(Equal(pkg.OpenState), "the answer is held, not settled")
		holdBy(ctx, store, item, heldBusyReason)

		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.AnswerDelivery).To(Equal(pkg.FailedClosedAnswerDelivery))
		Expect(closed.CloseReason).To(Equal(pkg.NotOpenQuestionCloseReason))

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.FailedStatus))
		Expect(report.Carrier).To(Equal(pkg.QuestionEndedCarrier))
		Expect(report.Reason).To(ContainSubstring(
			"question ended before the answer was delivered (not_open_question)",
		))
		Expect(report.Reason).To(ContainSubstring("last refusal: " + heldBusyReason))

		notices := undeliveredNotices(ctx, store)
		Expect(notices).To(HaveLen(1), "one notice per lost item")
		notice := notices[0]
		Expect(notice.State).To(Equal(pkg.OpenState))
		Expect(notice.AnswerMechanism).To(Equal(pkg.AckAnswerMechanism))
		Expect(notice.InterruptClass).To(Equal(pkg.AckInterruptClass))
		Expect(notice.Payload).To(ContainSubstring("11111111"), "names the asking session")
		Expect(notice.Payload).To(ContainSubstring("Option A"),
			"names the question in short")
		Expect(notice.Payload).To(ContainSubstring(heldBusyReason),
			"names the refusal reason")
		Expect(notice.Payload).To(ContainSubstring("did not arrive"))
	})

	It("keeps the refusal reason and raises one notice when the composer holds text", func() {
		item := pushHeldCard(ctx, store, "held-draft-1")
		held := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		holdBy(ctx, store, item, heldDraftReason)

		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed.AnswerDelivery).To(Equal(pkg.FailedClosedAnswerDelivery))

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Reason).To(ContainSubstring("composer holds text"))
		Expect(report.Reason).To(ContainSubstring("last refusal: " + heldDraftReason))

		notices := undeliveredNotices(ctx, store)
		Expect(notices).To(HaveLen(1))
		Expect(notices[0].Payload).To(ContainSubstring("composer holds text"))
		Expect(notices[0].Context).To(ContainSubstring("composer holds text"))
	})

	It("raises exactly one notice when the close is called twice", func() {
		item := pushHeldCard(ctx, store, "held-twice")
		held := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		holdBy(ctx, store, item, heldBusyReason)

		_, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		_, err = store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		Expect(undeliveredNotices(ctx, store)).To(HaveLen(1),
			"a lost item gets exactly one notice, across retries and restarts")
	})

	It("raises no notice when the answer was delivered by another route", func() {
		item := pushHeldCard(ctx, store, "held-delivered")
		held := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		_, err := store.RecordAttemptWithReason(
			ctx, item.ItemID, pkg.AttentionWatcherCarrier, pkg.DeliveredOutcome,
			"typed through dtach socket and submitted (Enter attempt 1)", heldSessionID,
		)
		Expect(err).To(BeNil())

		got, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState), "a delivered answer is not undelivered")
		Expect(undeliveredNotices(ctx, store)).To(BeEmpty())
	})

	It("raises no notice when the wrapper accepted the answer", func() {
		item := pushHeldCard(ctx, store, "held-accepted")
		held := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		_, err := store.RecordAcceptance(ctx, item.ItemID, "headless", "req-1", "accepted", "")
		Expect(err).To(BeNil())

		got, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState))
		Expect(undeliveredNotices(ctx, store)).To(BeEmpty())
	})

	It("raises no notice for a card with no operator answer", func() {
		item := pushHeldCard(ctx, store, "held-no-operator-answer")
		held := answerHeldCard(ctx, store, item, "supervisor", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		holdBy(ctx, store, item, heldBusyReason)

		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState), "the held card still closes")
		Expect(undeliveredNotices(ctx, store)).To(BeEmpty())
	})

	It("raises no notice for a dismissed card", func() {
		// A hidden answer carries nothing to deliver and settles at once.
		item := pushHeldCard(ctx, store, "held-dismissed")
		answered := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind: pkg.HiddenAnswerKind,
		})
		Expect(answered.State).To(Equal(pkg.AnsweredState),
			"a hidden answer has nothing to deliver and is not held")
		Expect(undeliveredNotices(ctx, store)).To(BeEmpty())

		// A held card the operator hid is dismissed too: it closes without a
		// notice.
		item2 := pushHeldCard(ctx, store, "held-dismissed-hidden")
		held2 := answerHeldCard(ctx, store, item2, "attention-board", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		holdBy(ctx, store, item2, heldBusyReason)
		_, err := store.Hide(ctx, item2.ItemID)
		Expect(err).To(BeNil())

		closed2, err := store.CloseUndeliveredQuestionEnded(
			ctx, item2.ItemID, pkg.NotOpenQuestionCloseReason, held2.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed2.State).To(Equal(pkg.ClosedState))
		Expect(undeliveredNotices(ctx, store)).To(BeEmpty())
	})

	It("never carries the answer text on the notice and never reopens the question", func() {
		item := pushHeldCard(ctx, store, "held-no-answer-text")
		const secretAnswer = "SECRET-ANSWER-TEXT-DO-NOT-LEAK"
		held := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind:  pkg.TextAnswerKind,
			Value: secretAnswer,
		})
		holdBy(ctx, store, item, heldDraftReason)

		closed, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))

		notices := undeliveredNotices(ctx, store)
		Expect(notices).To(HaveLen(1))
		Expect(string(notices[0].Payload)).NotTo(ContainSubstring(secretAnswer),
			"the notice never carries the answer text")
		Expect(string(notices[0].Context)).NotTo(ContainSubstring(secretAnswer),
			"the notice never carries the answer text")

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.ClosedState), "a closed card is never reopened")
	})

	It("does not count the notice as a question of the asking session", func() {
		item := pushHeldCard(ctx, store, "held-census")
		held := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		holdBy(ctx, store, item, heldBusyReason)
		_, err := store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, pkg.NotOpenQuestionCloseReason, held.AnsweredAt,
		)
		Expect(err).To(BeNil())

		notices := undeliveredNotices(ctx, store)
		Expect(notices).To(HaveLen(1))
		notice := notices[0]
		Expect(string(notice.LivenessRef)).NotTo(HavePrefix("session:"),
			"the notice is not attributed to the asking session")
		Expect(notice.ProducerID).NotTo(Equal(pkg.ProducerID(heldSessionID)),
			"the notice is not produced by the asking session")
		Expect(notice.ProducerID).To(Equal(pkg.UndeliveredNoticeProducerID))
	})
})

var _ = Describe("a dtach-gated answer that becomes safe before the question ends", func() {
	It("delivers once and raises no notice", func() {
		ctx := context.Background()
		clock := libtime.NewCurrentDateTime()
		store := newHeldStore(ctx, clock)
		item := pushHeldCard(ctx, store, "safe-before-end")
		held := answerHeldCard(ctx, store, item, "attention-board", pkg.Answer{
			Kind:  pkg.OptionAnswerKind,
			Value: heldQuestionOption,
		})
		Expect(held.State).To(Equal(pkg.OpenState))

		carrier := &recordingCarrier{verdict: pkg.DeliveryRetry, reason: heldBusyReason}
		job := pkg.NewAttentionWatcherJob(store, carrier, nopHeadless{}, time.Hour, clock)

		Expect(job.DeliverOnce(ctx)).To(Succeed())
		heldNow, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(heldNow.State).To(Equal(pkg.OpenState), "still held while the session is busy")

		// The session becomes safe while the question is still open. The waiting
		// entry spaces the next attempt by its backoff, so advance the clock past
		// it.
		clock.SetNow(clock.Now().Add(libtime.Duration(time.Minute)))
		carrier.verdict = pkg.DeliveryOK
		carrier.reason = "typed through dtach socket and submitted (Enter attempt 1)"
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState),
			"a confirmed delivery is what settles the card")
		Expect(settled.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report.Status).To(Equal(pkg.DeliveredStatus))
		Expect(carrier.calls).To(HaveLen(2), "one refused attempt, then one delivery")
		Expect(undeliveredNotices(ctx, store)).To(BeEmpty(),
			"an answer that arrived raises no notice")
	})
})
