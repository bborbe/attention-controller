// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// tempCwd creates a real directory for a ledger row's cwd and removes it when
// the spec ends.
func tempCwd() string {
	cwd, err := os.MkdirTemp("", "headless-ledger-cwd-")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(cwd) })
	return cwd
}

// messageStub answers POST /api/1.0/sessions/<id>/message with the scripted
// statuses in order (the last repeats) and POST /api/1.0/sessions (resume) with
// 201, recording every resume body.
type messageStub struct {
	server *httptest.Server

	mu            sync.Mutex
	messageStatus []int
	messagePosts  int
	resumeBodies  []string
}

func newMessageStub(statuses ...int) *messageStub {
	stub := &messageStub{messageStatus: statuses}
	stub.server = httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			stub.mu.Lock()
			defer stub.mu.Unlock()
			switch {
			case r.Method == http.MethodPost &&
				filepath.Base(r.URL.Path) == "message":
				status := http.StatusOK
				if len(stub.messageStatus) > 0 {
					index := stub.messagePosts
					if index >= len(stub.messageStatus) {
						index = len(stub.messageStatus) - 1
					}
					status = stub.messageStatus[index]
				}
				stub.messagePosts++
				w.WriteHeader(status)
			case r.Method == http.MethodPost && r.URL.Path == "/api/1.0/sessions":
				body, _ := io.ReadAll(r.Body)
				stub.resumeBodies = append(stub.resumeBodies, string(body))
				w.WriteHeader(http.StatusCreated)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
	)
	return stub
}

func (s *messageStub) resumeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.resumeBodies)
}

// headlessEvidenceWithEvidence builds the headless arm over a caller-supplied
// ledger reader and transcript entrypoint evidence. A nil ledger leaves the
// ledger option unset.
func headlessEvidenceWithEvidence(
	store pkg.AttentionStore,
	wrapper pkg.HeadlessWrapperDeliverer,
	ledger pkg.SessionLedgerRowReader,
	entrypoint string,
	entrypointKnown bool,
) pkg.HeadlessAnswerDeliverer {
	entrypoints := map[string]string{}
	if entrypointKnown {
		entrypoints[headlessSessionID] = entrypoint
	}
	options := []pkg.HeadlessAnswerDeliveryOption{
		pkg.WithHeadlessAnswerTranscripts(pkg.NewFakeTranscriptEntrypoints(entrypoints)),
	}
	if ledger != nil {
		options = append(options, pkg.WithHeadlessAnswerLedger(ledger))
	}
	return pkg.NewHeadlessAnswerDelivery(
		store, wrapper,
		&fakeAnswerContext{context: pkg.AnswerContext{Cwd: "/provenance/cwd"}},
		fakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)),
		options...,
	)
}

// headlessEvidence builds the headless arm over scripted ledger and transcript
// evidence: the ledger row may be absent, and the transcript entrypoint may be
// unknown.
func headlessEvidence(
	store pkg.AttentionStore,
	wrapper pkg.HeadlessWrapperDeliverer,
	row pkg.SessionLedgerEntry,
	rowFound bool,
	entrypoint string,
	entrypointKnown bool,
) pkg.HeadlessAnswerDeliverer {
	rows := map[string]pkg.SessionLedgerEntry{}
	if rowFound {
		rows[headlessSessionID] = row
	}
	return headlessEvidenceWithEvidence(
		store, wrapper, pkg.NewFakeLedgerRows(rows), entrypoint, entrypointKnown,
	)
}

// headlessEvidenceWithLedger is headlessEvidence with a caller-supplied ledger
// reader (for the read-error case).
func headlessEvidenceWithLedger(
	store pkg.AttentionStore,
	wrapper pkg.HeadlessWrapperDeliverer,
	ledger pkg.SessionLedgerRowReader,
) pkg.HeadlessAnswerDeliverer {
	return headlessEvidenceWithEvidence(store, wrapper, ledger, "sdk-cli", true)
}

