// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// The 2026-12-12 defect, measured on the deployed board: item
// 6365e5cd658b4590df14a880e07cd476 was answered at 12:00:26 and its carrier
// returned `verdict=retry reason="pane 5 composer holds text this delivery did
// not type — no keystroke sent"` at 12:01:17. The card read `state: answered`
// the whole time, because a `message` card is settled to `answered` at Answer
// time and delivery is asynchronous.
//
// SC2 forbids exactly that third state: a card that reads `answered` while its
// answer's last verdict is `retry`. These specs pin the two legal outcomes —
// Waited (held open until the composer clears, then delivered) and Returned
// (back at open with the reason, still answerable) — and pin that neither
// moves attention_lost_answers_total.

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// composerHoldsText is the carrier's own words on the live board.
const composerHoldsText = "pane 5 composer holds text this delivery did not type — no keystroke sent"

// nopHeadless is an arm that never delivers and never resumes: these specs
// exercise the pane carrier only.
type nopHeadless struct{}

func (nopHeadless) DeliverHeadless(context.Context, pkg.Item) pkg.HeadlessDeliveryResult {
	return pkg.HeadlessDeliveryResult{}
}

func (nopHeadless) CanResume(context.Context, string) pkg.ResumeCheck {
	return pkg.ResumeCheck{Reason: "no session-ledger record for this session"}
}

var _ = Describe("an answer whose pane composer holds foreign text", func() {
	var (
		ctx     context.Context
		clock   libtime.CurrentDateTime
		counter *mocks.Metrics
		store   pkg.AttentionStore
		item    pkg.Item
		carrier *recordingCarrier
		job     pkg.AttentionWatcherJob
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		counter = &mocks.Metrics{}
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithLostAnswers(counter),
		)

		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:   pkg.ProducerID("5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			ProducerKind: pkg.ManagerProducerKind,
			LivenessRef:  pkg.LivenessRef("session:5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			DedupKey: pkg.DedupKey(
				"9e9e850c088c594a11c478fab8c8a33365897423090178150d5038f1303f069e",
			),
			InterruptClass:  "pick",
			Payload:         "review: `bborbe/claude-supervisor#1435` — approve it on GitHub and I merge",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "review", Recommended: true},
				{Label: "not now"},
			},
		})
		Expect(err).To(BeNil())
		item = *pushed

		carrier = &recordingCarrier{verdict: pkg.DeliveryRetry, reason: composerHoldsText}
		job = pkg.NewAttentionWatcherJob(store, carrier, nopHeadless{}, time.Hour, clock)
	})

	answerReview := func() pkg.Item {
		answered, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "review"},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		return *answered
	}

	It("holds the card open, never reading answered over an undelivered answer (SC2)", func() {
		answerReview()

		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.AnsweredAt).NotTo(BeNil(), "the answer is recorded")
		Expect(held.State).To(Equal(pkg.OpenState),
			"a message card must be HELD until delivery is observed, not settled answered")

		// The carrier refuses: the composer holds foreign text.
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		after, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report).NotTo(BeNil())
		Expect(report.Status).To(Equal(pkg.RetryingStatus))
		Expect(after.State).NotTo(Equal(pkg.AnsweredState),
			"SC2: no third state — the card may not read answered while the last verdict is retry")
		Expect(after.State).To(Equal(pkg.OpenState), "Waited: still answerable, still visible")
		Expect(counter.LostAnswersTotalCounterIncCallCount()).To(Equal(0))
	})

	It("records no attempt while another delivery types into the session", func() {
		answered := answerReview()
		carrier.verdict = pkg.DeliveryBusy
		carrier.reason = "another delivery is typing into session 5537e816 — no keystroke sent"
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.State).To(Equal(pkg.OpenState))
		Expect(held.AnsweredAt).NotTo(BeNil())
		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report).To(Or(BeNil(), HaveField("Status", pkg.NeverAttemptedStatus)))

		clock.SetNow(libtime.DateTime(
			answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryRetryBackoff + time.Second),
		))
		carrier.verdict = pkg.DeliveryOK
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState))
	})

	It("delivers once the composer clears, and only then reads answered (SC2 Waited)", func() {
		answered := answerReview()
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		// The arm spaces attempts by one retry window; the same window is the bound,
		// and the delivery pass runs BEFORE the bound's reopen, so a composer that
		// cleared by then is delivered rather than returned.
		clock.SetNow(libtime.DateTime(
			answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryRetryBackoff + time.Second),
		))
		carrier.verdict = pkg.DeliveryOK
		carrier.reason = "typed into pane 5 and submitted (Enter attempt 1)"
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		settled, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(settled.State).To(Equal(pkg.AnsweredState),
			"a confirmed delivery is what settles the card")
		Expect(settled.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))
		Expect(counter.LostAnswersTotalCounterIncCallCount()).To(Equal(0))
	})

	It(
		"keeps the active answer past the bound for a busy composer, then delivers once it clears",
		func() {
			answered := answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			clock.SetNow(libtime.DateTime(
				answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
			))
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			held, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(held.State).To(Equal(pkg.OpenState), "stays open and answerable")
			Expect(held.AnsweredAt).NotTo(BeNil(), "the answer is still active past the bound")
			Expect(held.Answer).NotTo(BeNil(), "the answer itself is kept, not only FailedAnswer")
			Expect(held.Answer.Value).To(Equal("review"))
			Expect(held.FailedAnswer).To(BeNil(), "a recoverable blocker does not return the card")

			report, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(report).NotTo(BeNil())
			Expect(report.Reason).To(ContainSubstring("composer holds text"),
				"the blocker's reason is recorded")
			Expect(counter.LostAnswersTotalCounterIncCallCount()).To(Equal(0),
				"attention_lost_answers_total must not count a retrying answer")

			// The composer clears: the next delivery attempt carries the same active
			// answer and settles the card.
			clock.SetNow(libtime.DateTime(
				clock.Now().Time().Add(pkg.AttentionDeliveryRetryBackoff + time.Second),
			))
			carrier.verdict = pkg.DeliveryOK
			carrier.reason = "typed into pane 5 and submitted (Enter attempt 1)"
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			settled, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(settled.State).To(Equal(pkg.AnsweredState),
				"a confirmed delivery is what settles the card")
			Expect(settled.AnswerDelivery).To(Equal(pkg.DeliveredAnswerDelivery))
			Expect(counter.LostAnswersTotalCounterIncCallCount()).To(Equal(0))
		},
	)
})

