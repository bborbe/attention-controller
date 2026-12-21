// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// The attention item schema's silence 12 added three fields — `options`,
// `context` and `answer` — so that a `message` item is answerable on a surface
// that is not the asker's own tab. These specs cover the rules the schema
// states for them: options are message-only and carry at most one
// recommendation, and the answer's value must match the shape its kind
// describes.
var _ = Describe("Board answers", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var sessionLivenessChecker *mocks.SessionLivenessChecker

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// boltkv, not memorykv, for the same reason the store suite uses it: the
		// answer path's compare-and-set is atomic only because the backend
		// serializes write transactions.
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())

		sessionLivenessChecker = &mocks.SessionLivenessChecker{}
		sessionLivenessChecker.IsLiveReturns(true)

		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			sessionLivenessChecker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			managerTierPermissionStoreOptions()...,
		)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	// messageRequest is a question with options — the class `options` exists for.
	messageRequest := func() pkg.PushRequest {
		return pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "question-1",
			InterruptClass:  "pick",
			Payload:         "Which surface should the answer land on?",
			Context:         "The board is the store's own page, so answering there needs no second tab.",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "the board", Recommended: true},
				{Label: "the tab"},
			},
		}
	}

	Describe("Options and context", func() {
		It("round-trips the options and the context through push and get", func() {
			item, err := store.Push(ctx, messageRequest())
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Options).To(HaveLen(2))
			Expect(got.Options[0].Label).To(Equal("the board"))
			Expect(got.Context).To(Equal(pkg.ItemContext(
				"The board is the store's own page, so answering there needs no second tab.",
			)))
		})

		// Negative control for the spec above: if the store dropped Recommended
		// on the way through, a list of two labels would still pass. The
		// recommendation is the part the board renders differently.
		It("preserves which option is recommended", func() {
			item, err := store.Push(ctx, messageRequest())
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Options[0].Recommended).To(BeTrue())
			Expect(got.Options[1].Recommended).To(BeFalse())
		})

		It("accepts a message item that declares no options", func() {
			request := messageRequest()
			request.Options = nil
			request.Context = ""
			Expect(request.Validate(ctx)).To(BeNil())

			item, err := store.Push(ctx, request)
			Expect(err).To(BeNil())
			Expect(item.Options).To(BeEmpty())
		})

		It("rejects options on a permission item", func() {
			request := messageRequest()
			request.AnswerMechanism = pkg.PermissionAnswerMechanism

			err := request.Validate(ctx)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
		})

		It("rejects options on an ack item", func() {
			request := messageRequest()
			request.AnswerMechanism = pkg.AckAnswerMechanism

			err := request.Validate(ctx)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
		})

		It("rejects two recommended options", func() {
			request := messageRequest()
			request.Options[1].Recommended = true

			err := request.Validate(ctx)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("at most 1 is allowed"))
		})

		It(
			"validates an option list's recommended count against the cardinality it is given",
			func() {
				options := pkg.AnswerOptions{
					{Label: "the board", Recommended: true},
					{Label: "the tab", Recommended: true},
				}

				Expect(
					options.ValidateForCardinality(ctx, pkg.MultipleAnswerCardinality),
				).To(BeNil())

				err := options.ValidateForCardinality(ctx, pkg.SingleAnswerCardinality)
				Expect(err).NotTo(BeNil())
				Expect(errors.Is(err, validation.Error)).To(BeTrue())
				Expect(err.Error()).To(ContainSubstring("at most 1 is allowed"))

				err = options.ValidateForCardinality(ctx, "")
				Expect(err).NotTo(BeNil())
				Expect(errors.Is(err, validation.Error)).To(BeTrue())
			},
		)

		It("accepts two recommended options on a message item declared multiple", func() {
			request := messageRequest()
			request.AnswerCardinality = pkg.MultipleAnswerCardinality
			request.Options[1].Recommended = true

			item, err := store.Push(ctx, request)
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Options).To(HaveLen(2))
			Expect(got.Options[0].Recommended).To(BeTrue())
			Expect(got.Options[1].Recommended).To(BeTrue())
		})

		It("rejects two recommended options on a message item declared single", func() {
			request := messageRequest()
			request.AnswerCardinality = pkg.SingleAnswerCardinality
			request.Options[1].Recommended = true

			_, err := store.Push(ctx, request)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("at most 1 is allowed"))
		})

		It("rejects an option carrying no label", func() {
			request := messageRequest()
			request.Options[1].Label = ""

			err := request.Validate(ctx)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
		})
	})

	Describe("Answer content", func() {
		pushQuestion := func() *pkg.Item {
			item, err := store.Push(ctx, messageRequest())
			Expect(err).To(BeNil())
			return item
		}

		It("stores the chosen option's label", func() {
			item := pushQuestion()

			answered, err := store.Answer(ctx, item.ItemID, "attention-board", "", "", &pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: "the board",
			}, nil, nil)
			Expect(err).To(BeNil())
			Expect(answered.Answer).NotTo(BeNil())
			// ⚠️ HELD, not answered: an option label is something an arm must type
			// into the asking session, so `answered` waits for a confirmed delivery
			// (SettleAnswer). See answer-undeliverable-hold_test.go.
			Expect(answered.State).To(Equal(pkg.OpenState))
			Expect(answered.AnsweredAt).NotTo(BeNil())
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.State).To(Equal(pkg.OpenState))
			Expect(got.Answer.Kind).To(Equal(pkg.OptionAnswerKind))
			Expect(got.Answer.Value).To(Equal("the board"))
		})

		// Negative control: a skip and an option are the same record unless the
		// kind is carried. Answering "skip" must not read back as the option.
		It("stores a skip with no value", func() {
			item := pushQuestion()

			_, err := store.Answer(ctx, item.ItemID, "attention-board", "", "", &pkg.Answer{
				Kind: pkg.SkipAnswerKind,
			}, nil, nil)
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Answer.Kind).To(Equal(pkg.SkipAnswerKind))
			Expect(got.Answer.Value).To(BeEmpty())
		})

		It("stores free text", func() {
			item := pushQuestion()

			_, err := store.Answer(ctx, item.ItemID, "attention-board", "", "", &pkg.Answer{
				Kind:  pkg.TextAnswerKind,
				Value: "neither — put it in the notification core",
			}, nil, nil)
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Answer.Kind).To(Equal(pkg.TextAnswerKind))
			Expect(got.Answer.Value).To(Equal("neither — put it in the notification core"))
		})

		It("leaves the answer absent when the caller omits one", func() {
			item := pushQuestion()

			_, err := store.Answer(ctx, item.ItemID, "telegram", "", "", nil, nil, nil)
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Answer).To(BeNil())
		})

		It("records the route the answer came from", func() {
			item := pushQuestion()

			_, err := store.Answer(ctx, item.ItemID, "attention-watcher", "", pkg.AllowDecision,
				nil, nil, nil, pkg.AnswerRoute{
					RequestID: "req-123",
					Policy:    "routine-tool:Read",
				})
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.RequestID).To(Equal("req-123"))
			Expect(got.Policy).To(Equal("routine-tool:Read"))
		})

		It("leaves the route absent when the caller omits one", func() {
			item := pushQuestion()

			_, err := store.Answer(ctx, item.ItemID, "telegram", "", "", nil, nil, nil)
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.RequestID).To(BeEmpty())
			Expect(got.Policy).To(BeEmpty())
		})

		It("does not erase the route on a second write that carries none", func() {
			// A `permission` item, because the compare-and-set accepts a second
			// answer on that class alone — the relaxation the arm uses to attach
			// the resolver the release path reads.
			request := messageRequest()
			request.AnswerMechanism = pkg.PermissionAnswerMechanism
			request.Options = nil
			item, err := store.Push(ctx, request)
			Expect(err).To(BeNil())

			_, err = store.Answer(ctx, item.ItemID, "attention-watcher", "", pkg.AllowDecision,
				nil, nil, nil, pkg.AnswerRoute{
					RequestID: "req-123",
					Policy:    "routine-tool:Read",
				})
			Expect(err).To(BeNil())

			// The arm that attaches a resolver posts no route. A plain assignment
			// there would blank what the arm that actually decided the gate
			// recorded — the same failure the Decision guard exists to stop.
			_, err = store.Answer(ctx, item.ItemID, "attention-watcher", "session-1", "",
				nil, nil, nil)
			Expect(err).To(BeNil())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.RequestID).To(Equal("req-123"))
			Expect(got.Policy).To(Equal("routine-tool:Read"))
			Expect(got.ResolvedBy).To(Equal("session-1"))
		})

		It("rejects an option answer carrying no value", func() {
			err := (&pkg.Answer{Kind: pkg.OptionAnswerKind}).Validate(ctx)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
		})

		It("rejects a skip carrying a value", func() {
			err := (&pkg.Answer{Kind: pkg.SkipAnswerKind, Value: "the board"}).Validate(ctx)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
		})

		It("rejects an unknown kind", func() {
			err := (&pkg.Answer{Kind: pkg.AnswerKind("bogus"), Value: "x"}).Validate(ctx)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
		})

		It("rejects a second answer to the same item", func() {
			item := pushQuestion()

			_, err := store.Answer(ctx, item.ItemID, "attention-board", "", "", &pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: "the board",
			}, nil, nil)
			Expect(err).To(BeNil())

			_, err = store.Answer(ctx, item.ItemID, "telegram", "", "", &pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: "the tab",
			}, nil, nil)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, pkg.ErrAlreadyAnswered)).To(BeTrue())

			// The loser must not have overwritten the winner's answer.
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Answer.Value).To(Equal("the board"))
		})
	})

	// ⚠️ The brick: a board click on a `permission` card consumed the item, so
	// the arm's own answer — the one carrying `resolved_by`, which is what the
	// release path reads — was refused as already-answered. The operator's click
	// looked like success, the asking session stayed frozen, and the park ran out
	// to its timeout with no path left to answer it.
	//
	// The compare-and-set therefore accepts a second answer on a `permission`
	// item when that answer is an ARM answer, and on no other class.
	Describe("a permission item answered on the board and then by an arm", func() {
		permissionRequest := func() pkg.PushRequest {
			request := messageRequest()
			request.AnswerMechanism = pkg.PermissionAnswerMechanism
			request.Options = nil
			return request
		}

		It("accepts the arm answer that follows the board's", func() {
			item, err := store.Push(ctx, permissionRequest())
			Expect(err).To(BeNil())

			// The board's own POST: `answered_by` is the arm's name, and
			// `resolved_by` is absent because the board has no session of its own
			// to source one from. This is the write that used to brick the gate.
			board, err := store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())
			Expect(board.State).To(Equal(pkg.OpenState))
			Expect(board.AnsweredAt).NotTo(BeNil())
			Expect(board.ResolvedBy).To(BeEmpty())

			// The arm's answer, carrying the resolver the release path reads.
			arm, err := store.Answer(
				ctx,
				item.ItemID,
				"attention-answer.py",
				"session-a",
				pkg.AllowDecision,
				nil,
				nil,
				nil,
			)
			Expect(err).To(BeNil())
			// ⚠️ The arm's write attaches the resolver; it must not relabel who
			// carried the answer. The board's arm stays on the record — the
			// relabel was 40 of the 74 lower-tier-answered rows measured 2026-12-21.
			Expect(arm.AnsweredBy).To(Equal("attention-board"))
			Expect(arm.ResolvedBy).To(Equal("session-a"))

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.ResolvedBy).To(Equal("session-a"))
		})

		It("does not let the arm's write overwrite the operator's verdict", func() {
			item, err := store.Push(ctx, permissionRequest())
			Expect(err).To(BeNil())

			// The operator denies on the board.
			_, err = store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.DenyDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())

			// The arm attaches the resolver and carries NO decision — the field is
			// optional on the request body, so this is a shape the endpoint accepts.
			// It must not erase the denial.
			arm, err := store.Answer(
				ctx, item.ItemID, "attention-answer.py", "session-a", "", nil, nil, nil,
			)
			Expect(err).To(BeNil())
			Expect(arm.ResolvedBy).To(Equal("session-a"))
			Expect(arm.Decision).To(Equal(pkg.DenyDecision))

			// Nor may a later arm write flip it: the verdict on a permission item
			// is the operator's, and the arm's write exists to attach the resolver.
			flipped, err := store.Answer(
				ctx,
				item.ItemID,
				"attention-answer.py",
				"session-b",
				pkg.AllowDecision,
				nil,
				nil,
				nil,
			)
			Expect(err).To(BeNil())
			Expect(flipped.Decision).To(Equal(pkg.DenyDecision))

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Decision).To(Equal(pkg.DenyDecision))
		})

		It("still refuses a second non-arm answer on a permission item", func() {
			item, err := store.Push(ctx, permissionRequest())
			Expect(err).To(BeNil())

			_, err = store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())

			// A second board answer carries no resolver, so it is not the arm
			// answer the relaxation is scoped to.
			_, err = store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.DenyDecision, nil, nil, nil,
			)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, pkg.ErrAlreadyAnswered)).To(BeTrue())

			// The loser must not have overwritten the winner's verdict.
			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Decision).To(Equal(pkg.AllowDecision))
		})

		It("refuses the board's write when the arm answered first", func() {
			item, err := store.Push(ctx, permissionRequest())
			Expect(err).To(BeNil())

			// The arm answers first, carrying the resolver.
			_, err = store.Answer(
				ctx,
				item.ItemID,
				"attention-answer.py",
				"session-a",
				pkg.AllowDecision,
				nil,
				nil,
				nil,
			)
			Expect(err).To(BeNil())

			// The board's later click carries no resolver, so the relaxation does
			// not reach it: it is refused rather than merged, and the operator's
			// verdict is dropped. The two orders are deliberately asymmetric —
			// the arm is the surface that can release the gate, so it wins.
			_, err = store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.DenyDecision, nil, nil, nil,
			)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, pkg.ErrAlreadyAnswered)).To(BeTrue())

			got, err := store.Get(ctx, item.ItemID)
			Expect(err).To(BeNil())
			Expect(got.Decision).To(Equal(pkg.AllowDecision))
			Expect(got.ResolvedBy).To(Equal("session-a"))
		})

		It("keeps first-write-wins on a message item", func() {
			item, err := store.Push(ctx, messageRequest())
			Expect(err).To(BeNil())

			_, err = store.Answer(ctx, item.ItemID, "attention-board", "", "", &pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: "the board",
			}, nil, nil)
			Expect(err).To(BeNil())

			// The second write here carries a resolver and is still refused: the
			// relaxation is scoped to `permission`, so `message` keeps the
			// compare-and-set that stops a duplicate routing to `producer_id`.
			_, err = store.Answer(
				ctx,
				item.ItemID,
				"attention-answer.py",
				"session-a",
				"",
				&pkg.Answer{
					Kind:  pkg.OptionAnswerKind,
					Value: "the tab",
				},
				nil,
				nil,
			)
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, pkg.ErrAlreadyAnswered)).To(BeTrue())
		})
	})
})
