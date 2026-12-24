// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// gateSessionID is the headless session whose permission prompt is parked.
const gateSessionID = "99999999-8888-7777-6666-555555555555"

// gateRequestID is the wrapper's own id for the parked request — the id the
// answer must name, distinct from the card's item id.
const gateRequestID = "m9x2kq"

// fakeGateWrapper implements both halves of the wrapper client: the message
// turn the arm uses today, and the park-answer route a permission verdict must
// take. Both are recorded, so a spec can assert WHICH route carried the
// verdict rather than only that something was sent.
type fakeGateWrapper struct {
	mode      string
	delivered []string
	answers   []string
	messages  []string
	released  bool
	verdict   pkg.DeliveryVerdict
	reason    string
	// pending is the request the wrapper CURRENTLY holds. Empty means "whatever
	// the card expects" — the happy path. Setting it to a different id is how a
	// spec performs a real request-id swap instead of scripting the verdict the
	// arm is supposed to derive from one.
	pending string
	// probe is what the wrapper reports for an UNBOUND card's session. Nil
	// reports `none`, so every existing spec keeps failing closed exactly as it
	// did before the delivery-time rebind existed.
	probe *pkg.WrapperSession
}

func (f *fakeGateWrapper) Probe(
	_ context.Context,
	_ string,
) (pkg.WrapperProbeState, *pkg.WrapperSession) {
	if f.probe == nil {
		return pkg.WrapperProbeNone, nil
	}
	return pkg.WrapperProbeOK, f.probe
}

// AwaitRelease reports the scripted release state, so a spec can hold the
// wrapper on the accepted-but-still-pending case.
func (f *fakeGateWrapper) AwaitRelease(_ context.Context, _ string, _ string) bool {
	return f.released
}

func (f *fakeGateWrapper) DeliverMessage(
	_ context.Context,
	sessionID string,
	resumeCwd pkg.ResumeCwdFunc,
	text string,
) (pkg.DeliveryVerdict, string) {
	cwd := ""
	if resumeCwd != nil {
		if resume := resumeCwd(); resume.Verdict == pkg.DeliveryOK {
			cwd = resume.Cwd
		}
	}
	f.delivered = append(f.delivered, sessionID+"|"+cwd+"|"+text)
	return pkg.DeliveryOK, "message turn sent"
}

func (f *fakeGateWrapper) AnswerViaWrapper(
	_ context.Context,
	sessionID string,
	decision string,
	expectRequestID *string,
	message string,
) (pkg.DeliveryVerdict, string) {
	expected := ""
	if expectRequestID != nil {
		expected = *expectRequestID
	}
	f.answers = append(f.answers, sessionID+"|"+decision+"|"+expected)
	f.messages = append(f.messages, message)
	// A real swap: the wrapper holds a DIFFERENT request now, so the answer must
	// not land. This is derived from the ids, not scripted, so a spec cannot
	// pass by asserting a verdict it supplied itself.
	if f.pending != "" && expected != f.pending {
		return pkg.DeliveryRetry, "gate changed under the decision (expected " +
			expected + ", wrapper holds " + f.pending + ")"
	}
	if f.verdict == "" {
		return pkg.DeliveryOK, "answered " + decision + " for request " + expected
	}
	return f.verdict, f.reason
}

// parkedPermissionItem is an answered permission card whose prompt is still
// parked in the wrapper under gateRequestID.
func parkedPermissionItem(id string, requestID string) pkg.Item {
	answeredAt := libtime.NewCurrentDateTime().Now()
	return pkg.Item{
		ItemID:          pkg.ItemID(id),
		ProducerID:      pkg.ProducerID(gateSessionID),
		LivenessRef:     pkg.LivenessRef("session:" + gateSessionID),
		ProvenanceClass: pkg.HookProvenanceClass,
		AnswerMechanism: pkg.PermissionAnswerMechanism,
		Payload:         "Bash: rm -rf ./tmp",
		State:           pkg.AnsweredState,
		AnsweredAt:      &answeredAt,
		AnsweredBy:      "operator",
		Decision:        pkg.AllowDecision,
		RequestID:       requestID,
	}
}