var _ = Describe("headless resume evidence", func() {
	var (
		store   *mocks.AttentionStore
		wrapper *fakeMessageWrapper
		cwd     string
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		store.RecordAttemptReturns(&pkg.DeliveryAttempt{}, nil)
		wrapper = &fakeMessageWrapper{verdicts: []pkg.DeliveryVerdict{pkg.DeliveryOK}}
		cwd = tempCwd()
	})

	It("resumes a session the ledger records as headless whose transcript ended headless", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			true, "sdk-cli", true,
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeTrue())
		Expect(check.Retry).To(BeFalse())
		Expect(check.Reason).To(BeEmpty())
	})

	It("refuses a session with no ledger row and names the missing record", func() {
		delivery := headlessEvidence(
			store,
			wrapper,
			pkg.SessionLedgerEntry{},
			false,
			"sdk-cli",
			true,
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Retry).To(BeFalse())
		Expect(check.Reason).To(ContainSubstring("no session-ledger record"))
	})

	It("keeps a dead tab session's refusal when the ledger says interactive", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "interactive", Cwd: cwd},
			true, "cli", true,
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Reason).To(ContainSubstring("mode interactive"))
	})

	It("refuses a cluster-mode session", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "cluster", Cwd: cwd},
			true, "sdk-cli", true,
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Reason).To(ContainSubstring("mode cluster"))
	})

	It("refuses a session the ledger says headless but whose transcript last ran as a tab", func() {
		// A session spawned headless and later opened as a tab keeps its ledger
		// row at headless; the transcript's last entrypoint is what shows the
		// tab run, so the dead tab keeps its refusal.
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			true, "cli", true,
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Reason).To(ContainSubstring("not sdk-cli"))
	})

	It("refuses any entrypoint other than sdk-cli", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			true, "vscode", true,
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Reason).To(ContainSubstring("not sdk-cli"))
	})

	It("refuses an unknown entrypoint rather than guessing headless", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			true, "", false,
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Reason).To(ContainSubstring("unreadable or carries no entrypoint"))
	})

	It("reports retry, not a refusal, when the ledger row cannot be read", func() {
		delivery := headlessEvidenceWithLedger(
			store, wrapper, pkg.NewFakeLedgerRowsError(os.ErrPermission),
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Retry).To(BeTrue(), "a read error is unknown, not missing")
		Expect(check.Reason).To(ContainSubstring("could not be read"))
	})

	It("refuses a resume check when no ledger is configured", func() {
		delivery := headlessEvidenceWithEvidence(store, wrapper, nil, "sdk-cli", true)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Retry).To(BeFalse())
		Expect(check.Reason).To(ContainSubstring("session ledger is not configured"))
	})

	It("refuses a resume check when no transcript reader is configured", func() {
		delivery := pkg.NewHeadlessAnswerDelivery(
			store, wrapper,
			&fakeAnswerContext{},
			fakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)),
			pkg.WithHeadlessAnswerLedger(pkg.NewFakeLedgerRows(map[string]pkg.SessionLedgerEntry{
				headlessSessionID: {SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			})),
		)
		check := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(check.OK).To(BeFalse())
		Expect(check.Retry).To(BeFalse())
		Expect(check.Reason).To(ContainSubstring("transcript reader is not configured"))
	})

	It("carries the ledger row's cwd into the resume, not the provenance cwd", func() {
		stub := newMessageStub(http.StatusNotFound, http.StatusOK)
		defer stub.server.Close()
		delivery := headlessEvidence(
			store, pkg.NewClaudeWrapperClient(stub.server.URL),
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			true, "sdk-cli", true,
		)
		Expect(delivery.DeliverHeadless(context.Background(), headlessItem("item-1")).Delivered()).
			To(BeTrue())
		Expect(stub.resumeBodies).To(HaveLen(1))
		Expect(stub.resumeBodies[0]).To(ContainSubstring(`"cwd":"` + cwd + `"`))
		Expect(stub.resumeBodies[0]).NotTo(ContainSubstring("/provenance/cwd"))
	})

	It("refuses a dead session with no ledger row, naming the missing record", func() {
		stub := newMessageStub(http.StatusNotFound)
		defer stub.server.Close()
		delivery := headlessEvidence(
			store, pkg.NewClaudeWrapperClient(stub.server.URL),
			pkg.SessionLedgerEntry{}, false, "sdk-cli", true,
		)
		result := delivery.DeliverHeadless(context.Background(), headlessItem("item-1"))
		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(stub.resumeCount()).To(Equal(0))
		_, _, _, outcome, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(reason).To(ContainSubstring("no session-ledger record"))
	})

	It("refuses a dead session whose ledger row carries no cwd", func() {
		stub := newMessageStub(http.StatusNotFound)
		defer stub.server.Close()
		delivery := headlessEvidence(
			store, pkg.NewClaudeWrapperClient(stub.server.URL),
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: ""},
			true, "sdk-cli", true,
		)
		result := delivery.DeliverHeadless(context.Background(), headlessItem("item-1"))
		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(stub.resumeCount()).To(Equal(0))
		_, _, _, _, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(reason).To(ContainSubstring("carries no cwd"))
	})

	It("refuses a dead session whose spawn directory no longer exists, without the path", func() {
		missing := filepath.Join(cwd, "gone")
		stub := newMessageStub(http.StatusNotFound)
		defer stub.server.Close()
		delivery := headlessEvidence(
			store, pkg.NewClaudeWrapperClient(stub.server.URL),
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: missing},
			true, "sdk-cli", true,
		)
		result := delivery.DeliverHeadless(context.Background(), headlessItem("item-1"))
		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(stub.resumeCount()).To(Equal(0))
		_, _, _, _, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(reason).To(ContainSubstring("the spawn directory no longer exists"))
		Expect(reason).NotTo(ContainSubstring(missing),
			"the refusal reason must not carry the local spawn path")
	})

	// ⚠️ A LIVE session delivers as before: the resume cwd is resolved only
	// when the wrapper must actually resume, so a missing row, a missing cwd,
	// a removed spawn directory or a ledger read error cannot block it.
	DescribeTable("delivers to a live session without consulting the ledger",
		func(
			ledger pkg.SessionLedgerRowReader,
		) {
			stub := newMessageStub(http.StatusOK)
			defer stub.server.Close()
			delivery := headlessEvidenceWithLedger(
				store, pkg.NewClaudeWrapperClient(stub.server.URL), ledger,
			)
			result := delivery.DeliverHeadless(context.Background(), headlessItem("item-1"))
			Expect(result.Delivered()).To(BeTrue())
			Expect(stub.resumeCount()).To(Equal(0), "a live session never resumes")
		},
		Entry("with no ledger row", pkg.NewFakeLedgerRows(nil)),
		Entry("with a ledger row carrying no cwd", pkg.NewFakeLedgerRows(
			map[string]pkg.SessionLedgerEntry{
				headlessSessionID: {SessionID: headlessSessionID, Mode: "headless", Cwd: ""},
			},
		)),
		Entry("with a removed spawn directory", pkg.NewFakeLedgerRows(
			map[string]pkg.SessionLedgerEntry{
				headlessSessionID: {
					SessionID: headlessSessionID,
					Mode:      "headless",
					Cwd:       filepath.Join(os.TempDir(), "removed-spawn-dir"),
				},
			},
		)),
		Entry("when the ledger read errors", pkg.NewFakeLedgerRowsError(os.ErrPermission)),
	)

	It("retries instead of failing when the ledger read errors on a dead session", func() {
		stub := newMessageStub(http.StatusNotFound)
		defer stub.server.Close()
		delivery := headlessEvidenceWithLedger(
			store, pkg.NewClaudeWrapperClient(stub.server.URL),
			pkg.NewFakeLedgerRowsError(os.ErrPermission),
		)
		result := delivery.DeliverHeadless(context.Background(), headlessItem("item-1"))
		Expect(result.Terminal).To(BeFalse(),
			"a ledger read error is unknown, not a final refusal")
		Expect(stub.resumeCount()).To(Equal(0))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(0),
			"no terminal failed record for a transient read error")
		Expect(store.RecordAttemptCallCount()).To(Equal(1))
		_, _, _, outcome, _ := store.RecordAttemptArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome))
	})
})

