// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// headlessSessionID is the producer every headless spec delivers to.
const headlessSessionID = "11111111-2222-3333-4444-555555555555"

// fakeHeadlessDeliverer is a scripted HeadlessAnswerDeliverer.
type fakeHeadlessDeliverer struct {
	calls           []pkg.ItemID
	terminal        bool
	canResume       bool
	canResumeRetry  bool
	canResumeReason string
}

func (f *fakeHeadlessDeliverer) DeliverHeadless(
	_ context.Context,
	item pkg.Item,
) pkg.HeadlessDeliveryResult {
	f.calls = append(f.calls, item.ItemID)
	if !f.terminal {
		return pkg.HeadlessDeliveryResult{}
	}
	return pkg.HeadlessDeliveryResult{Terminal: true, Outcome: pkg.DeliveredOutcome}
}

// CanResume reports the scripted answer, so a spec can drive the menu arm's
// reaped-session branch without a wrapper.
func (f *fakeHeadlessDeliverer) CanResume(_ context.Context, _ string) pkg.ResumeCheck {
	return pkg.ResumeCheck{
		OK:     f.canResume,
		Retry:  f.canResumeRetry,
		Reason: f.canResumeReason,
	}
}

// fakeMessageWrapper is a scripted WrapperMessageDeliverer: it replays a queue
// of verdicts (the last entry repeats) and records every turn it was given.
type fakeMessageWrapper struct {
	verdicts []pkg.DeliveryVerdict
	reasons  []string
	index    int
	// delivered records "session|cwd|text" per call.
	delivered []string
}

// Probe reports no park: these specs exercise the message arm and the unbound
// permission path must keep failing closed for them.
func (f *fakeMessageWrapper) Probe(
	_ context.Context,
	_ string,
) (pkg.WrapperProbeState, *pkg.WrapperSession) {
	return pkg.WrapperProbeNone, nil
}

// AnswerViaWrapper and AwaitRelease satisfy the arm's wrapper surface. These
// specs drive message cards, which take the turn route, so neither is called.
func (f *fakeMessageWrapper) AnswerViaWrapper(
	_ context.Context,
	_ string,
	_ string,
	_ *string,
	_ string,
) (pkg.DeliveryVerdict, string) {
	return pkg.DeliveryOK, "scripted answer"
}

func (f *fakeMessageWrapper) AwaitRelease(_ context.Context, _ string, _ string) bool {
	return true
}

func (f *fakeMessageWrapper) DeliverMessage(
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
	verdict := pkg.DeliveryOK
	reason := "scripted"
	if len(f.verdicts) > 0 {
		verdict = f.verdicts[f.index]
		if f.index < len(f.verdicts)-1 {
			f.index++
		}
	}
	if len(f.reasons) > f.index {
		reason = f.reasons[f.index]
	}
	return verdict, reason
}

// fakeAnswerContext is a scripted AnswerContextResolver.
type fakeAnswerContext struct {
	context pkg.AnswerContext
}

func (f *fakeAnswerContext) AnswerContext(
	_ context.Context,
	_ pkg.Item,
) pkg.AnswerContext {
	return f.context
}

// headlessItem builds an answered menu card asked by a headless session.
func headlessItem(id string) pkg.Item {
	answeredAt := libtime.NewCurrentDateTime().Now()
	return pkg.Item{
		ItemID:          pkg.ItemID(id),
		ProducerID:      pkg.ProducerID(headlessSessionID),
		LivenessRef:     pkg.LivenessRef("session:" + headlessSessionID),
		ProvenanceClass: pkg.HookProvenanceClass,
		AnswerMechanism: pkg.MessageAnswerMechanism,
		Payload:         "Should the migration run tonight?",
		Options:         pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}},
		AskTool:         pkg.AskUserQuestionTool,
		State:           pkg.AnsweredState,
		AnsweredAt:      &answeredAt,
		AnsweredBy:      "operator",
		Answer:          &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"},
	}
}

// fakeClock returns a fixed instant.
func fakeClock(now time.Time) libtime.CurrentDateTimeGetter {
	return libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(now)
	})
}

