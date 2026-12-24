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
	entrypoints := map[string]string{}
	if entrypointKnown {
		entrypoints[headlessSessionID] = entrypoint
	}
	return pkg.NewHeadlessAnswerDelivery(
		store, wrapper,
		&fakeAnswerContext{context: pkg.AnswerContext{Cwd: "/provenance/cwd"}},
		fakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)),
		pkg.WithHeadlessAnswerLedger(pkg.NewFakeLedgerRows(rows)),
		pkg.WithHeadlessAnswerTranscripts(pkg.NewFakeTranscriptEntrypoints(entrypoints)),
	)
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
		wrapper = &fakeMessageWrapper{verdicts: []pkg.DeliveryVerdict{pkg.DeliveryOK}}
		cwd = tempCwd()
	})

	It("resumes a session the ledger records as headless whose transcript ended headless", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			true, "sdk-cli", true,
		)
		canResume, reason := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(canResume).To(BeTrue())
		Expect(reason).To(BeEmpty())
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
		canResume, reason := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(canResume).To(BeFalse())
		Expect(reason).To(ContainSubstring("no session-ledger record"))
	})

	It("keeps a dead tab session's refusal when the ledger says interactive", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "interactive", Cwd: cwd},
			true, "cli", true,
		)
		canResume, reason := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(canResume).To(BeFalse())
		Expect(reason).To(ContainSubstring("mode interactive"))
	})

	It("refuses a cluster-mode session", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "cluster", Cwd: cwd},
			true, "sdk-cli", true,
		)
		canResume, reason := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(canResume).To(BeFalse())
		Expect(reason).To(ContainSubstring("mode cluster"))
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
		canResume, reason := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(canResume).To(BeFalse())
		Expect(reason).To(ContainSubstring("entrypoint is cli"))
	})

	It("refuses an unknown entrypoint rather than guessing headless", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			true, "", false,
		)
		canResume, reason := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(canResume).To(BeFalse())
		Expect(reason).To(ContainSubstring("unreadable or carries no entrypoint"))
	})

	It("refuses when the ledger row cannot be read", func() {
		delivery := pkg.NewHeadlessAnswerDelivery(
			store, wrapper,
			&fakeAnswerContext{},
			fakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)),
			pkg.WithHeadlessAnswerLedger(pkg.NewFakeLedgerRowsError(
				os.ErrPermission,
			)),
			pkg.WithHeadlessAnswerTranscripts(pkg.NewFakeTranscriptEntrypoints(
				map[string]string{headlessSessionID: "sdk-cli"},
			)),
		)
		canResume, reason := delivery.CanResume(context.Background(), headlessSessionID)
		Expect(canResume).To(BeFalse())
		Expect(reason).To(ContainSubstring("could not be read"))
	})

	It("carries the ledger row's cwd into the wrapper, not the provenance cwd", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: cwd},
			true, "sdk-cli", true,
		)
		Expect(delivery.DeliverHeadless(context.Background(), headlessItem("item-1")).Delivered()).
			To(BeTrue())
		Expect(wrapper.delivered).To(HaveLen(1))
		Expect(wrapper.delivered[0]).To(ContainSubstring(headlessSessionID + "|" + cwd + "|"))
		Expect(wrapper.delivered[0]).NotTo(ContainSubstring("/provenance/cwd"))
	})

	It("refuses a delivery when the ledger row is absent, naming the missing record", func() {
		delivery := headlessEvidence(
			store,
			wrapper,
			pkg.SessionLedgerEntry{},
			false,
			"sdk-cli",
			true,
		)
		result := delivery.DeliverHeadless(context.Background(), headlessItem("item-1"))
		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(wrapper.delivered).To(BeEmpty())
		_, _, _, outcome, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.FailedOutcome))
		Expect(reason).To(ContainSubstring("no session-ledger record"))
	})

	It("refuses a delivery when the ledger row carries no cwd", func() {
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: ""},
			true, "sdk-cli", true,
		)
		result := delivery.DeliverHeadless(context.Background(), headlessItem("item-1"))
		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(wrapper.delivered).To(BeEmpty())
		_, _, _, _, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(reason).To(ContainSubstring("carries no cwd"))
	})

	It("refuses a delivery when the ledger cwd no longer exists", func() {
		missing := filepath.Join(cwd, "gone")
		delivery := headlessEvidence(
			store, wrapper,
			pkg.SessionLedgerEntry{SessionID: headlessSessionID, Mode: "headless", Cwd: missing},
			true, "sdk-cli", true,
		)
		result := delivery.DeliverHeadless(context.Background(), headlessItem("item-1"))
		Expect(result.Terminal).To(BeTrue())
		Expect(result.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(wrapper.delivered).To(BeEmpty())
		_, _, _, _, reason, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(reason).To(ContainSubstring("no longer exists"))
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
				context.Background(), headlessSessionID, cwd, "the answer",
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

	It("reports unknown for a missing transcript", func() {
		root, _ := writeTranscript(`{"type":"user","entrypoint":"cli"}`)
		_, ok := pkg.NewTranscriptReader(root).LastEntrypoint(
			"11111111-2222-3333-4444-666666666666",
		)
		Expect(ok).To(BeFalse())
	})
})
