// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// Specs for the durable pending-delivery inbox: the pending entry commits with
// the answer, a recoverable blocker keeps the active answer past the bound,
// delivery is re-attempted on the blocker's own state change without spending
// the attempt budget, delivery expiry is separate from answer expiry, and the
// failed backlog is reconciled before redelivery.

import (
	"bytes"
	"context"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	bberrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

const pendingSession = "5537e816-a008-4c6a-896e-fb2b3a8d11ea"

var _ = Describe("PendingDelivery", func() {
	var (
		ctx     context.Context
		clock   libtime.CurrentDateTime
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
			ProducerID:      pkg.ProducerID(pendingSession),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
			DedupKey:        pkg.DedupKey("pending-delivery-dedup"),
			InterruptClass:  "pick",
			Payload:         "review the pending delivery spec",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "review", Recommended: true},
				{Label: "not now"},
			},
		})
		Expect(err).To(BeNil())
		item = *pushed
		carrier = &recordingCarrier{verdict: pkg.DeliveryOK}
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

	It(
		"writes the pending-delivery entry in the answer transaction and lists it by session",
		func() {
			answerReview()

			pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(pending).NotTo(BeNil())
			Expect(pending.Status).To(Equal(pkg.PendingWaiting))
			Expect(pending.TargetSession).To(Equal(pendingSession))
			Expect(pending.AnsweredAt).NotTo(BeNil())

			list, err := store.ListPendingBySession(ctx, pendingSession)
			Expect(err).To(BeNil())
			Expect(list).To(HaveLen(1))
			Expect(list[0].ItemID).To(Equal(item.ItemID))
		},
	)

	It("a failed pending-delivery write leaves no answer (atomicity)", func() {
		failing := pkg.NewAttentionStore(
			mustTempDB(ctx),
			pkg.NewItemIDGenerator(),
			liveChecker(),
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithPendingDeliveryWriteHook(func() error {
				return bberrors.New(ctx, "injected pending-delivery write failure")
			}),
		)
		pushed, err := failing.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(pendingSession),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
			DedupKey:        pkg.DedupKey("pending-delivery-atomicity"),
			InterruptClass:  "pick",
			Payload:         "atomicity spec",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "yes", Recommended: true}},
		})
		Expect(err).To(BeNil())

		_, err = failing.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "yes"}, nil, nil,
		)
		Expect(err).NotTo(BeNil())

		stored, err := failing.Get(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.Answer).To(BeNil())
		Expect(stored.AnsweredAt).To(BeNil())
	})

	It("writes no pending-delivery entry for an answer with nothing to deliver", func() {
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.HiddenAnswerKind}, nil, nil,
		)
		Expect(err).To(BeNil())
		pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).To(BeNil())
	})

	Describe("recoverable blockers keep the active answer past the bound", func() {
		type blockerCase struct {
			name       string
			verdict    pkg.DeliveryVerdict
			reason     string
			reasonCode pkg.PendingReasonCode
		}
		cases := []blockerCase{
			{"busy", pkg.DeliveryRetry, composerHoldsText, pkg.PendingReasonComposerBusy},
			{
				"detached",
				pkg.DeliveryRefuse,
				"no pane on /dev/ttys096 for session " + pendingSession,
				pkg.PendingReasonDetached,
			},
			{
				"exited",
				pkg.DeliveryRefuse,
				"has no live process with a tty",
				pkg.PendingReasonSessionExited,
			},
			{
				"wrapper-unreachable",
				pkg.DeliveryRetry,
				"wrapper unreachable",
				pkg.PendingReasonWrapperUnavailable,
			},
		}
		for _, tc := range cases {
			tc := tc
			It("keeps the active answer for a "+tc.name+" blocker", func() {
				carrier.verdict = tc.verdict
				carrier.reason = tc.reason
				answered := answerReview()
				Expect(job.DeliverOnce(ctx)).To(Succeed())

				clock.SetNow(libtime.DateTime(
					answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
				))
				Expect(job.DeliverOnce(ctx)).To(Succeed())

				held, err := store.Get(ctx, item.ItemID)
				Expect(err).To(BeNil())
				Expect(held.State).To(Equal(pkg.OpenState))
				Expect(held.Answer).NotTo(BeNil())
				Expect(held.FailedAnswer).To(BeNil())

				pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
				Expect(err).To(BeNil())
				Expect(pending).NotTo(BeNil())
				Expect(pending.Status).To(Equal(pkg.PendingWaiting))
				Expect(pending.ReasonCode).To(Equal(tc.reasonCode))
			})
		}

		It("keeps the active answer for an operator-held card", func() {
			answered := answerReview()
			_, err := store.RecordAttemptForAnswer(
				ctx, item.ItemID, "menu-arm", pkg.HeldOutcome, "held for manager",
				pendingSession, answered.AnsweredAt,
			)
			Expect(err).To(BeNil())

			clock.SetNow(libtime.DateTime(
				answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
			))
			carrier.verdict = pkg.DeliveryRetry
			carrier.reason = composerHoldsText
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			held, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(held.State).To(Equal(pkg.OpenState))
			Expect(held.Answer).NotTo(BeNil())
			Expect(held.FailedAnswer).To(BeNil())
		})

		It("reopens the card for a non-recoverable failed report (positive control)", func() {
			answered := answerReview()
			_, err := store.RecordAttemptForAnswer(
				ctx, item.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
				pkg.FailedOutcome, "a non-recoverable reason", pendingSession,
				answered.AnsweredAt,
			)
			Expect(err).To(BeNil())
			// A card whose pending entry has left the waiting set (cancelled) is
			// the one the legacy reopen contract still governs.
			Expect(store.MarkPendingDeliveryCancelled(ctx, item.ItemID)).To(BeNil())
			carrier.verdict = pkg.DeliveryRetry
			carrier.reason = composerHoldsText

			clock.SetNow(libtime.DateTime(
				answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
			))
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			reopened, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(reopened.State).To(Equal(pkg.OpenState))
			Expect(reopened.Answer).To(BeNil())
			pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(pending).To(BeNil(), "the reopen removes the pending-delivery entry")
		})

		It("cancels the pending entry when the question-ended close closes the card", func() {
			answered := answerReview()
			closed, err := store.CloseUndeliveredQuestionEnded(
				ctx, item.ItemID, pkg.QuestionClosedCloseReason, answered.AnsweredAt,
			)
			Expect(err).To(BeNil())
			Expect(closed.State).To(Equal(pkg.ClosedState))
			pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(pending).NotTo(BeNil())
			Expect(pending.Status).To(Equal(pkg.PendingCancelled))
		})
	})

	Describe("Wakeup", func() {
		It("does not spend the failure-attempt budget while the blocker holds", func() {
			carrier.verdict = pkg.DeliveryRetry
			carrier.reason = composerHoldsText
			answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			for i := 0; i < 3; i++ {
				clock.SetNow(libtime.DateTime(clock.Now().Time().Add(30 * time.Second)))
				Expect(job.DeliverOnce(ctx)).To(Succeed())
			}
			counts, err := store.DeliveryAttemptCounts(ctx)
			Expect(err).To(BeNil())
			Expect(counts[item.ItemID].Count).To(Equal(0))
		})

		It("delivers when the wake channel drives the Run loop (Wakeup loop)", func() {
			carrier.verdict = pkg.DeliveryRetry
			carrier.reason = composerHoldsText
			answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				_ = job.Run(runCtx)
			}()
			carrier.verdict = pkg.DeliveryOK
			carrier.reason = ""
			clock.SetNow(libtime.DateTime(clock.Now().Time().Add(10 * time.Minute)))
			waker, ok := job.(interface{ Wake() })
			Expect(ok).To(BeTrue())
			waker.Wake()

			Eventually(func() pkg.DeliveryOutcome {
				attempt, err := store.Delivery(ctx, item.ItemID)
				if err != nil || attempt == nil {
					return ""
				}
				return attempt.Outcome
			}, 5*time.Second, 50*time.Millisecond).Should(Equal(pkg.DeliveredOutcome))
		})

		It("escalates the waiting backoff across consecutive waiting verdicts", func() {
			carrier.verdict = pkg.DeliveryRetry
			carrier.reason = "wrapper unreachable for session " + pendingSession
			answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())
			first, err := store.PendingDeliveryFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(first).NotTo(BeNil())
			firstDelay := first.NextAttemptAt.Time().Sub(clock.Now().Time())

			// Drive past the first gate so a second waiting verdict is recorded.
			clock.SetNow(libtime.DateTime(clock.Now().Time().Add(firstDelay + time.Second)))
			Expect(job.DeliverOnce(ctx)).To(Succeed())
			second, err := store.PendingDeliveryFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(second).NotTo(BeNil())
			secondDelay := second.NextAttemptAt.Time().Sub(clock.Now().Time())

			Expect(secondDelay).To(BeNumerically(">", firstDelay),
				"a waiting verdict must escalate the backoff, not stay at the base")
		})
	})

	Describe("RestartDelivery", func() {
		It("delivers the original answer after a controller restart", func() {
			carrier.verdict = pkg.DeliveryRetry
			carrier.reason = composerHoldsText
			answered := answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			// A fresh watcher over the same store models a controller restart.
			carrier.verdict = pkg.DeliveryOK
			carrier.reason = ""
			clock.SetNow(libtime.DateTime(
				answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Minute),
			))
			restarted := pkg.NewAttentionWatcherJob(store, carrier, nopHeadless{}, time.Hour, clock)
			Expect(restarted.DeliverOnce(ctx)).To(Succeed())

			attempt, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(attempt.Outcome).To(Equal(pkg.DeliveredOutcome))
			stored, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(stored.AnsweredAt.Time().Equal(answered.AnsweredAt.Time())).To(BeTrue())
			Expect(stored.Answer).NotTo(BeNil())
			Expect(stored.Answer.Value).To(Equal("review"))
		})
	})

	Describe("ZeroSend", func() {
		It("sends nothing for an ambiguous TTY and keeps the decision", func() {
			carrier.verdict = pkg.DeliveryRefuse
			carrier.reason = "ambiguous or reused tty for session " + pendingSession
			answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			attempts, err := store.DeliveryAttempts(ctx)
			Expect(err).To(BeNil())
			Expect(attempts).NotTo(HaveKey(item.ItemID), "no attempt record for a zero-send case")
			pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(pending.ReasonCode).To(Equal(pkg.PendingReasonTTYAmbiguous))
			stored, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(stored.Answer).NotTo(BeNil())
		})

		It("sends nothing for an unreadable hold state", func() {
			carrier.verdict = pkg.DeliveryRetry
			carrier.reason = "hold unreadable for session " + pendingSession
			answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(pending.ReasonCode).To(Equal(pkg.PendingReasonHoldUnverifiable))
		})

		It("delivers a non-ambiguous live case (positive control)", func() {
			carrier.verdict = pkg.DeliveryOK
			carrier.reason = ""
			answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())
			attempt, err := store.Delivery(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(attempt.Outcome).To(Equal(pkg.DeliveredOutcome))
		})
	})

	Describe("DeliveryExpiry", func() {
		It("keeps an ordinary message pending past the item's expiry", func() {
			carrier.verdict = pkg.DeliveryRetry
			carrier.reason = composerHoldsText
			answerReview()
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			clock.SetNow(libtime.DateTime(clock.Now().Time().Add(48 * time.Hour)))
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			pending, err := store.PendingDeliveryFor(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(pending).NotTo(BeNil())
			Expect(pending.Status).To(Equal(pkg.PendingWaiting))
		})

		It("expires a time-sensitive approval at its validity deadline", func() {
			expiry := clock.Now().Time().Add(time.Hour)
			gate, err := store.Push(ctx, pkg.PushRequest{
				ProducerID:      pkg.ProducerID(pendingSession),
				ProducerKind:    pkg.SessionProducerKind,
				LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
				DedupKey:        "pending-delivery-expiry-gate",
				InterruptClass:  "approve",
				Payload:         "deploy prod?",
				AnswerMechanism: pkg.PermissionAnswerMechanism,
				ExpiresAt:       (*libtime.DateTime)(&expiry),
			})
			Expect(err).To(BeNil())
			_, err = store.Answer(
				ctx, gate.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())

			clock.SetNow(libtime.DateTime(expiry.Add(time.Second)))
			Expect(job.DeliverOnce(ctx)).To(Succeed())

			pending, err := store.PendingDeliveryFor(ctx, gate.ItemID)
			Expect(err).To(BeNil())
			Expect(pending).NotTo(BeNil())
			Expect(pending.Status).To(Equal(pkg.PendingExpiredBeforeDelivery))
			Expect(pending.ReasonCode).To(Equal(pkg.PendingReasonAnswerExpired))
		})
	})

	Describe("BacklogReconcile", func() {
		It("reports each backlog item's disposition and re-arms only the unconsumed one", func() {
			consumed := answerReview()
			_, err := store.RecordAttemptForAnswer(
				ctx, item.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
				pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
				consumed.AnsweredAt,
			)
			Expect(err).To(BeNil())
			// A consumed backlog item: the answer was read by polling, so the
			// item was closed by its producer while the failed record remains.
			_, err = store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())

			other, err := store.Push(ctx, pkg.PushRequest{
				ProducerID:      pkg.ProducerID(pendingSession),
				ProducerKind:    pkg.ManagerProducerKind,
				LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
				DedupKey:        pkg.DedupKey("pending-delivery-backlog"),
				InterruptClass:  "pick",
				Payload:         "backlog item",
				AnswerMechanism: pkg.MessageAnswerMechanism,
				Options:         pkg.AnswerOptions{{Label: "yes", Recommended: true}},
			})
			Expect(err).To(BeNil())
			answeredOther, err := store.Answer(
				ctx, other.ItemID, "attention-board", "", "",
				&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "yes"}, nil, nil,
			)
			Expect(err).To(BeNil())
			_, err = store.RecordAttemptForAnswer(
				ctx, other.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
				pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
				answeredOther.AnsweredAt,
			)
			Expect(err).To(BeNil())

			var report bytes.Buffer
			n, err := store.ReconcileBacklog(ctx, &report)
			Expect(err).To(BeNil())
			Expect(n).To(BeNumerically(">=", 1))
			Expect(
				strings.Contains(report.String(), "item="+item.ItemID.String()+" disposition=skip"),
			).
				To(BeTrue(), "consumed item skipped: %s", report.String())
			Expect(
				strings.Contains(
					report.String(),
					"item="+other.ItemID.String()+" disposition=redeliver",
				),
			).
				To(BeTrue(), "unconsumed item redelivered: %s", report.String())
		})

		// SC8: an answer a session already read by polling is not replayed. The
		// consumed item carries a consumption receipt from claim + consume (its
		// failed attempt record is still in the backlog); the unconsumed one has
		// only the failed record and is re-armed.
		It(
			"skips a backlog item consumed by a poll receipt and re-arms the unconsumed one",
			func() {
				consumed := answerReview()
				_, err := store.RecordAttemptForAnswer(
					ctx, item.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
					pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
					consumed.AnsweredAt,
				)
				Expect(err).To(BeNil())
				claim, err := store.ClaimAnswer(ctx, item.ItemID, consumed.AnswerID, pendingSession)
				Expect(err).To(BeNil())
				receipt, err := store.ConsumeAnswer(
					ctx, item.ItemID, consumed.AnswerID, claim.Claim.ClaimToken,
				)
				Expect(err).To(BeNil())
				Expect(receipt.AnswerID).To(Equal(consumed.AnswerID))

				unconsumed, err := store.Push(ctx, pkg.PushRequest{
					ProducerID:      pkg.ProducerID(pendingSession),
					ProducerKind:    pkg.ManagerProducerKind,
					LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
					DedupKey:        pkg.DedupKey("pending-delivery-backlog-receipt"),
					InterruptClass:  "pick",
					Payload:         "unconsumed backlog item",
					AnswerMechanism: pkg.MessageAnswerMechanism,
					Options:         pkg.AnswerOptions{{Label: "yes", Recommended: true}},
				})
				Expect(err).To(BeNil())
				answeredUnconsumed, err := store.Answer(
					ctx, unconsumed.ItemID, "attention-board", "", "",
					&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "yes"}, nil, nil,
				)
				Expect(err).To(BeNil())
				_, err = store.RecordAttemptForAnswer(
					ctx, unconsumed.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
					pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
					answeredUnconsumed.AnsweredAt,
				)
				Expect(err).To(BeNil())

				var report bytes.Buffer
				_, err = store.ReconcileBacklog(ctx, &report)
				Expect(err).To(BeNil())
				Expect(report.String()).To(ContainSubstring(
					"item=" + item.ItemID.String() + " disposition=skip",
				))
				Expect(report.String()).To(ContainSubstring(
					"item=" + unconsumed.ItemID.String() + " disposition=redeliver",
				))
				pending, err := store.PendingDeliveryFor(ctx, unconsumed.ItemID)
				Expect(err).To(BeNil())
				Expect(pending).NotTo(BeNil())
				Expect(pending.Status).To(Equal(pkg.PendingWaiting),
					"the unconsumed backlog item is re-armed")
			},
		)

		// The read-only report names the same dispositions as the reconcile
		// pass and writes nothing: a waiting entry the reconcile pass would
		// reset (reason session_busy, waiting count 1, a future next attempt)
		// is left exactly as it was, so the operator can read the existing
		// failed backlog before any bulk redelivery.
		It("reports each backlog item's disposition without re-arming the unconsumed one", func() {
			consumed := answerReview()
			_, err := store.RecordAttemptForAnswer(
				ctx, item.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
				pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
				consumed.AnsweredAt,
			)
			Expect(err).To(BeNil())
			_, err = store.Close(ctx, item.ItemID, "attention-board", nil)
			Expect(err).To(BeNil())

			unconsumed, err := store.Push(ctx, pkg.PushRequest{
				ProducerID:      pkg.ProducerID(pendingSession),
				ProducerKind:    pkg.ManagerProducerKind,
				LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
				DedupKey:        pkg.DedupKey("pending-delivery-backlog-report-only"),
				InterruptClass:  "pick",
				Payload:         "report-only backlog item",
				AnswerMechanism: pkg.MessageAnswerMechanism,
				Options:         pkg.AnswerOptions{{Label: "yes", Recommended: true}},
			})
			Expect(err).To(BeNil())
			answeredUnconsumed, err := store.Answer(
				ctx, unconsumed.ItemID, "attention-board", "", "",
				&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "yes"}, nil, nil,
			)
			Expect(err).To(BeNil())
			_, err = store.RecordAttemptForAnswer(
				ctx, unconsumed.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
				pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
				answeredUnconsumed.AnsweredAt,
			)
			Expect(err).To(BeNil())
			next := libtime.DateTime(clock.Now().Time().Add(5 * time.Minute))
			Expect(store.SetPendingDeliveryWaiting(
				ctx, unconsumed.ItemID, pkg.PendingReasonSessionBusy, "busy turn", &next,
			)).To(BeNil())
			before, err := store.PendingDeliveryFor(ctx, unconsumed.ItemID)
			Expect(err).To(BeNil())
			Expect(before).NotTo(BeNil())

			var report bytes.Buffer
			n, err := store.ReportBacklog(ctx, &report)
			Expect(err).To(BeNil())
			Expect(n).To(BeNumerically(">=", 1))
			Expect(report.String()).To(ContainSubstring(
				"item=" + item.ItemID.String() + " disposition=skip",
			))
			Expect(report.String()).To(ContainSubstring(
				"item=" + unconsumed.ItemID.String() + " disposition=redeliver",
			))
			after, err := store.PendingDeliveryFor(ctx, unconsumed.ItemID)
			Expect(err).To(BeNil())
			Expect(after).NotTo(BeNil())
			Expect(*after).To(Equal(*before),
				"the read-only report re-arms nothing: the waiting entry is unchanged")
		})

		// The receipt names ONE answer generation. A receipt for the superseded
		// answer must not mark the revised answer consumed, or the revised answer
		// would be skipped and never delivered.
		It("does not let a receipt for a superseded answer skip the revised answer", func() {
			answered := answerReview()
			_, err := store.RecordAttemptForAnswer(
				ctx, item.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
				pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
				answered.AnsweredAt,
			)
			Expect(err).To(BeNil())
			claim, err := store.ClaimAnswer(ctx, item.ItemID, answered.AnswerID, pendingSession)
			Expect(err).To(BeNil())
			_, err = store.ConsumeAnswer(
				ctx, item.ItemID, answered.AnswerID, claim.Claim.ClaimToken,
			)
			Expect(err).To(BeNil())

			// Reopen and re-answer: a fresh generation with a new answer id.
			_, err = store.ReopenAfterFailedDelivery(
				ctx, item.ItemID, "attempt-1", "delivery failed", answered.AnsweredAt,
			)
			Expect(err).To(BeNil())
			revised, err := store.Answer(
				ctx, item.ItemID, "attention-board", "", "",
				&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "not now"}, nil, nil,
			)
			Expect(err).To(BeNil())
			Expect(revised.AnswerID).NotTo(Equal(answered.AnswerID))
			_, err = store.RecordAttemptForAnswer(
				ctx, item.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
				pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
				revised.AnsweredAt,
			)
			Expect(err).To(BeNil())

			var report bytes.Buffer
			_, err = store.ReconcileBacklog(ctx, &report)
			Expect(err).To(BeNil())
			Expect(report.String()).To(ContainSubstring(
				"item=" + item.ItemID.String() + " disposition=redeliver",
			))
		})

		// A command-approval card consumed by claim/consume settles WITHOUT
		// stamping answer_delivery, so its consumption evidence is the receipt for
		// its current answer id (together with the delivered pending entry). The
		// answer-id keying itself is pinned by the superseded-answer spec above.
		It("skips a consumed command-approval card whose answer_delivery is unset", func() {
			approval, err := store.Push(ctx, pkg.PushRequest{
				ProducerID:      pkg.ProducerID(pendingSession),
				ProducerKind:    pkg.SessionProducerKind,
				LivenessRef:     pkg.LivenessRef("owner:" + pendingSession),
				DedupKey:        pkg.DedupKey(pkg.CommandApprovalDedupPrefix + "backlog-receipt"),
				InterruptClass:  pkg.ApproveInterruptClass,
				Risk:            pkg.ElevatedRisk,
				Payload:         "```\necho hi\n```\n\ncwd: `/tmp`",
				AnswerMechanism: pkg.MessageAnswerMechanism,
				Options: pkg.AnswerOptions{
					{Label: pkg.CommandApprovalApproveLabel, Recommended: true},
					{Label: "no"},
				},
			})
			Expect(err).To(BeNil())
			answered, err := store.Answer(
				ctx, approval.ItemID, "attention-board", "", "",
				&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: pkg.CommandApprovalApproveLabel},
				nil, nil,
			)
			Expect(err).To(BeNil())
			claim, err := store.ClaimAnswer(ctx, approval.ItemID, answered.AnswerID, pendingSession)
			Expect(err).To(BeNil())
			_, err = store.ConsumeAnswer(
				ctx, approval.ItemID, answered.AnswerID, claim.Claim.ClaimToken,
			)
			Expect(err).To(BeNil())
			consumed, err := store.Get(ctx, approval.ItemID)
			Expect(err).To(BeNil())
			Expect(consumed.AnswerDelivery).To(BeEmpty(),
				"a consumed command-approval card never stamps answer_delivery")
			_, err = store.RecordAttemptForAnswer(
				ctx, approval.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
				pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
				answered.AnsweredAt,
			)
			Expect(err).To(BeNil())

			var report bytes.Buffer
			_, err = store.ReconcileBacklog(ctx, &report)
			Expect(err).To(BeNil())
			Expect(report.String()).To(ContainSubstring(
				"item=" + approval.ItemID.String() + " disposition=skip",
			))
		})
	})
})