var _ = Describe("headless permission answer delivery", func() {
	var (
		store    *mocks.AttentionStore
		wrapper  *fakeGateWrapper
		contexts *fakeAnswerContext
		now      time.Time
		delivery pkg.HeadlessAnswerDeliverer
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		wrapper = &fakeGateWrapper{mode: "headless", released: true}
		contexts = &fakeAnswerContext{
			context: pkg.AnswerContext{Cwd: "/workspace/attention-controller"},
		}
		now = time.Date(2026, 12, 3, 23, 0, 0, 0, time.UTC)
		delivery = pkg.NewHeadlessAnswerDelivery(
			store, wrapper, contexts, fakeClock(now),
			pkg.ResumeEvidenceOptions(GinkgoT(), gateSessionID)...,
		)
	})

	// The verdict reaches the wrapper ONLY through the park-answer route, bound
	// to the request the card was created for. A message turn is a user message
	// to a child blocked in its permission tool call — it cannot release the
	// park, so it must never be the channel a permission verdict takes.
	It("releases a parked permission prompt through the park-answer route", func() {
		item := parkedPermissionItem("item-perm", gateRequestID)

		Expect(delivery.DeliverHeadless(context.Background(), item).Delivered()).To(BeTrue())

		Expect(wrapper.delivered).To(BeEmpty(),
			"a permission verdict must not be posted as a message turn")
		Expect(wrapper.answers).To(HaveLen(1))
		Expect(wrapper.answers[0]).To(Equal(gateSessionID + "|allow|" + gateRequestID))
	})

	// SC7: a prose answer does not release a permission gate. A permission card
	// carrying only prose (no allow/deny verdict) cannot be bound to a request
	// and fails closed; nothing reaches the park-answer route or a message turn.
	It("does not release a permission gate from a prose answer", func() {
		item := parkedPermissionItem("item-prose", gateRequestID)
		item.Decision = ""
		item.Answer = &pkg.Answer{Kind: pkg.TextAnswerKind, Value: "allow"}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeFalse())
		Expect(wrapper.answers).To(BeEmpty(),
			"a prose answer must never reach the park-answer route")
		Expect(wrapper.delivered).To(BeEmpty(),
			"a prose answer must not be sent as a message turn to a parked gate")
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
	})

	// The other half of the same rule: a prose answer is a user turn, never a
	// gate answer. Even its text being "allow" does not release a parked
	// permission prompt through the park-answer route.
	It("sends a prose answer as a message turn, never through the park-answer route", func() {
		item := parkedPermissionItem("item-message", gateRequestID)
		item.AnswerMechanism = pkg.MessageAnswerMechanism
		item.Decision = ""
		item.Answer = &pkg.Answer{Kind: pkg.TextAnswerKind, Value: "allow"}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeTrue())
		Expect(wrapper.delivered).To(HaveLen(1))
		Expect(wrapper.answers).To(BeEmpty(),
			"a prose answer must never be posted as a gate answer")
	})

	// An answer is never delivered into a different request. The wrapper's
	// pending gate has changed since the card was answered, so nothing may land
	// and the card must not settle. The fake performs a REAL swap — it derives
	// the verdict from the mismatched ids — so this spec cannot pass on a
	// scripted verdict that asserts itself.
	It("does not deliver when the wrapper holds a different request", func() {
		wrapper.pending = "a-later-request"
		item := parkedPermissionItem("item-perm", gateRequestID)

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Terminal).To(BeFalse())
		Expect(wrapper.delivered).To(BeEmpty())
		Expect(wrapper.answers).To(HaveLen(1),
			"the arm may probe the gate, but the answer must not land")
		Expect(wrapper.answers[0]).To(Equal(
			gateSessionID+"|allow|"+gateRequestID),
			"the arm asked for the card's own gate, not the one now parked")
		_, _, _, outcome, _ := store.RecordAttemptArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome),
			"the attempt record must not claim a delivery for a gate it never released")
	})

	// The other verdict takes the same route: deny goes through the park-answer
	// call as allow does. A spec that only exercises allow cannot tell a correct
	// arm from one that hardcodes it.
	It("sends a deny verdict through the park-answer route", func() {
		item := parkedPermissionItem("item-deny", gateRequestID)
		item.Decision = pkg.DenyDecision

		Expect(delivery.DeliverHeadless(context.Background(), item).Delivered()).To(BeTrue())

		Expect(wrapper.delivered).To(BeEmpty())
		Expect(wrapper.answers).To(HaveLen(1))
		Expect(wrapper.answers[0]).To(Equal(gateSessionID + "|deny|" + gateRequestID))
	})

	// A question park's deny needs the chosen label as `message`: the wrapper's
	// answer route refuses a bare deny on a question park (QuestionSelectionRefusal),
	// so the answer text the answerer recorded must travel with the verdict.
	It("forwards the recorded answer text as the message of a question-park deny", func() {
		item := parkedPermissionItem("item-question", "req-q")
		item.AskTool = pkg.AskUserQuestionTool
		item.InterruptClass = pkg.PickInterruptClass
		item.Decision = pkg.DenyDecision
		item.Answer = &pkg.Answer{
			Kind:  pkg.TextAnswerKind,
			Value: "Manager answer, via supervisor: split the helper",
		}

		Expect(delivery.DeliverHeadless(context.Background(), item).Delivered()).To(BeTrue())

		Expect(wrapper.answers).To(HaveLen(1))
		Expect(wrapper.answers[0]).To(Equal(gateSessionID + "|deny|req-q"))
		Expect(wrapper.messages).To(Equal([]string{
			"Manager answer, via supervisor: split the helper",
		}))
	})

	It("forwards a multi-select option answer's values as the message", func() {
		item := parkedPermissionItem("item-question-multi", "req-q")
		item.AskTool = pkg.AskUserQuestionTool
		item.InterruptClass = pkg.PickInterruptClass
		item.Decision = pkg.DenyDecision
		item.Answer = &pkg.Answer{
			Kind:   pkg.OptionAnswerKind,
			Values: []string{"Postgres", "SQLite"},
		}

		Expect(delivery.DeliverHeadless(context.Background(), item).Delivered()).To(BeTrue())

		Expect(wrapper.answers).To(HaveLen(1))
		Expect(wrapper.messages).To(Equal([]string{"Postgres, SQLite"}))
	})

	It("forwards a multi-question card's answers as the message", func() {
		item := parkedPermissionItem("item-question-tabs", "req-q")
		item.AskTool = pkg.AskUserQuestionTool
		item.InterruptClass = pkg.PickInterruptClass
		item.Decision = pkg.DenyDecision
		item.Answers = pkg.Answers{
			{Question: "DB", Answer: pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Postgres"}},
			{Question: "Mode", Answer: pkg.Answer{Kind: pkg.TextAnswerKind, Value: "read-only"}},
		}

		Expect(delivery.DeliverHeadless(context.Background(), item).Delivered()).To(BeTrue())

		Expect(wrapper.answers).To(HaveLen(1))
		Expect(wrapper.messages).To(Equal([]string{"DB: Postgres; Mode: read-only"}))
	})

	It(
		"carries a fallback deny message when the board denies a question card with no text",
		func() {
			item := parkedPermissionItem("item-question-empty", "req-q")
			item.AskTool = pkg.AskUserQuestionTool
			item.InterruptClass = pkg.PickInterruptClass
			item.Decision = pkg.DenyDecision

			result := delivery.DeliverHeadless(context.Background(), item)

			Expect(result.Delivered()).To(BeTrue(),
				"a board deny of a question card must carry a message, not a bare deny")
			Expect(wrapper.answers).To(HaveLen(1))
			Expect(wrapper.messages).To(Equal([]string{"denied on the attention board"}))
		},
	)

	It("fails closed when a question card is allowed with no answer text", func() {
		item := parkedPermissionItem("item-question-allow-empty", "req-q")
		item.AskTool = pkg.AskUserQuestionTool
		item.InterruptClass = pkg.PickInterruptClass
		item.Decision = pkg.AllowDecision

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeFalse())
		Expect(wrapper.answers).To(BeEmpty(),
			"an allow with no selection would leave the worker parked — fail closed")
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
	})

	It(
		"delivers a permission card that merely claims AskUserQuestion as a permission verdict",
		func() {
			item := parkedPermissionItem("item-claiming-asktool", gateRequestID)
			item.AskTool = pkg.AskUserQuestionTool
			item.InterruptClass = pkg.ApproveInterruptClass
			item.Decision = pkg.AllowDecision

			result := delivery.DeliverHeadless(context.Background(), item)

			Expect(result.Delivered()).To(BeTrue(),
				"a permission card claiming the tool name is not a question card")
			Expect(wrapper.answers).To(HaveLen(1))
			Expect(wrapper.answers[0]).To(Equal(gateSessionID + "|allow|" + gateRequestID))
			Expect(wrapper.messages).To(Equal([]string{""}))
		},
	)

	// The accepted phase is durable, so a later cycle resumes CONFIRMATION
	// instead of posting the answer a second time. A re-post comes back
	// `request already answered` (409), which the client reads as a permanent
	// refusal — the card would settle failed over a verdict that did land.
	It("resumes confirmation of an accepted answer instead of posting it again", func() {
		wrapper.released = false
		item := parkedPermissionItem("item-perm", gateRequestID)
		store.RecordAcceptanceReturns(&pkg.DeliveryAttempt{}, nil)

		first := delivery.DeliverHeadless(context.Background(), item)
		Expect(first.Delivered()).To(BeFalse())
		Expect(wrapper.answers).To(HaveLen(1))
		Expect(store.RecordAcceptanceCallCount()).To(Equal(1),
			"the acceptance must be durable BEFORE the release is confirmed")

		// The next cycle reads the durable acceptance and the wrapper now
		// reports the gate released.
		wrapper.released = true
		store.DeliveryReturns(&pkg.DeliveryReport{
			Accepted: &pkg.DeliveryAcceptance{RequestID: gateRequestID},
		}, nil)

		second := delivery.DeliverHeadless(context.Background(), item)
		Expect(second.Delivered()).To(BeTrue())
		Expect(wrapper.answers).To(HaveLen(1),
			"an accepted answer must never be posted a second time")
	})

	// The watcher-level shape the review asked for: the real headless arm is
	// wired into the real watcher job, the pane carrier reports `no-pane`, and
	// the card is an OPEN held card — not an answered one handed straight to
	// DeliverHeadless. The settle is observed on the store, not on the arm's
	// return value.
	It("settles a held card only once the watcher observes the release", func() {
		held := parkedPermissionItem("item-held", gateRequestID)
		held.State = pkg.OpenState
		store.ReadBoardReturns(pkg.Items{held}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.SettleAnswerReturns(&pkg.Item{}, nil)
		store.RecordAcceptanceReturns(&pkg.DeliveryAttempt{}, nil)
		wrapper.released = false
		job := pkg.NewAttentionWatcherJob(
			store,
			&recordingCarrier{verdict: pkg.DeliveryNoPane},
			delivery,
			time.Hour,
			libtime.NewCurrentDateTime(),
		)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(store.SettleAnswerCallCount()).To(Equal(0),
			"an accepted-but-unconfirmed answer must leave the card open")

		wrapper.released = true
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(store.SettleAnswerCallCount()).To(Equal(1),
			"the confirmed release is what settles the held card")
	})

	// The accepted write is not the release. A wrapper that accepts the answer
	// while still reporting the same request pending leaves the card unsettled
	// and the attempt in delivery.
	It("does not settle while the wrapper still reports the request pending", func() {
		wrapper.released = false
		item := parkedPermissionItem("item-perm", gateRequestID)

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Terminal).To(BeFalse())
		Expect(result.Outcome).NotTo(Equal(pkg.DeliveredOutcome))
		_, _, _, outcome, _ := store.RecordAttemptArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome),
			"an accepted-but-unconfirmed answer is in delivery, not failed")
	})

	// A terminal delivery failure is recorded as a failure and never reported as
	// delivered, so the caller cannot settle the card on it.
	It("records a failure, never a delivery, for the three terminal cases", func() {
		cases := []struct {
			name  string
			item  func() pkg.Item
			setup func()
		}{
			{
				name: "no wrapper-keyable session id",
				item: func() pkg.Item {
					item := parkedPermissionItem("item-a", gateRequestID)
					item.ProducerID = "session-a"
					item.LivenessRef = pkg.LivenessRef("owner:session-a")
					return item
				},
			},
			{
				name: "the wrapper refuses the answer",
				item: func() pkg.Item {
					return parkedPermissionItem("item-b", gateRequestID)
				},
				setup: func() {
					wrapper.verdict = pkg.DeliveryRefuse
					wrapper.reason = "wrapper refused the answer (unsupported)"
				},
			},
			{
				name: "the session record is gone",
				item: func() pkg.Item {
					return parkedPermissionItem("item-c", gateRequestID)
				},
				setup: func() {
					wrapper.verdict = pkg.DeliveryRefuse
					wrapper.reason = "wrapper has no record (session gone)"
				},
			},
		}
		for _, tc := range cases {
			By(tc.name)
			store = &mocks.AttentionStore{}
			store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
			wrapper = &fakeGateWrapper{mode: "headless", released: true}
			if tc.setup != nil {
				tc.setup()
			}
			delivery = pkg.NewHeadlessAnswerDelivery(store, wrapper, contexts, fakeClock(now))

			result := delivery.DeliverHeadless(context.Background(), tc.item())

			Expect(result.Terminal).To(BeTrue(), tc.name)
			Expect(result.Delivered()).To(BeFalse(),
				tc.name+": a failed delivery must never read as delivered")
			Expect(result.Outcome).To(Equal(pkg.FailedOutcome), tc.name)
			_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
			Expect(outcome).To(Equal(pkg.FailedOutcome), tc.name)
			Expect(attemptReason).To(MatchRegexp(`\S`), "a failed record must say why")
		}
	})

	// ⚠️ A tier refusal is the operator's park, not this arm's failure. The
	// wrapper's answer route refuses an operator-tier gate by design, and the
	// operator's own board answer reaches that park through the wrapper's BOARD
	// arm. Recording `failed` here marked the card dead while that channel could
	// still settle it — measured 2026-12-08, card 3e325802… was dismissed 1 s after
	// this arm wrote `failed`, and its worker stayed parked for 15 minutes.
	It("records a tier refusal as held, not failed", func() {
		wrapper.verdict = pkg.DeliveryRefuse
		wrapper.reason = "wrapper refused the answer (tier)"
		item := parkedPermissionItem("item-tier", gateRequestID)

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.HeldOutcome),
			"a tier refusal is the operator channel's park, not a failed delivery")
		_, _, _, outcome, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.HeldOutcome))
		Expect(reason).To(ContainSubstring("board arm"))
	})

	// ⚠️ The gate was resolved before this arm looked, but that does NOT prove
	// this card's answer reached the worker: the gate can vanish via timeout
	// auto-deny or another decision (measured 2026-12-17 on item 46a10ea7…: the
	// auto-mode classifier accepted the tool at 17:38:13Z, 29 s before the store
	// answer landed at 17:38:42Z). Recorded as `held`, never `delivered` — the
	// question-ended close then records the loss (see the store spec "still
	// records a loss when a held answer never reached the worker").
	It(
		"records a gate-already-resolved permission answer as held, not delivered",
		func() {
			wrapper.verdict = pkg.DeliveryResolved
			wrapper.reason = "wrapper holds no question (gate already resolved) for session " + gateSessionID
			item := parkedPermissionItem("item-resolved", gateRequestID)

			result := delivery.DeliverHeadless(context.Background(), item)

			Expect(result.Terminal).To(BeTrue())
			Expect(result.Delivered()).To(BeFalse(),
				"a resolved gate does not prove this card's answer reached the worker")
			Expect(result.Outcome).To(Equal(pkg.HeldOutcome))
			_, _, carrier, outcome, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
			Expect(carrier).To(Equal(pkg.AttentionWatcherCarrier))
			Expect(outcome).To(Equal(pkg.HeldOutcome))
			Expect(reason).To(ContainSubstring("gate already resolved"))
		},
	)

	// ⚠️ An unbound card — created before its park was registered, or by an
	// ingest that ran late — used to be undeliverable forever. Measured
	// 2026-12-09: 11 of 263 permission cards carried no request_id, median
	// `created_at − asked_at` 76 s against 2 s for bound cards. The bind is
	// re-derived at delivery with the SAME windowed rule the creation-time bind
	// uses: the tool name must agree and the park must sit inside
	// [asked − 5 s, asked + 30 s].
	It("binds an unbound card at delivery when the park is inside the ask window", func() {
		asked := time.Now().Add(-10 * time.Second)
		askedAt := libtime.DateTime(asked)
		item := parkedPermissionItem("item-unbound", "")
		item.AskedAt = &askedAt
		wrapper.probe = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "dnf-rebound-1",
			ToolName:    "Bash",
			RequestedAt: asked.Add(2 * time.Second),
		}}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeTrue(), "a late bind inside the window must deliver")
		Expect(wrapper.answers).To(HaveLen(1))
	})

	It("refuses an unbound card whose current park is outside the ask window", func() {
		askedAt := libtime.DateTime(time.Now().Add(-5 * time.Minute))
		item := parkedPermissionItem("item-stale", "")
		item.AskedAt = &askedAt
		wrapper.probe = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "dnf-later-park",
			ToolName:    "Bash",
			RequestedAt: time.Now(),
		}}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeFalse(), "a later park must never be bound to an old card")
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(wrapper.answers).To(BeEmpty())
	})

	It("binds an unbound question card at delivery when the park matches", func() {
		asked := time.Now().Add(-10 * time.Second)
		askedAt := libtime.DateTime(asked)
		item := parkedPermissionItem("item-question-unbound", "")
		item.AskTool = pkg.AskUserQuestionTool
		item.InterruptClass = pkg.PickInterruptClass
		item.Decision = pkg.DenyDecision
		item.Payload = "Which approach: A or B?"
		item.AskedAt = &askedAt
		item.Answer = &pkg.Answer{
			Kind:  pkg.TextAnswerKind,
			Value: "Manager answer, via supervisor: A",
		}
		wrapper.probe = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-q-rebound",
			Kind:        "question",
			ToolName:    "AskUserQuestion",
			Input:       json.RawMessage(`{"questions":[{"question":"Which approach: A or B?"}]}`),
			RequestedAt: asked.Add(2 * time.Second),
		}}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeTrue(),
			"a matching question park inside the ask window must rebind and deliver")
		Expect(wrapper.answers).To(HaveLen(1))
		Expect(wrapper.answers[0]).To(Equal(gateSessionID + "|deny|req-q-rebound"))
		Expect(wrapper.messages).To(Equal([]string{"Manager answer, via supervisor: A"}))
	})

	It("binds an unbound question card whose payload carries the AskUserQuestion prefix", func() {
		asked := time.Now().Add(-10 * time.Second)
		askedAt := libtime.DateTime(asked)
		item := parkedPermissionItem("item-question-prefixed", "")
		item.AskTool = pkg.AskUserQuestionTool
		item.InterruptClass = pkg.PickInterruptClass
		item.Decision = pkg.DenyDecision
		item.Payload = "AskUserQuestion: Which approach: A or B?"
		item.AskedAt = &askedAt
		item.Answer = &pkg.Answer{
			Kind:  pkg.TextAnswerKind,
			Value: "Manager answer, via supervisor: A",
		}
		wrapper.probe = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-q-prefixed",
			Kind:        "question",
			ToolName:    "AskUserQuestion",
			Input:       json.RawMessage(`{"questions":[{"question":"Which approach: A or B?"}]}`),
			RequestedAt: asked.Add(2 * time.Second),
		}}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeTrue(),
			"the prefix must be stripped before the question text join")
		Expect(wrapper.answers).To(Equal([]string{gateSessionID + "|deny|req-q-prefixed"}))
		Expect(wrapper.messages).To(Equal([]string{"Manager answer, via supervisor: A"}))
	})

	It("refuses to rebind an unbound question card whose question text differs", func() {
		asked := time.Now().Add(-10 * time.Second)
		askedAt := libtime.DateTime(asked)
		item := parkedPermissionItem("item-question-mismatch", "")
		item.AskTool = pkg.AskUserQuestionTool
		item.InterruptClass = pkg.PickInterruptClass
		item.Decision = pkg.DenyDecision
		item.Payload = "Which approach"
		item.AskedAt = &askedAt
		item.Answer = &pkg.Answer{
			Kind:  pkg.TextAnswerKind,
			Value: "Manager answer, via supervisor: A",
		}
		wrapper.probe = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-q-other",
			Kind:        "question",
			ToolName:    "AskUserQuestion",
			Input:       json.RawMessage(`{"questions":[{"question":"Something else entirely?"}]}`),
			RequestedAt: asked.Add(2 * time.Second),
		}}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeFalse(),
			"a question card must never bind on ask-time alone to a different question")
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(wrapper.answers).To(BeEmpty())
	})

	It("refuses to rebind a question card against a permission park", func() {
		asked := time.Now().Add(-10 * time.Second)
		askedAt := libtime.DateTime(asked)
		item := parkedPermissionItem("item-question-cross", "")
		item.AskTool = pkg.AskUserQuestionTool
		item.InterruptClass = pkg.PickInterruptClass
		item.Decision = pkg.DenyDecision
		item.Payload = "Which approach"
		item.AskedAt = &askedAt
		item.Answer = &pkg.Answer{
			Kind:  pkg.TextAnswerKind,
			Value: "Manager answer, via supervisor: A",
		}
		wrapper.probe = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-perm-other",
			Kind:        "permission",
			ToolName:    "Bash",
			RequestedAt: asked.Add(2 * time.Second),
		}}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeFalse(),
			"a question card must never bind to a permission park")
		Expect(wrapper.answers).To(BeEmpty())
	})

	It("refuses to rebind a permission card against a question park with no text", func() {
		asked := time.Now().Add(-10 * time.Second)
		askedAt := libtime.DateTime(asked)
		item := parkedPermissionItem("item-perm-cross", "")
		item.AskedAt = &askedAt
		wrapper.probe = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "req-question-empty",
			Kind:        "question",
			ToolName:    "AskUserQuestion",
			RequestedAt: asked.Add(2 * time.Second),
		}}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeFalse(),
			"a permission card must never bind to a question park")
		Expect(wrapper.answers).To(BeEmpty())
	})

	// ⚠️ ORDER: a durable acceptance outranks a fresh rebind. An unbound card
	// that was already accepted must resume confirmation of THAT gate. Rebinding
	// first would compare the acceptance against a different park, miss, and post
	// a second answer to a gate the operator never decided on.
	It("confirms an existing acceptance instead of rebinding an unbound card", func() {
		askedAt := libtime.DateTime(time.Now().Add(-10 * time.Second))
		item := parkedPermissionItem("item-accepted", "")
		item.AskedAt = &askedAt
		store.DeliveryReturns(&pkg.DeliveryReport{
			Accepted: &pkg.DeliveryAcceptance{RequestID: gateRequestID},
		}, nil)
		wrapper.released = true
		wrapper.probe = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID:   "dnf-other-park",
			ToolName:    "Bash",
			RequestedAt: askedAt.Time().Add(2 * time.Second),
		}}

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Delivered()).To(BeTrue(),
			"the accepted gate's release is the confirmation")
		Expect(wrapper.answers).To(BeEmpty(),
			"an accepted answer must never be posted a second time")
	})
})