var _ = Describe("headless answer delivery", func() {
	var (
		store    *mocks.AttentionStore
		wrapper  *fakeMessageWrapper
		contexts *fakeAnswerContext
		now      time.Time
		cwd      string
		delivery pkg.HeadlessAnswerDeliverer
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		wrapper = &fakeMessageWrapper{verdicts: []pkg.DeliveryVerdict{pkg.DeliveryOK}}
		contexts = &fakeAnswerContext{
			context: pkg.AnswerContext{Cwd: "/workspace/attention-controller"},
		}
		now = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
		var err error
		cwd, err = os.MkdirTemp("", "headless-cwd-")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(cwd) })
		delivery = pkg.NewHeadlessAnswerDelivery(
			store, wrapper, contexts, fakeClock(now),
			pkg.WithHeadlessAnswerLedger(pkg.NewFakeLedgerRows(map[string]pkg.SessionLedgerEntry{
				headlessSessionID: {SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			})),
			pkg.WithHeadlessAnswerTranscripts(pkg.NewFakeTranscriptEntrypoints(
				map[string]string{headlessSessionID: "sdk-cli"},
			)),
		)
	})

	It("delivers the answer once through the wrapper's message route", func() {
		item := headlessItem("item-1")
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())

		Expect(wrapper.delivered).To(HaveLen(1))
		Expect(wrapper.delivered[0]).To(ContainSubstring(headlessSessionID + "|" + cwd + "|"))
		// The turn carries the question AND the answer: the session has ended its
		// turn and holds no memory of the card.
		Expect(wrapper.delivered[0]).To(ContainSubstring("Should the migration run tonight?"))
		Expect(wrapper.delivered[0]).To(ContainSubstring("Yes"))

		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, itemID, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(itemID).To(Equal(pkg.ItemID("item-1")))
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("does not deliver a second time on a later pass", func() {
		item := headlessItem("item-1")
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(wrapper.delivered).To(HaveLen(1), "a delivered answer must never be re-sent")
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
	})

	It("ends the turn with the task command only when the task is known", func() {
		item := headlessItem("item-1")
		contexts.context.TaskName = "Migrate Kafka to Per-Env Clusters"
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(wrapper.delivered[0]).To(HaveSuffix(
			"/vault-cli:work-on-task 'Migrate Kafka to Per-Env Clusters'\n",
		))
	})

	It("omits the task command when no task resolved", func() {
		item := headlessItem("item-1")
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(wrapper.delivered[0]).NotTo(ContainSubstring("/vault-cli:work-on-task"))
	})

	It("lists a closer card's options even though no menu is open for it", func() {
		// A closer card is NOT a menu (no pane has one open), but its choices are
		// still the choices the operator picked from, and the headless worker
		// reads them in the same message. Keying this block on the menu-arm
		// predicate would silently drop it for every closer.
		item := headlessItem("item-1")
		item.AskTool = ""
		item.Payload = "👤 You: pick — 1. Ship it · 2. Hold"
		item.Options = pkg.AnswerOptions{{Label: "Ship it"}, {Label: "Hold"}}
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())

		Expect(wrapper.delivered[0]).To(ContainSubstring("Options offered:"))
		Expect(wrapper.delivered[0]).To(ContainSubstring("Ship it / Hold"))
	})

	It("leaves the answer pending while the wrapper is unreachable and retries", func() {
		// The wrapper is down: nothing was learned, so nothing failed. Recording
		// `failed` here would drop the operator's answer over a transient outage —
		// but recording NOTHING left the card reading `never_attempted`, which the
		// lost-answer counter counts. `retried` is the third thing it can say.
		wrapper.verdicts = []pkg.DeliveryVerdict{
			pkg.DeliveryRetry,
			pkg.DeliveryRetry,
			pkg.DeliveryOK,
		}
		wrapper.reasons = []string{"wrapper unreachable", "wrapper unreachable", "delivered"}
		item := headlessItem("item-1")

		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeFalse())
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeFalse())
		Expect(store.RecordAttemptCallCount()).To(Equal(1),
			"one record for the retry, not one per cycle")
		_, _, _, retryOutcome, _ := store.RecordAttemptArgsForCall(0)
		Expect(retryOutcome).To(Equal(pkg.RetriedOutcome))

		// The wrapper recovers and the answer lands exactly once.
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(store.RecordAttemptCallCount()).To(Equal(1))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("stops retrying at the item's deadline and records the failure", func() {
		wrapper.verdicts = []pkg.DeliveryVerdict{pkg.DeliveryRetry}
		wrapper.reasons = []string{"wrapper unreachable"}
		item := headlessItem("item-1")
		expired := libtime.DateTime(now.Add(-time.Minute))
		item.ExpiresAt = &expired

		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(wrapper.delivered).To(BeEmpty(), "an expired answer must not be delivered")
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(MatchRegexp(`\S`), "a failed record must say why")
	})

	It("refuses an item whose producer id cannot be a wrapper key", func() {
		item := headlessItem("item-1")
		item.ProducerID = "session-a"
		item.LivenessRef = pkg.LivenessRef("owner:session-a")
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(wrapper.delivered).To(BeEmpty())
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(MatchRegexp(`\S`), "a failed record must say why")
	})

	It("records a failure when the card carries no answer at all", func() {
		item := headlessItem("item-1")
		item.Answer = nil
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(wrapper.delivered).To(BeEmpty())
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(MatchRegexp(`\S`), "a failed record must say why")
	})
	// ⚠️ ONE deliverer is wired into both the attention-watcher job and the
	// menu-answer job, and those run concurrently on `run.NewConcurrentRunner`.
	// Before the mutex, two cycles touching the delivered/attempts maps at the
	// same instant were an unrecoverable fatal error, not a recoverable panic.
	It("delivers once when two concurrent cycles race on the same card", func() {
		item := headlessItem("item-race")
		var wg sync.WaitGroup
		wg.Add(2)
		for range 2 {
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				delivery.DeliverHeadless(context.Background(), item)
			}()
		}
		wg.Wait()

		Expect(wrapper.delivered).To(HaveLen(1),
			"a re-sent turn is a second instruction to a worker that already acted on the first")
	})

	It(
		"quotes a task name carrying an apostrophe so the closing command stays one argument",
		func() {
			contexts.context = pkg.AnswerContext{
				Cwd:      "/workspace/attention-controller",
				TaskName: "A Worker's Ask Reaches an Answerer",
			}
			item := headlessItem("item-quote")
			Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())

			Expect(wrapper.delivered).To(HaveLen(1))
			// Single-quoted with the apostrophe escaped: the shell must see ONE
			// argument, and the name must not be able to inject syntax.
			Expect(wrapper.delivered[0]).To(ContainSubstring(
				`/vault-cli:work-on-task 'A Worker'\''s Ask Reaches an Answerer'`))
		},
	)

	It("leaves the card pending when the cycle was already cancelled", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		item := headlessItem("item-cancelled")
		Expect(delivery.DeliverHeadless(ctx, item).Terminal).To(BeFalse())
		Expect(wrapper.delivered).To(BeEmpty(), "nothing was attempted, so nothing may be recorded")
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(0))
	})
})