// resumeProbeWrapper is a wrapper stub that answers the message 404 on the
// first call and 201 to the resume, recording every resume body and whether
// the roster was ever read.
type resumeProbeWrapper struct {
	server *httptest.Server

	mu           sync.Mutex
	roster       []map[string]string
	resumeBodies []string
	rosterReads  int
	messagePosts int
}

func newResumeProbeWrapper(roster []map[string]string) *resumeProbeWrapper {
	probe := &resumeProbeWrapper{roster: roster}
	probe.server = httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probe.mu.Lock()
			defer probe.mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/1.0/sessions":
				probe.rosterReads++
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(probe.roster)
			case r.Method == http.MethodPost && r.URL.Path == "/api/1.0/sessions":
				body, _ := io.ReadAll(r.Body)
				probe.resumeBodies = append(probe.resumeBodies, string(body))
				w.WriteHeader(http.StatusCreated)
			case r.Method == http.MethodPost &&
				filepath.Base(r.URL.Path) == "message":
				probe.messagePosts++
				if probe.messagePosts == 1 {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
	)
	return probe
}

var _ = Describe("the resume request is identical with and without a roster row", func() {
	It("sends the same resume payload and never reads the roster", func() {
		cwd := tempCwd()
		withRoster := newResumeProbeWrapper([]map[string]string{
			{"id": headlessSessionID, "mode": "headless"},
		})
		defer withRoster.server.Close()
		withoutRoster := newResumeProbeWrapper(nil)
		defer withoutRoster.server.Close()

		for _, probe := range []*resumeProbeWrapper{withRoster, withoutRoster} {
			client := pkg.NewClaudeWrapperClient(probe.server.URL)
			verdict, reason := client.DeliverMessage(
				context.Background(), headlessSessionID,
				func() pkg.ResumeCwdResult {
					return pkg.ResumeCwdResult{Cwd: cwd, Verdict: pkg.DeliveryOK}
				},
				"the answer",
			)
			Expect(verdict).To(Equal(pkg.DeliveryOK), reason)
		}

		Expect(withRoster.resumeBodies).To(HaveLen(1))
		Expect(withoutRoster.resumeBodies).To(HaveLen(1))
		Expect(withRoster.resumeBodies[0]).To(Equal(withoutRoster.resumeBodies[0]),
			"the resume request must not depend on a roster row")

		var payload map[string]string
		Expect(json.Unmarshal([]byte(withRoster.resumeBodies[0]), &payload)).To(Succeed())
		Expect(payload).To(Equal(map[string]string{
			"resume": headlessSessionID,
			"cwd":    cwd,
		}))
		Expect(withRoster.rosterReads).To(Equal(0), "the resume must not read the roster")
		Expect(withoutRoster.rosterReads).To(Equal(0), "the resume must not read the roster")
	})
})

