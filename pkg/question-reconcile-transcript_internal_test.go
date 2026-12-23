// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type scriptedQuestionEnded struct {
	reason CloseReason
	ended  bool
}

func (s scriptedQuestionEnded) QuestionEnded(_ context.Context, _ Item) (CloseReason, bool) {
	return s.reason, s.ended
}

var _ = Describe("questionReconcileJob transcript arm", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	jobWith := func(store *recordingReconcileStore, checker QuestionEndedChecker) *questionReconcileJob {
		return &questionReconcileJob{
			store:         store,
			questionEnded: checker,
			clock:         libtime.NewCurrentDateTime(),
			interval:      QuestionReconcileDefaultInterval,
			// A long grace proves the transcript arm runs before it: a card just
			// created closes on transcript evidence, not after the record lag window.
			grace: libtime.Duration(60 * 1e9),
		}
	}

	questionCard := func(questionID string) Item {
		return Item{
			ItemID:      "card-1",
			ProducerID:  "session-a",
			State:       OpenState,
			AskTool:     AskUserQuestionTool,
			QuestionID:  questionID,
			LivenessRef: "session:session-a",
		}
	}

	It("closes an open question card with the checker's named reason", func() {
		store := &recordingReconcileStore{board: Items{questionCard("tu-1")}}
		job := jobWith(store, scriptedQuestionEnded{
			reason: QuestionTimedOutCloseReason,
			ended:  true,
		})
		job.cycle(ctx)
		Expect(store.closed["card-1"]).To(Equal(QuestionTimedOutCloseReason))
		Expect(store.closedUndelivered).To(BeEmpty())
	})

	It("closes a held card as undelivered, preserving the answer path", func() {
		answeredAt := libtime.NewCurrentDateTime().Now()
		held := questionCard("tu-1")
		held.AnsweredAt = &answeredAt
		store := &recordingReconcileStore{board: Items{held}}
		job := jobWith(store, scriptedQuestionEnded{
			reason: QuestionCancelledCloseReason,
			ended:  true,
		})
		job.cycle(ctx)
		Expect(store.closedUndelivered["card-1"]).To(Equal(QuestionCancelledCloseReason))
		Expect(store.closed).To(BeEmpty())
	})

	It("leaves a still-open question card open when the checker has no evidence", func() {
		store := &recordingReconcileStore{board: Items{questionCard("")}}
		job := jobWith(store, scriptedQuestionEnded{ended: false})
		job.cycle(ctx)
		Expect(store.closed).To(BeEmpty())
		Expect(store.closedUndelivered).To(BeEmpty())
	})
})
