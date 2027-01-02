// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// These specs pin the ONE operator-visible notice raised when an answer's
// delivery becomes `sent_unrecorded`: the answer may or may not have reached
// the session, so the operator is told once per card — never per cycle — and
// never given the answer text back.

import (
	"context"
	"strings"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("sent_unrecorded operator notice", func() {
	var (
		ctx   context.Context
		store pkg.AttentionStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	pushQuestion := func(dedupKey pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        dedupKey,
			InterruptClass:  "pick",
			Payload:         "which way?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
			QuestionID:      "tu-1",
			Options:         pkg.AnswerOptions{{Label: "left"}, {Label: "right"}},
		})
		Expect(err).To(BeNil())
		return item
	}

	answerHeld := func(item *pkg.Item) *pkg.Item {
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "left"}, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.AnsweredAt).NotTo(BeNil())
		return answered
	}

	notices := func() pkg.Items {
		items, err := store.Read(ctx)
		Expect(err).To(BeNil())
		found := pkg.Items{}
		for _, item := range items {
			if strings.HasPrefix(item.DedupKey.String(), pkg.SentUnrecordedNoticeDedupPrefix) {
				found = append(found, item)
			}
		}
		return found
	}

	It(
		"raises exactly one operator-visible notice when a delivery becomes sent_unrecorded",
		func() {
			item := pushQuestion("question-1")
			answered := answerHeld(item)

			marked, err := store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
			Expect(err).To(BeNil())
			Expect(marked.AnswerDelivery).To(Equal(pkg.SentUnrecordedAnswerDelivery))

			found := notices()
			Expect(found).To(HaveLen(1))
			notice := found[0]
			Expect(notice.State).To(Equal(pkg.OpenState))
			Expect(notice.AnswerMechanism).To(Equal(pkg.AckAnswerMechanism))
			Expect(notice.DedupKey.String()).To(Equal(
				pkg.SentUnrecordedNoticeDedupPrefix + item.ItemID.String(),
			))
			Expect(notice.Payload.String()).To(ContainSubstring("Answer may not have arrived"))
			Expect(string(notice.Context)).To(ContainSubstring(item.ItemID.String()))
			Expect(notice.Payload.String()).NotTo(ContainSubstring("left"),
				"the notice never carries the answer text")
			Expect(string(notice.Context)).NotTo(ContainSubstring("left"))
		},
	)

	It("raises no second notice on a repeated mark", func() {
		item := pushQuestion("question-2")
		answered := answerHeld(item)

		_, err := store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())
		_, err = store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())

		Expect(notices()).To(HaveLen(1), "one notice per card, never per cycle")
	})

	It("raises no notice when the mark is a no-op (no answer)", func() {
		item := pushQuestion("question-3")

		_, err := store.MarkSentUnrecorded(ctx, item.ItemID, nil)
		Expect(err).To(BeNil())

		Expect(notices()).To(BeEmpty())
	})

	It("raises no notice when the card already delivered", func() {
		item := pushQuestion("question-4")
		answered := answerHeld(item)
		_, err := store.SettleAnswer(ctx, item.ItemID)
		Expect(err).To(BeNil())

		_, err = store.MarkSentUnrecorded(ctx, item.ItemID, answered.AnsweredAt)
		Expect(err).To(BeNil())

		Expect(notices()).To(BeEmpty())
	})
})