var _ = Describe("menu answer job headless path", func() {
	var (
		store    *mocks.AttentionStore
		locator  *fakeLocator
		writer   *fakeMenuWriter
		wrapper  *fakeMessageWrapper
		delivery pkg.HeadlessAnswerDeliverer
		job      pkg.MenuAnswerJob
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.DeliveryAttemptsReturns(map[pkg.ItemID]pkg.DeliveryAttempt{}, nil)
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		locator = &fakeLocator{verdict: pkg.DeliveryNoPane, reason: "session is pane-less"}
		writer = &fakeMenuWriter{unreadableAfter: -1}
		wrapper = &fakeMessageWrapper{verdicts: []pkg.DeliveryVerdict{pkg.DeliveryOK}}
		delivery = pkg.NewHeadlessAnswerDelivery(
			store,
			wrapper,
			&fakeAnswerContext{},
			libtime.NewCurrentDateTime(),
			pkg.ResumeEvidenceOptions(GinkgoT(), headlessSessionID)...,
		)
		job = pkg.NewMenuAnswerJob(
			store, locator, writer, time.Hour,
			pkg.WithMenuAnswerTimings(0, 2),
			pkg.WithMenuAnswerMaxCycles(2),
			pkg.WithMenuAnswerHeadlessDelivery(delivery),
		)
	})

	It("carries a headless session's menu answer through the wrapper once", func() {
		store.ReadBoardReturns(pkg.Items{headlessItem("item-1")}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(wrapper.delivered).To(HaveLen(1))
		Expect(writer.sent).To(BeEmpty(), "no keys can be typed into a pane-less session")

		// A second cycle must not deliver the same answer again.
		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(wrapper.delivered).To(HaveLen(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("retries a pending headless delivery on the next cycle", func() {
		wrapper.verdicts = []pkg.DeliveryVerdict{pkg.DeliveryRetry, pkg.DeliveryOK}
		wrapper.reasons = []string{"wrapper unreachable", "delivered"}
		store.ReadBoardReturns(pkg.Items{headlessItem("item-1")}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		// The first cycle records the retry, so the card never reads
		// `never_attempted` while an arm is retrying it.
		Expect(store.RecordAttemptCallCount()).To(Equal(1))
		_, _, _, retryOutcome, _ := store.RecordAttemptArgsForCall(0)
		Expect(retryOutcome).To(Equal(pkg.RetriedOutcome))

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(wrapper.delivered).To(HaveLen(2))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	It("keeps the keystroke path for a session with a pane", func() {
		locator.verdict = pkg.DeliveryOK
		locator.pane = 42
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}, {Label: "No"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)
		writer.texts = []string{"pick one\nEnter to select", "working\n"}

		Expect(job.DeliverOnce(context.Background())).To(Succeed())
		Expect(writer.sent).To(Equal([]string{"1"}))
		Expect(wrapper.delivered).To(BeEmpty(), "a tab session is answered in its pane")
	})
})

// headless404Wrapper builds a real claudeWrapperClient against a wrapper that
// answers the message 404 and the resume as the scripted status/body. It
// counts message posts so a spec can prove no retry loop re-posts the turn.
func headless404Wrapper(
	resumeStatus int,
	resumeBody string,
) (*httptest.Server, *int) {
	messages := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/1.0/sessions" {
			if resumeBody != "" {
				w.Header().Set("Content-Type", "application/json")
			}
			w.WriteHeader(resumeStatus)
			if resumeBody != "" {
				_, _ = w.Write([]byte(resumeBody))
			}
			return
		}
		messages++
		w.WriteHeader(http.StatusNotFound)
	}))
	return server, &messages
}

var _ = Describe("headless answer 404 after resume", func() {
	var (
		store    *mocks.AttentionStore
		contexts *fakeAnswerContext
		now      time.Time
	)
	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		contexts = &fakeAnswerContext{
			context: pkg.AnswerContext{Cwd: "/workspace/attention-controller"},
		}
		now = time.Date(2026, 12, 23, 18, 16, 22, 0, time.UTC)
	})

	It("settles failed with the wrapper's reason when the resume is refused 409", func() {
		// The measured shape (2026-12-23, a headless session): the session is
		// live on the heartbeat/registry union but is not a child the
		// wrapper daemon holds, so the message answers 404 and the resume 409
		// ErrSessionLive. That must settle the card failed with the reason, not
		// retry the message every cycle until the question closes.
		server, messages := headless404Wrapper(
			http.StatusConflict,
			`{"error":{"code":"Conflict","message":"session \"`+headlessSessionID+`\" is live `+
				`on the heartbeat endpoint but is not a session this daemon holds"}}`,
		)
		defer server.Close()

		delivery := pkg.NewHeadlessAnswerDelivery(
			store, pkg.NewClaudeWrapperClient(server.URL), contexts, fakeClock(now),
			pkg.ResumeEvidenceOptions(GinkgoT(), headlessSessionID)...,
		)
		item := headlessItem("item-404-refused")

		result := delivery.DeliverHeadless(context.Background(), item)
		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(*messages).To(Equal(1), "a refused resume must not re-post the message")

		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, reason, target := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(reason).To(ContainSubstring("resume refused"))
		Expect(reason).To(ContainSubstring("is live on the heartbeat endpoint"))
		Expect(target).To(Equal(headlessSessionID),
			"the failed record must name the card's own target session")

		// A later cycle must not retry the 404.
		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(*messages).To(Equal(1))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
	})

	It("settles failed when the message still answers 404 after an accepted resume", func() {
		server, messages := headless404Wrapper(http.StatusCreated, "")
		defer server.Close()

		delivery := pkg.NewHeadlessAnswerDelivery(
			store, pkg.NewClaudeWrapperClient(server.URL), contexts, fakeClock(now),
			pkg.ResumeEvidenceOptions(GinkgoT(), headlessSessionID)...,
		)
		item := headlessItem("item-404-after-resume")

		result := delivery.DeliverHeadless(context.Background(), item)
		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(*messages).To(Equal(2), "one message before the resume and one after")

		_, _, _, outcome, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(reason).To(ContainSubstring("resumed but the message answered 404"))

		Expect(delivery.DeliverHeadless(context.Background(), item).Terminal).To(BeTrue())
		Expect(*messages).To(Equal(2), "a 404 after a resume must not be retried every cycle")
	})
})
