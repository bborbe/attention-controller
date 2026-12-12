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

func (nopHeadless) CanResume(context.Context, string) bool { return false }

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

	It("returns the card to open with the reason past the bound, counter unchanged (SC3)", func() {
		answered := answerReview()
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		clock.SetNow(libtime.DateTime(
			answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
		))
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		returned, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(returned.State).To(Equal(pkg.OpenState), "Returned: back at open")
		Expect(returned.AnsweredAt).To(BeNil(), "the consumed answer is cleared")
		Expect(returned.AnswerDelivery).To(Equal(pkg.FailedReturnedAnswerDelivery))
		Expect(returned.FailedAnswer).NotTo(BeNil())
		Expect(returned.FailedAnswer.Reason).To(ContainSubstring("composer holds text"),
			"the reason is shown to the answerer")

		// The answered sweep must not close a card whose answer was never
		// delivered, and the lost-answer counter must not move for it.
		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(2 * time.Hour)))
		_, err = store.SweepAnswered(ctx, libtime.Duration(time.Hour))
		Expect(err).To(BeNil())

		still, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(still.State).To(Equal(pkg.OpenState), "an undelivered answer is never closed")
		Expect(counter.LostAnswersTotalCounterIncCallCount()).To(Equal(0),
			"attention_lost_answers_total must not count an undeliverable answer")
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