var _ = Describe("the refusal reason names the missing record on the first attempt", func() {
	It("records the missing ledger row in the watcher's refusal reason", func() {
		store := &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		store.RecordAttemptCountReturns(1, nil)
		store.DeliveryParksReturns(map[pkg.ItemID]pkg.DeliveryPark{}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.DeliveryReturns(&pkg.DeliveryReport{
			ItemID: pkg.ItemID("item-1"), Status: pkg.NeverAttemptedStatus,
		}, nil)
		carrier := &recordingCarrier{verdict: pkg.DeliveryRefuse}
		headless := &fakeHeadlessDeliverer{
			canResume:       false,
			canResumeReason: "no session-ledger record for this session",
		}
		job := pkg.NewAttentionWatcherJob(
			store,
			carrier,
			headless,
			time.Hour,
			fakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)),
		)
		store.ReadBoardReturns(pkg.Items{
			answeredItem("item-1", "operator", pkg.Decision("allow")),
		}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(ContainSubstring("cannot be resumed through the headless path"))
		Expect(attemptReason).To(ContainSubstring("no session-ledger record for this session"))
		Expect(store.ParkDeliveryCallCount()).To(Equal(0),
			"the reason is recorded on the first attempt, not only when the card parks")
	})

	It("records the missing ledger row in the menu arm's refusal reason", func() {
		store := &mocks.AttentionStore{}
		store.DeliveryAttemptsReturns(map[pkg.ItemID]pkg.DeliveryAttempt{}, nil)
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		locator := &fakeLocator{
			verdict: pkg.DeliveryRefuse,
			reason:  "session 46e673cf has no live process with a tty",
		}
		writer := &fakeMenuWriter{unreadableAfter: -1}
		headless := &fakeHeadlessDeliverer{
			canResume:       false,
			canResumeReason: "no session-ledger record for this session",
		}
		job := pkg.NewMenuAnswerJob(
			store, locator, writer, time.Hour,
			pkg.WithMenuAnswerTimings(0, 2),
			pkg.WithMenuAnswerMaxCycles(2),
			pkg.WithMenuAnswerHeadlessDelivery(headless),
		)
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		Expect(headless.calls).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, attemptReason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(attemptReason).To(ContainSubstring("cannot be resumed through the headless path"))
		Expect(attemptReason).To(ContainSubstring("no session-ledger record for this session"))
	})

	It("retries instead of refusing when the watcher's resume check reports a read error", func() {
		store := &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		store.RecordAttemptCountReturns(pkg.DeliveryAttemptParkThreshold, nil)
		store.DeliveryParksReturns(map[pkg.ItemID]pkg.DeliveryPark{}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.DeliveryReturns(&pkg.DeliveryReport{
			ItemID: pkg.ItemID("item-1"), Status: pkg.NeverAttemptedStatus,
		}, nil)
		carrier := &recordingCarrier{verdict: pkg.DeliveryRefuse}
		headless := &fakeHeadlessDeliverer{
			canResume:       false,
			canResumeRetry:  true,
			canResumeReason: "the session-ledger record could not be read",
		}
		job := pkg.NewAttentionWatcherJob(
			store,
			carrier,
			headless,
			time.Hour,
			fakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)),
		)
		store.ReadBoardReturns(pkg.Items{
			answeredItem("item-1", "operator", pkg.Decision("allow")),
		}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(0),
			"a read error must not record a final failed outcome")
		Expect(store.ParkDeliveryCallCount()).To(Equal(1))
		_, park := store.ParkDeliveryArgsForCall(0)
		Expect(park.Verdict).To(Equal(pkg.DeliveryRetry),
			"the park must be a retry, not a final refusal")
		Expect(park.Reason).To(ContainSubstring("could not be read"))
	})

	It("retries instead of refusing when the menu arm's resume check reports a read error", func() {
		store := &mocks.AttentionStore{}
		store.DeliveryAttemptsReturns(map[pkg.ItemID]pkg.DeliveryAttempt{}, nil)
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		store.RecordAttemptReturns(&pkg.DeliveryAttempt{}, nil)
		locator := &fakeLocator{
			verdict: pkg.DeliveryRefuse,
			reason:  "session 46e673cf has no live process with a tty",
		}
		writer := &fakeMenuWriter{unreadableAfter: -1}
		headless := &fakeHeadlessDeliverer{
			canResume:       false,
			canResumeRetry:  true,
			canResumeReason: "the session-ledger record could not be read",
		}
		job := pkg.NewMenuAnswerJob(
			store, locator, writer, time.Hour,
			pkg.WithMenuAnswerTimings(0, 2),
			pkg.WithMenuAnswerMaxCycles(2),
			pkg.WithMenuAnswerHeadlessDelivery(headless),
		)
		item := answeredMenuItem("item-1", nil)
		item.Options = pkg.AnswerOptions{{Label: "Yes"}}
		item.Answer = &pkg.Answer{Kind: pkg.OptionAnswerKind, Value: "Yes"}
		store.ReadBoardReturns(pkg.Items{item}, nil)

		Expect(job.DeliverOnce(context.Background())).To(Succeed())

		Expect(headless.calls).To(BeEmpty())
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.RetriedOutcome),
			"a read error records a retry, not a final failed outcome")
	})
})