var _ = Describe("PendingDelivery answer wiring", func() {
	var (
		ctx   context.Context
		clock libtime.CurrentDateTime
		store pkg.AttentionStore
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
			db, pkg.NewItemIDGenerator(), liveness, clock, libtime.Duration(15*60*1e9),
		)
	})

	It("writes no pending entry for a parked answer and a new generation on re-answer", func() {
		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(pendingSession),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
			DedupKey:        pkg.DedupKey("parked-answer-dedup"),
			InterruptClass:  "pick",
			Payload:         "did you finish?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "done — https://github.com/bborbe/attention-controller/pull/719"},
			},
		})
		Expect(err).To(BeNil())
		parked, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: "done — https://github.com/bborbe/attention-controller/pull/719",
			},
			nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(parked.State).To(Equal(pkg.AwaitingEvidenceState))
		pending, err := store.PendingDeliveryFor(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).To(BeNil(), "a parked answer is not deliverable and writes no entry")

		clock.SetNow(libtime.DateTime(clock.Now().Time().Add(time.Minute)))
		reanswered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "not yet"},
			nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(reanswered.AnsweredAt.Time().After(parked.AnsweredAt.Time())).To(BeTrue(),
			"a re-answer of a parked card is a fresh generation")
		pending, err = store.PendingDeliveryFor(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting))
		Expect(pending.AnsweredAt.Time().Equal(reanswered.AnsweredAt.Time())).To(BeTrue())
	})

	It("does not resend a sent_unrecorded answer on the next tick", func() {
		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(pendingSession),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
			DedupKey:        pkg.DedupKey("sent-unrecorded-dedup"),
			InterruptClass:  "pick",
			Payload:         "review?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "review", Recommended: true}},
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "review"}, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.MarkSentUnrecorded(ctx, pushed.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())
		carrier := &recordingCarrier{verdict: pkg.DeliveryOK}
		job := pkg.NewAttentionWatcherJob(store, carrier, nopHeadless{}, time.Hour, clock)
		Expect(job.DeliverOnce(ctx)).To(Succeed())
		Expect(carrier.calls).To(BeEmpty(), "a sent_unrecorded answer is never resent")
	})

	It("returns ErrPendingDeliveryNotWaiting for a missing or terminal entry", func() {
		now := clock.Now()
		err := store.SetPendingDeliveryWaiting(
			ctx, pkg.ItemID("absent-item"), pkg.PendingReasonSessionBusy, "busy", &now,
		)
		Expect(bberrors.Is(err, pkg.ErrPendingDeliveryNotWaiting)).To(BeTrue())
	})

	It("redelivers a decision-only permission item and skips a parked answer", func() {
		gate, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(pendingSession),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
			DedupKey:        "reconcile-decision-only",
			InterruptClass:  "approve",
			Payload:         "deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		answeredGate, err := store.Answer(
			ctx, gate.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptForAnswer(
			ctx, gate.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
			pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
			answeredGate.AnsweredAt,
		)
		Expect(err).To(BeNil())
		// Mark it waiting so the test drives the decision-only classification,
		// not the terminal-pending rule.
		_, err = store.ReopenAfterFailedDelivery(
			ctx, gate.ItemID, "", "no pane on /dev/ttys096", answeredGate.AnsweredAt,
		)
		Expect(err).To(BeNil())
		// Re-answer with a decision-only answer: no Answer object, Decision set.
		reanswered, err := store.Answer(
			ctx, gate.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptForAnswer(
			ctx, gate.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
			pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
			reanswered.AnsweredAt,
		)
		Expect(err).To(BeNil())

		parked, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(pendingSession),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
			DedupKey:        "reconcile-parked-answer",
			InterruptClass:  "pick",
			Payload:         "did you finish?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "done — https://github.com/bborbe/attention-controller/pull/719"},
			},
		})
		Expect(err).To(BeNil())
		answeredParked, err := store.Answer(
			ctx, parked.ItemID, "attention-board", "", "",
			&pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: "done — https://github.com/bborbe/attention-controller/pull/719",
			},
			nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptForAnswer(
			ctx, parked.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
			pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
			answeredParked.AnsweredAt,
		)
		Expect(err).To(BeNil())

		var report bytes.Buffer
		_, err = store.ReconcileBacklog(ctx, &report)
		Expect(err).To(BeNil())
		Expect(report.String()).To(ContainSubstring(
			"item=" + gate.ItemID.String() + " disposition=redeliver",
		))
		Expect(report.String()).To(ContainSubstring(
			"item=" + parked.ItemID.String() + " disposition=skip",
		))
		pendingParked, err := store.PendingDeliveryFor(ctx, parked.ItemID)
		Expect(err).To(BeNil())
		Expect(pendingParked).To(BeNil())
	})

	It("settles a delivered-but-unsettled card past the bound and marks pending delivered", func() {
		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(pendingSession),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
			DedupKey:        pkg.DedupKey("delivered-unsettled-dedup"),
			InterruptClass:  "pick",
			Payload:         "review?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "review", Recommended: true}},
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "review"}, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptForAnswer(
			ctx, pushed.ItemID, pkg.AttentionWatcherCarrier, pkg.DeliveredOutcome,
			"", pendingSession, answered.AnsweredAt,
		)
		Expect(err).To(BeNil())
		clock.SetNow(libtime.DateTime(
			answered.AnsweredAt.Time().Add(pkg.AttentionDeliveryBound + time.Second),
		))
		carrier := &recordingCarrier{verdict: pkg.DeliveryOK}
		job := pkg.NewAttentionWatcherJob(store, carrier, nopHeadless{}, time.Hour, clock)
		Expect(job.DeliverOnce(ctx)).To(Succeed())

		got, err := store.Get(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.AnsweredState),
			"a delivered record settles the card even with a waiting pending entry")
		pending, err := store.PendingDeliveryFor(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingDelivered))
	})

	It("skips a reopened backlog item that carries no current answer", func() {
		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(pendingSession),
			ProducerKind:    pkg.ManagerProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + pendingSession),
			DedupKey:        pkg.DedupKey("reopened-backlog-dedup"),
			InterruptClass:  "pick",
			Payload:         "review?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         pkg.AnswerOptions{{Label: "review", Recommended: true}},
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "review"}, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttemptForAnswer(
			ctx, pushed.ItemID, pkg.AttentionWatcherUndeliverableCarrier,
			pkg.FailedOutcome, "no pane on /dev/ttys096", pendingSession,
			answered.AnsweredAt,
		)
		Expect(err).To(BeNil())
		_, err = store.ReopenAfterFailedDelivery(
			ctx, pushed.ItemID, "", "no pane on /dev/ttys096", answered.AnsweredAt,
		)
		Expect(err).To(BeNil())

		var report bytes.Buffer
		_, err = store.ReconcileBacklog(ctx, &report)
		Expect(err).To(BeNil())
		Expect(report.String()).To(ContainSubstring(
			"item=" + pushed.ItemID.String() + " disposition=skip",
		))
		pending, err := store.PendingDeliveryFor(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).To(BeNil(), "no phantom waiting entry for an answer-less item")
	})
})

