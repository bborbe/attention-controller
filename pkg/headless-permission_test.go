// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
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
	released  bool
	verdict   pkg.DeliveryVerdict
	reason    string
}

func (f *fakeGateWrapper) SessionMode(_ context.Context, _ string) (string, bool) {
	return f.mode, f.mode != ""
}

// AwaitRelease reports the scripted release state, so a spec can hold the
// wrapper on the accepted-but-still-pending case SC4 names.
func (f *fakeGateWrapper) AwaitRelease(_ context.Context, _ string, _ string) bool {
	return f.released
}

func (f *fakeGateWrapper) DeliverMessage(
	_ context.Context,
	sessionID string,
	cwd string,
	text string,
) (pkg.DeliveryVerdict, string) {
	f.delivered = append(f.delivered, sessionID+"|"+cwd+"|"+text)
	return pkg.DeliveryOK, "message turn sent"
}

func (f *fakeGateWrapper) AnswerViaWrapper(
	_ context.Context,
	sessionID string,
	decision string,
	expectRequestID *string,
) (pkg.DeliveryVerdict, string) {
	expected := ""
	if expectRequestID != nil {
		expected = *expectRequestID
	}
	f.answers = append(f.answers, sessionID+"|"+decision+"|"+expected)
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
		store.RecordAttemptReturns(&pkg.DeliveryAttempt{}, nil)
		wrapper = &fakeGateWrapper{mode: "headless", released: true}
		contexts = &fakeAnswerContext{
			context: pkg.AnswerContext{Cwd: "/workspace/attention-controller"},
		}
		now = time.Date(2026, 12, 3, 23, 0, 0, 0, time.UTC)
		delivery = pkg.NewHeadlessAnswerDelivery(store, wrapper, contexts, fakeClock(now))
	})

	// SC2: the verdict reaches the wrapper ONLY through the park-answer route,
	// bound to the request the card was created for. A message turn is a user
	// message to a child blocked in its permission tool call — it cannot release
	// the park, so it must never be the channel a permission verdict takes.
	It("releases a parked permission prompt through the park-answer route", func() {
		item := parkedPermissionItem("item-perm", gateRequestID)

		Expect(delivery.DeliverHeadless(context.Background(), item).Delivered()).To(BeTrue())

		Expect(wrapper.delivered).To(BeEmpty(),
			"a permission verdict must not be posted as a message turn")
		Expect(wrapper.answers).To(HaveLen(1))
		Expect(wrapper.answers[0]).To(Equal(gateSessionID + "|allow|" + gateRequestID))
	})

	// SC3: an answer is never delivered into a different request. The wrapper's
	// pending gate has changed since the card was answered, so nothing may land
	// and the card must not settle.
	It("does not deliver when the wrapper holds a different request", func() {
		wrapper.verdict = pkg.DeliveryRetry
		wrapper.reason = "gate changed under the decision"
		item := parkedPermissionItem("item-perm", gateRequestID)

		result := delivery.DeliverHeadless(context.Background(), item)

		Expect(result.Terminal).To(BeFalse())
		Expect(wrapper.delivered).To(BeEmpty())
		Expect(wrapper.answers).To(HaveLen(1),
			"the arm may probe the gate, but the answer must not land")
		_, _, _, outcome, _ := store.RecordAttemptArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome),
			"the attempt record must not claim a delivery for a gate it never released")
	})

	// SC2's other verdict: deny takes the same route as allow. A spec that only
	// exercises allow cannot tell a correct arm from one that hardcodes it.
	It("sends a deny verdict through the park-answer route", func() {
		item := parkedPermissionItem("item-deny", gateRequestID)
		item.Decision = pkg.DenyDecision

		Expect(delivery.DeliverHeadless(context.Background(), item).Delivered()).To(BeTrue())

		Expect(wrapper.delivered).To(BeEmpty())
		Expect(wrapper.answers).To(HaveLen(1))
		Expect(wrapper.answers[0]).To(Equal(gateSessionID + "|deny|" + gateRequestID))
	})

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

	// SC4: the accepted write is not the release. A wrapper that accepts the
	// answer while still reporting the same request pending leaves the card
	// unsettled and the attempt in delivery.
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

	// SC5: a terminal delivery failure is recorded as a failure and never
	// reported as delivered, so the caller cannot settle the card on it.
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
			store.RecordAttemptReturns(&pkg.DeliveryAttempt{}, nil)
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
			_, _, _, outcome, _ := store.RecordAttemptArgsForCall(0)
			Expect(outcome).To(Equal(pkg.FailedOutcome), tc.name)
		}
	})
})
