// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// The unanswered-question refusal lives in its own file so the Close suite stays
// readable: the four cases here are one rule — a non-operator arm may not retire
// a live question — plus the two legal paths and the answered path it must not
// disturb.

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("AttentionStore Close on an unanswered question card", func() {
	var ctx context.Context
	var store pkg.AttentionStore
	var db libkv.DB

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		clock := libtime.NewCurrentDateTime()
		sessionLivenessChecker := &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			clock,
			libtime.Duration(15*60*1e9),
		)
	})

	// pushQuestion builds the card the 2026-12-01 incident carried: a `pick`
	// card from a scheduled producer, carrying options, unanswered. `cron` is
	// load-bearing — operatorTier() rates a cron pick below operator, so the
	// operator-tier refusal does not fire and this rule is the only thing
	// standing between the card and an arm's dismissal.
	pushQuestion := func(dedupKey pkg.DedupKey, options ...string) *pkg.Item {
		answerOptions := make(pkg.AnswerOptions, 0, len(options))
		for index, label := range options {
			answerOptions = append(answerOptions, pkg.AnswerOption{
				Label:       label,
				Recommended: index == 0,
			})
		}
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "sweep-gate",
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     "session:sweep-gate",
			DedupKey:        dedupKey,
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "three groups need a decision",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options:         answerOptions,
		})
		Expect(err).To(BeNil())
		return item
	}

	It("refuses a non-operator arm closing an unanswered question card", func() {
		item := pushQuestion("close-obsolete-decide:closer:2026-12-01", "retire", "keep")

		_, err := store.Close(ctx, item.ItemID, "Fleet Manager", nil)

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, pkg.ErrUnansweredQuestionClose)).To(BeTrue())
		stored, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
		Expect(stored.AnsweredAt).To(BeNil())
		Expect(stored.AnsweredBy).To(BeEmpty())
	})

	It("allows an empty arm to withdraw an unanswered question card", func() {
		item := pushQuestion("close-obsolete-decide:closer:2026-12-02", "retire", "keep")

		closed, err := store.Close(ctx, item.ItemID, "", nil)

		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.AnsweredBy).To(BeEmpty())
		Expect(closed.AnsweredAt).To(BeNil())
	})

	It("allows an operator arm to close an unanswered question card", func() {
		item := pushQuestion("close-obsolete-decide:closer:2026-12-03", "retire", "keep")

		closed, err := store.Close(ctx, item.ItemID, "attention-board", nil)

		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.AnsweredBy).To(Equal("attention-board"))
	})

	It("keeps the answer when an answered question card is closed", func() {
		item := pushQuestion("close-obsolete-decide:closer:2026-12-04", "retire", "keep")
		_, err := store.Answer(ctx, item.ItemID, "attention-board", "", "", nil, nil, nil)
		Expect(err).To(BeNil())

		closed, err := store.Close(ctx, item.ItemID, "Fleet Manager", nil)

		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.AnsweredBy).To(Equal("attention-board"))
		Expect(closed.AnsweredAt).NotTo(BeNil())
	})

	// A multi-tab card keeps its choices on the questions, not on the item, and
	// normalizeInterruptClass keeps it a pick for that reason. The guard must see
	// it as a question too, or the same defect survives for that shape.
	It("refuses a non-operator arm closing an unanswered multi-question card", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "sweep-gate",
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     "session:sweep-gate",
			DedupKey:        "decide-tabs:2026-12-06",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "two groups need a decision",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Questions: pkg.Questions{
				{
					Tab:     "Retire",
					Payload: "retire this group?",
					Options: pkg.AnswerOptions{
						{Label: "yes", Recommended: true},
						{Label: "no"},
					},
				},
			},
		})
		Expect(err).To(BeNil())

		_, err = store.Close(ctx, item.ItemID, "Fleet Manager", nil)

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, pkg.ErrUnansweredQuestionClose)).To(BeTrue())
		stored, getErr := store.Get(ctx, item.ItemID)
		Expect(getErr).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
	})

	// The boundary: an option-less card is not a question, so the pre-existing
	// behaviour is untouched — the retract path's `park:` cards carry no options
	// and must keep closing.
	It("allows a non-operator arm to close an unanswered card carrying no options", func() {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "sweep-gate",
			ProducerKind:    pkg.CronProducerKind,
			LivenessRef:     "session:sweep-gate",
			DedupKey:        "park:sweep-gate:2026-12-05",
			InterruptClass:  pkg.PickInterruptClass,
			Payload:         "a progress note with nothing to decide",
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())

		closed, err := store.Close(ctx, item.ItemID, "some-manager", nil)

		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.AnsweredBy).To(Equal("some-manager"))
	})
})
