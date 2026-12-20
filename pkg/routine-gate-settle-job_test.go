// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"os"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// fakeWrapper is a scripted ClaudeWrapperClient.
type fakeWrapper struct {
	state      pkg.WrapperProbeState
	session    *pkg.WrapperSession
	verdict    pkg.DeliveryVerdict
	answered   []string
	probeCalls int
}

func (f *fakeWrapper) Probe(
	_ context.Context,
	_ string,
) (pkg.WrapperProbeState, *pkg.WrapperSession) {
	f.probeCalls++
	return f.state, f.session
}

func (f *fakeWrapper) AnswerViaWrapper(
	_ context.Context,
	sessionID string,
	decision string,
	_ *string,
	_ string,
) (pkg.DeliveryVerdict, string) {
	f.answered = append(f.answered, sessionID+":"+decision)
	return f.verdict, "scripted"
}

// DeliverMessage is part of ClaudeWrapperClient's embedded delivery half. This
// arm never writes a turn, so the method is unreachable here.
func (f *fakeWrapper) DeliverMessage(
	_ context.Context,
	_ string,
	_ string,
	_ string,
) (pkg.DeliveryVerdict, string) {
	return pkg.DeliveryRefuse, "not used by the settle arm"
}

// SessionMode is part of the delivery half this arm never routes through; it
// reports no record, so a gone session refuses rather than resuming.
func (f *fakeWrapper) SessionMode(_ context.Context, _ string) (string, bool) {
	return "", false
}

// AwaitRelease is part of the client surface this arm never routes through; the
// settle arm answers an open gate rather than confirming a delivery.
func (f *fakeWrapper) AwaitRelease(_ context.Context, _ string, _ string) bool {
	return true
}

// fakePolicy is a scripted RoutinePolicy.
type fakePolicy struct {
	rule    string
	allowed bool
}

func (f *fakePolicy) RoutineRule(_ json.RawMessage, _ string) (string, bool) {
	return f.rule, f.allowed
}

// fakeSessions is a scripted RoutineGateSessionReader.
type fakeSessions struct {
	entry pkg.SessionEntry
	has   bool
	tty   string
}

func (f *fakeSessions) SessionEntry(_ context.Context, _ string) (pkg.SessionEntry, bool) {
	return f.entry, f.has
}

func (f *fakeSessions) SessionTTY(_ context.Context, _ string) string { return f.tty }

func (f *fakeSessions) SessionPane(_ context.Context, _ string) pkg.SessionPaneResult {
	return pkg.SessionPaneResult{}
}

// permissionItem builds an open permission gate for a wrapper child.
func permissionItem(id string) pkg.Item {
	return pkg.Item{
		ItemID:          pkg.ItemID(id),
		LivenessRef:     pkg.LivenessRef("session:11111111-2222-3333-4444-555555555555"),
		State:           pkg.OpenState,
		AnswerMechanism: pkg.PermissionAnswerMechanism,
	}
}

var _ = Describe("routine gate settle job", func() {
	var (
		store    *mocks.AttentionStore
		wrapper  *fakeWrapper
		policy   *fakePolicy
		sessions *fakeSessions
		job      pkg.RoutineGateSettleJob
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		wrapper = &fakeWrapper{
			state: pkg.WrapperProbeOK,
			session: &pkg.WrapperSession{
				Question: &pkg.WrapperQuestion{
					RequestID: "req-1",
					Raw: []byte(
						`{"request_id":"req-1","tool_name":"Read","input":{"file_path":"/tmp/ws/a.go"}}`,
					),
				},
			},
			verdict: pkg.DeliveryOK,
		}
		policy = &fakePolicy{rule: "routine-tool:Read", allowed: true}
		sessions = &fakeSessions{
			entry: pkg.SessionEntry{PID: os.Getpid(), Entrypoint: "sdk-cli", CWD: "/tmp/ws"},
			has:   true,
		}
		job = pkg.NewRoutineGateSettleJob(
			store, wrapper, policy, sessions, time.Hour, libtime.NewCurrentDateTime(),
		)
	})

	It("allows and delivers a routine Read gate", func() {
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(wrapper.answered).To(ConsistOf(
			"11111111-2222-3333-4444-555555555555:allow"))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("holds a gate the policy refuses, recording the rule", func() {
		policy = &fakePolicy{rule: "path-outside-workspace:Read", allowed: false}
		job = pkg.NewRoutineGateSettleJob(
			store, wrapper, policy, sessions, time.Hour, libtime.NewCurrentDateTime(),
		)
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(wrapper.answered).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, carrier, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(carrier).To(Equal("path-outside-workspace:Read"))
		Expect(outcome).To(Equal(pkg.HeldOutcome))
	})

	// The hold-repeat pair. The refusal is a pure function of the gate and the
	// policy, so rewriting it every tick said nothing new — but each write was
	// durable, and each one woke a full board render.
	It("does not rewrite a refusal already on record under the same rule", func() {
		clock := libtime.NewCurrentDateTime()
		policy = &fakePolicy{rule: "path-outside-workspace:Read", allowed: false}
		job = pkg.NewRoutineGateSettleJob(store, wrapper, policy, sessions, time.Hour, clock)
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		heldAt := clock.Now()
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				ItemID:      pkg.ItemID("item-1"),
				Status:      pkg.HeldStatus,
				Carrier:     "path-outside-workspace:Read",
				AttemptedAt: &heldAt,
			},
		}, nil)

		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(0))
	})

	It("re-records a refusal once the hold interval has passed", func() {
		clock := libtime.NewCurrentDateTime()
		policy = &fakePolicy{rule: "path-outside-workspace:Read", allowed: false}
		job = pkg.NewRoutineGateSettleJob(store, wrapper, policy, sessions, time.Hour, clock)
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		heldAt := clock.Now()
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{
			"item-1": {
				ItemID:      pkg.ItemID("item-1"),
				Status:      pkg.HeldStatus,
				Carrier:     "path-outside-workspace:Read",
				AttemptedAt: &heldAt,
			},
		}, nil)
		clock.SetNow(
			clock.Now().Add(libtime.Duration(pkg.RoutineGateHoldRepeatInterval + time.Second)),
		)

		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
	})

	It("skips a session that has a pane", func() {
		sessions.tty = "/dev/ttys004"
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(wrapper.probeCalls).To(Equal(0))
		Expect(wrapper.answered).To(BeEmpty())
	})

	It("skips a dead session", func() {
		sessions.entry = pkg.SessionEntry{PID: 0, Entrypoint: "sdk-cli", CWD: "/tmp/ws"}
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(wrapper.probeCalls).To(Equal(0))
	})

	It("skips a non-permission item", func() {
		item := permissionItem("item-1")
		item.AnswerMechanism = pkg.MessageAnswerMechanism
		store.ReadReturns(pkg.Items{item}, nil)
		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(wrapper.probeCalls).To(Equal(0))
	})

	It("skips a held card the operator already answered", func() {
		// A held card is open + answered while its delivery is pending; settling it
		// here would re-answer a gate the operator already answered.
		item := permissionItem("item-1")
		answeredAt := libtime.NewCurrentDateTime().Now()
		item.AnsweredAt = &answeredAt
		store.ReadReturns(pkg.Items{item}, nil)
		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(wrapper.probeCalls).To(Equal(0))
	})

	It("records a failed attempt when the wrapper refuses", func() {
		wrapper.verdict = pkg.DeliveryRefuse
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		Expect(job.SettleOnce(context.Background())).To(Succeed())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(MatchRegexp(`\S`), "a failed record must say why")
	})
})