// SC5: a session that is temporarily unreachable — detached dtach, exited, or
// resumable pane-less — is a RECOVERABLE blocker. The answer stays the ACTIVE
// answer past AttentionDeliveryBound instead of being cleared and re-asked.
var _ = Describe("a failed report naming a recoverable blocker past the bound", func() {
	var (
		ctx     context.Context
		clock   libtime.CurrentDateTime
		counter *mocks.Metrics
		store   pkg.AttentionStore
		item    pkg.Item
		carrier *recordingCarrier
		job     pkg.AttentionWatcherJob
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		counter = &mocks.Metrics{}
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithLostAnswers(counter),
		)

		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:   pkg.ProducerID("5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			ProducerKind: pkg.ManagerProducerKind,
			LivenessRef:  pkg.LivenessRef("session:1da93b8e-1111-2222-3333-444455556666"),
			DedupKey: pkg.DedupKey(
				"1da93b8e1111222233334444555566661da93b8e111122223333444455556666",
			),
			InterruptClass:  "pick",
			Payload:         "review: `bborbe/claude-supervisor#1435` — approve it on GitHub and I merge",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "review", Recommended: true},
				{Label: "not now"},
			},
		})
		Expect(err).To(BeNil())
		item = *pushed

		carrier = &recordingCarrier{verdict: pkg.DeliveryRetry, reason: composerHoldsText}
		job = pkg.NewAttentionWatcherJob(store, carrier, nopHeadless{}, time.Hour, clock)
	})

	It("keeps the active answer when the failure names a detached dtach pane", func() {
		answered, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "review"},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		clock.SetNow(libtime.DateTime(
			answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
		))
		const noPaneReason = "no pane on /dev/ttys096 for session 1da93b8e — and the session cannot be resumed through the headless path"
		_, err = store.RecordAttemptWithReason(
			ctx,
			item.ItemID,
			pkg.AttentionWatcherUndeliverableCarrier,
			pkg.FailedOutcome,
			noPaneReason,
			"",
		)
		Expect(err).To(BeNil())

		Expect(job.DeliverOnce(ctx)).To(Succeed())

		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(held.State).To(Equal(pkg.OpenState), "stays open, not reopened")
		Expect(held.AnsweredAt).NotTo(BeNil(), "the active answer survives the bound")
		Expect(held.Answer).NotTo(BeNil(), "the answer itself is kept")
		Expect(held.Answer.Value).To(Equal("review"))
		Expect(held.FailedAnswer).To(BeNil())

		report, err := store.Delivery(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(report).NotTo(BeNil())
		Expect(report.Reason).To(ContainSubstring("no pane on "))
		Expect(counter.LostAnswersTotalCounterIncCallCount()).To(Equal(0))
	})
})