var _ = Describe("PendingReasonForVerdict", func() {
	It("maps a pane-less resumable session to session_resuming, not detached", func() {
		Expect(pkg.PendingReasonForVerdict(
			pkg.DeliveryNoPane,
			"session abc12345 is pane-less and its process exited — resumable",
		)).To(Equal(pkg.PendingReasonSessionResuming))
	})

	It("maps a live pane-less session to headless_busy, not detached", func() {
		Expect(pkg.PendingReasonForVerdict(
			pkg.DeliveryNoPane,
			"session abc12345 is pane-less — no pane by construction",
		)).To(Equal(pkg.PendingReasonHeadlessBusy))
	})

	It("maps an ambiguous TTY reason to tty_ambiguous, not session_busy", func() {
		Expect(pkg.PendingReasonForVerdict(
			pkg.DeliveryRefuse,
			"ambiguous or reused tty for session abc12345",
		)).To(Equal(pkg.PendingReasonTTYAmbiguous))
	})

	It("maps a no-pane refusal to detached", func() {
		Expect(pkg.PendingReasonForVerdict(
			pkg.DeliveryRefuse,
			"no pane on WezTerm pane for session abc12345",
		)).To(Equal(pkg.PendingReasonDetached))
	})

	It("maps an operator hold reason to operator_hold", func() {
		Expect(pkg.PendingReasonForVerdict(
			pkg.DeliveryRefuse,
			"operator hold: held for manager (rule=tier-manager)",
		)).To(Equal(pkg.PendingReasonOperatorHold))
	})

	It("maps an exited interactive session to session_exited", func() {
		Expect(pkg.PendingReasonForVerdict(
			pkg.DeliveryRefuse,
			"session abc12345 ended its turn and its process exited — answer not delivered",
		)).To(Equal(pkg.PendingReasonSessionExited))
	})

	It("maps a held report to operator_hold", func() {
		Expect(pkg.PendingReasonForReport(
			&pkg.DeliveryReport{Status: pkg.HeldStatus},
		)).To(Equal(pkg.PendingReasonOperatorHold))
	})

	It(
		"maps a composer draft to composer_busy and an unreachable wrapper to wrapper_unavailable",
		func() {
			Expect(pkg.PendingReasonForReport(&pkg.DeliveryReport{
				Status: pkg.RetryingStatus,
				Reason: "composer holds other text",
			})).To(Equal(pkg.PendingReasonComposerBusy))
			Expect(pkg.PendingReasonForReport(&pkg.DeliveryReport{
				Status: pkg.RetryingStatus,
				Reason: "wrapper unreachable for session abc12345",
			})).To(Equal(pkg.PendingReasonWrapperUnavailable))
		},
	)
})

func mustTempDB(ctx context.Context) libboltkv.DB {
	db, err := libboltkv.OpenTemp(ctx)
	Expect(err).To(BeNil())
	return db
}

func liveChecker() pkg.SessionLivenessChecker {
	liveness := &mocks.SessionLivenessChecker{}
	liveness.IsLiveReturns(true)
	return liveness
}
