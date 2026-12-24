// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

// External specs: one AskUserQuestion can produce two answerable cards — a park
// card and a hook card — carrying the same question id, and answering either one
// must close the other as a duplicate of the delivered answer with no delivery
// attempt recorded for it.

import (
	"context"
	stderrors "errors"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("AttentionStore duplicate question cards", func() {
	const (
		sessionID  = "11111111-2222-3333-4444-555555555555"
		questionID = "question-1"
	)

	var ctx context.Context
	var store pkg.AttentionStore
	var db libkv.DB

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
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

	pushCard := func(
		dedupKey string,
		producerKind pkg.ProducerKind,
		questionID string,
	) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    producerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  pkg.PickInterruptClass,
			Risk:            pkg.DecisionRisk,
			Payload:         "Apply three label fixes?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "Apply all"},
				{Label: "Leave unchanged"},
			},
			AskTool:    pkg.AskUserQuestionTool,
			QuestionID: questionID,
		})
		Expect(err).To(BeNil())
		return item
	}

	answerWith := func(itemID pkg.ItemID, value string) *pkg.Item {
		answered, err := store.Answer(
			ctx,
			itemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: value},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		return answered
	}

	answer := func(itemID pkg.ItemID) *pkg.Item {
		return answerWith(itemID, "Apply all")
	}

	answerDuplicate := func(itemID pkg.ItemID, value string) (*pkg.Item, error) {
		return store.Answer(
			ctx,
			itemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: value},
			nil,
			nil,
		)
	}

	// SC1: answering the first card closes the second as a duplicate of the
	// delivered answer, with zero delivery attempts recorded for the second.
	It("closes the hook card as a duplicate when the park card is answered first", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)

		answered := answer(park.ItemID)
		Expect(answered.State).To(Equal(pkg.OpenState),
			"the answered card stays held for delivery")

		closed, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		Expect(closed.ClosedAt).NotTo(BeNil())

		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		_, hasAttempt := attempts[hook.ItemID]
		Expect(hasAttempt).To(BeFalse(),
			"no delivery attempt may be recorded for the duplicate card")
	})

	// SC2: the same holds when the second card is answered first.
	It("closes the park card as a duplicate when the hook card is answered first", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)

		answered := answer(hook.ItemID)
		Expect(answered.State).To(Equal(pkg.OpenState))

		closed, err := store.Get(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		Expect(closed.ClosedAt).NotTo(BeNil())

		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		_, hasAttempt := attempts[park.ItemID]
		Expect(hasAttempt).To(BeFalse(),
			"no delivery attempt may be recorded for the duplicate card")
	})

	It("leaves a card with a different question id open", func() {
		first := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		other := pushCard("another-question", pkg.SessionProducerKind, "another-question-id")

		answer(first.ItemID)

		stored, err := store.Get(ctx, other.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
		Expect(stored.CloseReason).To(BeEmpty())
	})

	It("leaves a card with no question id open", func() {
		first := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		other := pushCard("no-question-id", pkg.SessionProducerKind, "")

		answer(first.ItemID)

		stored, err := store.Get(ctx, other.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.State).To(Equal(pkg.OpenState))
	})

	It("closes every other open card carrying the same question id", func() {
		first := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		second := pushCard("twin-a", pkg.SessionProducerKind, questionID)
		third := pushCard("twin-b", pkg.SessionProducerKind, questionID)

		answer(first.ItemID)

		for _, id := range []pkg.ItemID{second.ItemID, third.ItemID} {
			stored, err := store.Get(ctx, id)
			Expect(err).To(BeNil())
			Expect(stored.State).To(Equal(pkg.ClosedState))
			Expect(stored.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		}
	})

	It("refuses a second answer on the closed duplicate", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)

		answer(park.ItemID)

		_, err := store.Answer(
			ctx,
			hook.ItemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Leave unchanged"},
			nil,
			nil,
		)
		Expect(err).NotTo(BeNil(),
			"the duplicate card is closed, so a second answer never lands or delivers")
	})

	// A recorded answer is never dropped and a question never gets two
	// deliveries: when a twin already holds an answer, that twin keeps it and
	// the newly answered card closes as the duplicate without starting a
	// delivery.
	It("keeps the held hook card's answer and closes the newly answered park card", func() {
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)
		answerWith(hook.ItemID, "Apply all")
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)

		answered, err := answerDuplicate(park.ItemID, "Apply all")
		Expect(err).To(HaveOccurred(),
			"the operator is told the twin's answer is the one that counts")
		Expect(errors.Is(err, pkg.ErrQuestionAnsweredElsewhere)).To(BeTrue())
		var elsewhereErr *pkg.QuestionAnsweredElsewhereError
		Expect(stderrors.As(err, &elsewhereErr)).To(BeTrue())
		Expect(elsewhereErr.Answer).To(Equal("Apply all"))
		Expect(answered).NotTo(BeNil())

		Expect(answered.State).To(Equal(pkg.ClosedState))
		Expect(answered.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		Expect(answered.AnsweredAt).NotTo(BeNil(),
			"the operator's answer stays recorded on the closed duplicate")
		Expect(answered.Answer).NotTo(BeNil())
		Expect(answered.Answer.Value).To(Equal("Apply all"))

		twin, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(twin.State).To(Equal(pkg.OpenState),
			"the held twin keeps the question's answer and stays held for delivery")
		Expect(twin.AnsweredAt).NotTo(BeNil())
		Expect(twin.Answer).NotTo(BeNil())
		Expect(twin.Answer.Value).To(Equal("Apply all"))
		Expect(twin.CloseReason).To(BeEmpty())

		pending, err := store.PendingDeliveryFor(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting))

		duplicatePending, err := store.PendingDeliveryFor(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(duplicatePending).To(BeNil(),
			"the closed duplicate starts no delivery")

		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		_, hasAttempt := attempts[park.ItemID]
		Expect(hasAttempt).To(BeFalse())
	})

	It("keeps the held park card's answer and closes the newly answered hook card", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		answerWith(park.ItemID, "Leave unchanged")
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)

		answered, err := answerDuplicate(hook.ItemID, "Apply all")
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, pkg.ErrQuestionAnsweredElsewhere)).To(BeTrue())
		var elsewhereErr *pkg.QuestionAnsweredElsewhereError
		Expect(stderrors.As(err, &elsewhereErr)).To(BeTrue())
		Expect(elsewhereErr.Answer).To(Equal("Leave unchanged"),
			"the operator is told which answer is used")
		Expect(answered).NotTo(BeNil())

		Expect(answered.State).To(Equal(pkg.ClosedState))
		Expect(answered.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
		Expect(answered.AnsweredAt).NotTo(BeNil())
		Expect(answered.Answer).NotTo(BeNil())
		Expect(answered.Answer.Value).To(Equal("Apply all"),
			"the duplicate's own answer is preserved on its closed card")

		twin, err := store.Get(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(twin.State).To(Equal(pkg.OpenState))
		Expect(twin.AnsweredAt).NotTo(BeNil())
		Expect(twin.Answer).NotTo(BeNil())
		Expect(twin.Answer.Value).To(Equal("Leave unchanged"),
			"the held twin's answer stays the question's answer")

		pending, err := store.PendingDeliveryFor(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting))

		duplicatePending, err := store.PendingDeliveryFor(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(duplicatePending).To(BeNil())

		attempts, err := store.DeliveryAttempts(ctx)
		Expect(err).To(BeNil())
		_, hasAttempt := attempts[hook.ItemID]
		Expect(hasAttempt).To(BeFalse())
	})

	// The park card can be created with an empty question id while the session
	// record lags; binding the id later lets the duplicate close join the two
	// cards.
	It("binds a late question id and then closes the twin", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, "")
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)

		bound, err := store.BindQuestionID(ctx, park.ItemID, questionID)
		Expect(err).To(BeNil())
		Expect(bound).NotTo(BeNil())
		Expect(bound.QuestionID).To(Equal(questionID))

		answer(park.ItemID)

		closed, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
	})

	It("never replaces a question id on a second bind", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, "")
		_, err := store.BindQuestionID(ctx, park.ItemID, questionID)
		Expect(err).To(BeNil())

		second, err := store.BindQuestionID(ctx, park.ItemID, "another-question-id")
		Expect(err).To(BeNil())
		Expect(second).To(BeNil(), "a card that already carries an id is a no-op")

		stored, err := store.Get(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.QuestionID).To(Equal(questionID))
	})

	It("refuses to bind a question id on a closed card", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, "")
		_, err := store.CloseWithReason(ctx, park.ItemID, pkg.QuestionClosedCloseReason)
		Expect(err).To(BeNil())

		bound, err := store.BindQuestionID(ctx, park.ItemID, "another-question-id")
		Expect(err).To(BeNil())
		Expect(bound).To(BeNil())

		stored, err := store.Get(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(stored.QuestionID).To(BeEmpty())
	})

	// A dismissal (hidden answer or hidden_at) carries no answer: it closes
	// nothing, counts for nothing, and is ignored on a twin in both directions.
	dismiss := func(itemID pkg.ItemID) (*pkg.Item, error) {
		return store.Answer(
			ctx,
			itemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.HiddenAnswerKind},
			nil,
			nil,
		)
	}

	It("keeps the twin open when the park card is dismissed first", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)

		_, err := dismiss(park.ItemID)
		Expect(err).To(BeNil())

		openTwin, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(openTwin.State).To(Equal(pkg.OpenState),
			"a dismissal carries no answer and closes no twin")
		Expect(openTwin.CloseReason).To(BeEmpty())

		answered, err := store.Answer(
			ctx,
			hook.ItemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Apply all"},
			nil,
			nil,
		)
		Expect(err).To(BeNil(), "the question is still answerable on the hook card")
		Expect(answered.State).To(Equal(pkg.OpenState))

		pending, err := store.PendingDeliveryFor(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting),
			"the answer is delivered once")

		parkPending, err := store.PendingDeliveryFor(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(parkPending).To(BeNil())

		storedPark, err := store.Get(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(storedPark.State).To(Equal(pkg.AnsweredState),
			"the dismissed card stays as it is")
		Expect(storedPark.CloseReason).To(BeEmpty())
	})

	It("keeps the twin open when the hook card is dismissed first", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)

		_, err := dismiss(hook.ItemID)
		Expect(err).To(BeNil())

		openTwin, err := store.Get(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(openTwin.State).To(Equal(pkg.OpenState))

		answered, err := store.Answer(
			ctx,
			park.ItemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Apply all"},
			nil,
			nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.State).To(Equal(pkg.OpenState))

		pending, err := store.PendingDeliveryFor(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting))

		storedHook, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(storedHook.State).To(Equal(pkg.AnsweredState))
		Expect(storedHook.CloseReason).To(BeEmpty())
	})

	It("accepts a dismissal of the twin after the other card was answered", func() {
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)
		answerWith(hook.ItemID, "Apply all")
		park := pushCard("park:11111111", pkg.CronProducerKind, "")
		_, err := store.BindQuestionID(ctx, park.ItemID, questionID)
		Expect(err).To(BeNil())

		dismissed, err := dismiss(park.ItemID)
		Expect(err).To(BeNil(),
			"a dismissal is not a second answer and must not be refused as answered elsewhere")
		Expect(dismissed.State).To(Equal(pkg.AnsweredState))
		Expect(dismissed.CloseReason).To(BeEmpty())

		twin, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(twin.State).To(Equal(pkg.OpenState))
		Expect(twin.AnsweredAt).NotTo(BeNil())

		pending, err := store.PendingDeliveryFor(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting),
			"the answer is still delivered once")
	})

	It("counts a skip as the question's answer and closes the twin", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)

		answered, err := store.Answer(
			ctx,
			park.ItemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.SkipAnswerKind},
			nil,
			nil,
		)
		Expect(err).To(BeNil(), "a skip is a decline the session should get")
		Expect(answered.State).To(Equal(pkg.OpenState))

		closed, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
	})

	It("ignores a hidden twin when the other card is answered", func() {
		park := pushCard("park:11111111", pkg.CronProducerKind, questionID)
		hook := pushCard("hook-question", pkg.SessionProducerKind, questionID)
		_, err := store.Hide(ctx, hook.ItemID)
		Expect(err).To(BeNil())

		answered, err := store.Answer(
			ctx,
			park.ItemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Apply all"},
			nil,
			nil,
		)
		Expect(err).To(BeNil(),
			"a hidden twin carries no answer and does not refuse the real answer")
		Expect(answered.State).To(Equal(pkg.OpenState))

		twin, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(twin.State).To(Equal(pkg.OpenState),
			"the hidden twin stays as it is")
		Expect(twin.HiddenAt).NotTo(BeNil())
		Expect(twin.CloseReason).To(BeEmpty())

		pending, err := store.PendingDeliveryFor(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(pkg.PendingWaiting))
	})

	// A multi-pick answer (Answer kind option with Values) carries a delivery
	// and counts as the question's answer like a single-pick one.
	pushMultiPickCard := func(dedupKey string, producerKind pkg.ProducerKind) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:        pkg.ProducerID(sessionID),
			ProducerKind:      producerKind,
			ProvenanceClass:   pkg.HookProvenanceClass,
			LivenessRef:       pkg.LivenessRef("session:" + sessionID),
			DedupKey:          pkg.DedupKey(dedupKey),
			InterruptClass:    pkg.PickInterruptClass,
			Risk:              pkg.DecisionRisk,
			Payload:           "Pick colors?",
			AnswerMechanism:   pkg.MessageAnswerMechanism,
			Options:           pkg.AnswerOptions{{Label: "Red"}, {Label: "Green"}, {Label: "Blue"}},
			AskTool:           pkg.AskUserQuestionTool,
			QuestionID:        questionID,
			AnswerCardinality: pkg.MultipleAnswerCardinality,
		})
		Expect(err).To(BeNil())
		return item
	}

	answerValues := func(itemID pkg.ItemID, values []string) (*pkg.Item, error) {
		return store.Answer(
			ctx,
			itemID,
			"operator",
			"",
			"",
			&pkg.Answer{Kind: pkg.OptionAnswerKind, Values: values},
			nil,
			nil,
		)
	}

	It("closes the twin when a multi-pick park card is answered first", func() {
		park := pushMultiPickCard("park:11111111", pkg.CronProducerKind)
		hook := pushMultiPickCard("hook-question", pkg.SessionProducerKind)

		answered, err := answerValues(park.ItemID, []string{"Red", "Blue"})
		Expect(err).To(BeNil())
		Expect(answered.State).To(Equal(pkg.OpenState))

		closed, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))

		pending, err := store.PendingDeliveryFor(ctx, park.ItemID)
		Expect(err).To(BeNil())
		Expect(pending).NotTo(BeNil(), "a multi-pick answer is deliverable")
	})

	It("keeps a held multi-pick twin's answer and names it in the 409", func() {
		hook := pushMultiPickCard("hook-question", pkg.SessionProducerKind)
		_, err := answerValues(hook.ItemID, []string{"Red", "Blue"})
		Expect(err).To(BeNil())
		park := pushMultiPickCard("park:11111111", pkg.CronProducerKind)

		answered, err := answerValues(park.ItemID, []string{"Green"})
		Expect(err).To(HaveOccurred())
		var elsewhereErr *pkg.QuestionAnsweredElsewhereError
		Expect(stderrors.As(err, &elsewhereErr)).To(BeTrue())
		Expect(elsewhereErr.Answer).To(Equal("Red, Blue"),
			"the 409 names the multi-pick answer that is used")
		Expect(answered).NotTo(BeNil())
		Expect(answered.State).To(Equal(pkg.ClosedState))
		Expect(answered.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
	})

	// A multi-question answer (Answers, one per question) carries a delivery and
	// counts as the question's answer like a single-question one.
	pushMultiQuestionCard := func(dedupKey string, producerKind pkg.ProducerKind) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    producerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			DedupKey:        pkg.DedupKey(dedupKey),
			InterruptClass:  pkg.PickInterruptClass,
			Risk:            pkg.DecisionRisk,
			Payload:         "Two questions",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			AskTool:         pkg.AskUserQuestionTool,
			QuestionID:      questionID,
			Questions: pkg.Questions{
				{
					Tab:     "colors",
					Payload: "Pick a color",
					Options: pkg.AnswerOptions{{Label: "Red"}, {Label: "Green"}},
				},
				{
					Tab:     "size",
					Payload: "Pick a size",
					Options: pkg.AnswerOptions{{Label: "S"}, {Label: "M"}},
				},
			},
		})
		Expect(err).To(BeNil())
		return item
	}

	multiQuestionAnswers := pkg.Answers{
		{
			Question: "colors",
			Answer:   pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Red"},
		},
		{
			Question: "size",
			Answer:   pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "M"},
		},
	}

	It("closes the twin when a multi-question park card is answered first", func() {
		park := pushMultiQuestionCard("park:11111111", pkg.CronProducerKind)
		hook := pushMultiQuestionCard("hook-question", pkg.SessionProducerKind)

		answered, err := store.Answer(
			ctx, park.ItemID, "operator", "", "", nil, multiQuestionAnswers, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.State).To(Equal(pkg.OpenState))

		closed, err := store.Get(ctx, hook.ItemID)
		Expect(err).To(BeNil())
		Expect(closed.State).To(Equal(pkg.ClosedState))
		Expect(closed.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
	})

	It("keeps a held multi-question twin's answer and names it in the 409", func() {
		hook := pushMultiQuestionCard("hook-question", pkg.SessionProducerKind)
		_, err := store.Answer(
			ctx, hook.ItemID, "operator", "", "", nil, multiQuestionAnswers, nil,
		)
		Expect(err).To(BeNil())
		park := pushMultiQuestionCard("park:11111111", pkg.CronProducerKind)

		answered, err := store.Answer(
			ctx, park.ItemID, "operator", "", "", nil, multiQuestionAnswers, nil,
		)
		Expect(err).To(HaveOccurred())
		var elsewhereErr *pkg.QuestionAnsweredElsewhereError
		Expect(stderrors.As(err, &elsewhereErr)).To(BeTrue())
		Expect(elsewhereErr.Answer).To(ContainSubstring("Red"),
			"the 409 names the multi-question answer that is used")
		Expect(elsewhereErr.Answer).To(ContainSubstring("M"))
		Expect(answered).NotTo(BeNil())
		Expect(answered.State).To(Equal(pkg.ClosedState))
		Expect(answered.CloseReason).To(Equal(pkg.DuplicateDeliveredCloseReason))
	})
})