// The re-answer path, pinned after a review found it stranded. A card parked in
// `awaiting_evidence` explicitly ACCEPTS a re-answer (see answerTransitionAllowed's
// AwaitingEvidenceState arm: "the operator settling it directly"). The hold
// skipped the state write for a deliverable answer, so that re-answer left the
// card in `awaiting_evidence` with its stale claim and deadline: not `open`, so
// no arm delivered it, and the next sweep reopened it and erased the answer.
//
// Red on `59596a485b6314fa7231f018cec1ab58e9529d46` — the head the review ran
// against, where parkForEvidence returned nothing and the state write ran before
// it: `Expected <pkg.State>: awaiting_evidence to equal <pkg.State>: open`. Green
// once parkForEvidence reports whether it parked and the state write follows it.
var _ = Describe("a re-answer to a parked card", func() {
	var (
		ctx   context.Context
		clock libtime.CurrentDateTime
		store pkg.AttentionStore
		item  pkg.Item
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock = libtime.NewCurrentDateTime()
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
		)

		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:   pkg.ProducerID("5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			ProducerKind: pkg.ManagerProducerKind,
			LivenessRef:  pkg.LivenessRef("session:5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			DedupKey: pkg.DedupKey(
				"4b1f0c7d2e8a9c3d5f6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f7081920",
			),
			InterruptClass:  "question",
			Payload:         "did the review land?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		item = *pushed
	})

	It("leaves the parked state instead of stranding the answer", func() {
		// A `done`-class claim parks the card on the artifact it names.
		parked, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{
				Kind:  pkg.TextAnswerKind,
				Value: "done https://github.com/bborbe/attention-controller/pull/546",
			},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		Expect(parked.State).To(Equal(pkg.AwaitingEvidenceState))
		Expect(parked.EvidenceClaims).NotTo(BeEmpty())

		// The operator settles it directly with an answer that claims nothing.
		re, err := store.Answer(
			ctx,
			item.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.TextAnswerKind, Value: "not yet, the review is still open"},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		Expect(re.State).To(Equal(pkg.OpenState), "the answer returns held, not parked")

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.OpenState),
			"HELD, not still parked: the answer must be deliverable")
		Expect(got.AnsweredAt).NotTo(BeNil())
		Expect(got.EvidenceClaims).To(BeEmpty(), "the stale claim is cleared")
		Expect(got.EvidenceDeadline).To(BeNil(), "the stale deadline is cleared")
		Expect(got.Answer.Value).To(Equal("not yet, the review is still open"),
			"the re-answer is the one on the card")
	})
})

// The other half of holdsAnswer, pinned because the review named it as uncovered:
// an answer with NOTHING to carry must settle at once. A hold here would leave
// the card open forever, since no arm would ever look at it.
var _ = Describe("an answer with nothing to carry", func() {
	It("settles immediately instead of waiting for an arm", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock := libtime.NewCurrentDateTime()
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store := pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
		)

		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:   pkg.ProducerID("5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			ProducerKind: pkg.ManagerProducerKind,
			LivenessRef:  pkg.LivenessRef("session:5537e816-a008-4c6a-896e-fb2b3a8d11ea"),
			DedupKey: pkg.DedupKey(
				"7c2e9a1b4d6f80912a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091",
			),
			InterruptClass:  "question",
			Payload:         "a card the operator dismissed from the board",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())

		answered, err := store.Answer(
			ctx,
			pushed.ItemID,
			"attention-board",
			"",
			"",
			&pkg.Answer{Kind: pkg.HiddenAnswerKind},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.State).To(Equal(pkg.AnsweredState),
			"nothing to deliver means nothing to wait for")
		Expect(answered.AnsweredAt).NotTo(BeNil())
	})
})