var _ = Describe("transcript LastEntrypoint", func() {
	writeTranscript := func(lines ...string) (string, string) {
		root, err := os.MkdirTemp("", "transcript-root-")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(root) })
		project := filepath.Join(root, "project")
		Expect(os.MkdirAll(project, 0o755)).To(Succeed())
		path := filepath.Join(project, headlessSessionID+".jsonl")
		body := ""
		for _, line := range lines {
			body += line + "\n"
		}
		Expect(os.WriteFile(path, []byte(body), 0o644)).To(Succeed())
		return root, path
	}

	It("reads the LAST entrypoint, not the first, from a mixed transcript", func() {
		root, _ := writeTranscript(
			`{"type":"user","entrypoint":"cli"}`,
			`{"type":"assistant","entrypoint":"cli"}`,
			`{"type":"user","entrypoint":"sdk-cli"}`,
		)
		entrypoint, ok := pkg.NewTranscriptReader(root).LastEntrypoint(headlessSessionID)
		Expect(ok).To(BeTrue())
		Expect(entrypoint).To(Equal("sdk-cli"))
	})

	It("reads cli when the last run was a tab", func() {
		root, _ := writeTranscript(
			`{"type":"user","entrypoint":"sdk-cli"}`,
			`{"type":"user","entrypoint":"cli"}`,
		)
		entrypoint, ok := pkg.NewTranscriptReader(root).LastEntrypoint(headlessSessionID)
		Expect(ok).To(BeTrue())
		Expect(entrypoint).To(Equal("cli"))
	})

	It("reports unknown for an empty transcript", func() {
		root, _ := writeTranscript(`{"type":"summary"}`)
		_, ok := pkg.NewTranscriptReader(root).LastEntrypoint(headlessSessionID)
		Expect(ok).To(BeFalse())
	})

	It("refuses a torn final record instead of falling back to an older entrypoint", func() {
		root, _ := writeTranscript(
			`{"type":"user","entrypoint":"sdk-cli"}`,
			`{"type":"user","entrypoint":"cl`,
		)
		_, ok := pkg.NewTranscriptReader(root).LastEntrypoint(headlessSessionID)
		Expect(ok).To(BeFalse(),
			"a torn final record is unknown, not an older entrypoint")
	})

	It("reports unknown for a missing transcript", func() {
		root, _ := writeTranscript(`{"type":"user","entrypoint":"cli"}`)
		_, ok := pkg.NewTranscriptReader(root).LastEntrypoint(
			"11111111-2222-3333-4444-666666666666",
		)
		Expect(ok).To(BeFalse())
	})
})
