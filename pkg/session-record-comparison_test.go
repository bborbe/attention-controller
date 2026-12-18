// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// The comparison's load-bearing claims are four: an agreeing fleet reports
// nothing, each store pair reports its own class when it disagrees, a row
// outside the freshness window is not compared at all, and one seeded
// disagreement moves its class counter by exactly one.
var _ = Describe("Session record comparison", func() {
	var ctx context.Context
	var now libtime.DateTime
	var window libtime.Duration

	const (
		sessionID  = "5f2a1c34-0000-4000-8000-0000000000c1"
		taskTitle  = "The Session Record Is Compared Against Today's Stores Until They Agree"
		vaultName  = "private-personal"
		goalOwner  = "goal:Every Session Has One Observed-State Record"
		otherTitle = "Some Other Task"
	)

	record := func() pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID:   sessionID,
			Role:        pkg.WorkerSessionRecordRole,
			Owner:       goalOwner,
			Task:        taskTitle,
			Vault:       vaultName,
			SessionType: pkg.HeadlessSessionRecordSessionType,
			Location: &pkg.SessionRecordLocation{
				Host: pkg.LocalSessionRecordLocationHost,
			},
			Activity:   pkg.IdleSessionRecordActivity,
			ObservedAt: now,
		}
	}

	heartbeat := func() pkg.SessionHeartbeat {
		return pkg.SessionHeartbeat{
			SessionID: sessionID,
			Task:      taskTitle,
			Vault:     vaultName,
			Location:  pkg.LocalSessionHeartbeatLocation,
			State:     pkg.IdleSessionHeartbeatState,
			Source:    pkg.MCPTimerSessionHeartbeatSource,
			At:        now,
		}
	}

	ledgerEntry := func() pkg.SessionLedgerEntry {
		return pkg.SessionLedgerEntry{
			SessionID: sessionID,
			AgentID:   "agent_1",
			Label:     "worker",
			Mode:      "headless",
			Role:      "agent",
			Task:      taskTitle,
			Vault:     vaultName,
			Location:  pkg.LocalSessionHeartbeatLocation,
			SpawnedAt: now,
		}
	}

	agreeingInput := func() pkg.SessionRecordComparisonInput {
		return pkg.SessionRecordComparisonInput{
			Records:    pkg.SessionRecords{record()},
			Heartbeats: pkg.SessionHeartbeats{heartbeat()},
			Ledger:     pkg.SessionLedgerEntries{ledgerEntry()},
			OpenItems:  pkg.Items{},
		}
	}

	compare := func(input pkg.SessionRecordComparisonInput) pkg.SessionRecordComparison {
		return pkg.CompareSessionRecords(ctx, now, window, input)
	}

	// classesOf returns the set of classes a comparison reported, so a spec can
	// assert on the class without depending on slice order.
	classesOf := func(comparison pkg.SessionRecordComparison) []string {
		classes := make([]string, 0, len(comparison.Disagreements))
		for _, disagreement := range comparison.Disagreements {
			classes = append(classes, disagreement.Class.String())
		}
		return classes
	}

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(stdtime.Date(2026, 12, 12, 10, 0, 0, 0, stdtime.UTC))
		window = libtime.Duration(60 * stdtime.Second)
	})

	It("reports nothing when all four stores agree, and counts the session", func() {
		comparison := compare(agreeingInput())
		Expect(comparison.Disagreements).To(BeEmpty())
		Expect(comparison.HeadlessSessions).To(Equal(1))
		Expect(comparison.TabSessions).To(Equal(0))
	})

	It("reports heartbeat.activity when the heartbeat's state contradicts the record", func() {
		input := agreeingInput()
		busy := heartbeat()
		busy.State = pkg.BusySessionHeartbeatState
		input.Heartbeats = pkg.SessionHeartbeats{busy}

		Expect(classesOf(compare(input))).To(
			Equal([]string{"heartbeat.activity"}),
		)
	})

	It("accepts waiting-on-operator as the record's busy", func() {
		input := agreeingInput()
		busyRecord := record()
		busyRecord.Activity = pkg.BusySessionRecordActivity
		input.Records = pkg.SessionRecords{busyRecord}
		waiting := heartbeat()
		waiting.State = pkg.WaitingOnOperatorSessionHeartbeatState
		input.Heartbeats = pkg.SessionHeartbeats{waiting}

		Expect(compare(input).Disagreements).To(BeEmpty())
	})

	It("reports heartbeat.task when the anchors differ", func() {
		input := agreeingInput()
		other := heartbeat()
		other.Task = otherTitle
		input.Heartbeats = pkg.SessionHeartbeats{other}

		Expect(classesOf(compare(input))).To(Equal([]string{"heartbeat.task"}))
	})

	It("reports ledger.role when the ledger's role translates differently", func() {
		input := agreeingInput()
		manager := ledgerEntry()
		manager.Role = "manager"
		input.Ledger = pkg.SessionLedgerEntries{manager}

		Expect(classesOf(compare(input))).To(Equal([]string{"ledger.role"}))
	})

	It("reports ledger.session_type when the ledger's mode contradicts the record", func() {
		input := agreeingInput()
		interactive := ledgerEntry()
		interactive.Mode = "interactive"
		input.Ledger = pkg.SessionLedgerEntries{interactive}

		Expect(classesOf(compare(input))).To(Equal([]string{"ledger.session_type"}))
	})

	It("does not compare a cluster ledger mode, which the record cannot express", func() {
		input := agreeingInput()
		cluster := ledgerEntry()
		cluster.Mode = "cluster"
		input.Ledger = pkg.SessionLedgerEntries{cluster}

		Expect(compare(input).Disagreements).To(BeEmpty())
	})

	It("reports ledger.task when the anchors differ", func() {
		input := agreeingInput()
		other := ledgerEntry()
		other.Task = otherTitle
		input.Ledger = pkg.SessionLedgerEntries{other}

		Expect(classesOf(compare(input))).To(Equal([]string{"ledger.task"}))
	})

	It("reports attention.question when the record holds a question no card matches", func() {
		input := agreeingInput()
		withQuestion := record()
		withQuestion.Question = &pkg.SessionRecordQuestion{
			ID:      "toolu_01",
			Kind:    pkg.PermissionSessionRecordQuestionKind,
			Channel: pkg.PermissionToolSessionRecordQuestionChannel,
		}
		input.Records = pkg.SessionRecords{withQuestion}

		Expect(classesOf(compare(input))).To(Equal([]string{"attention.question"}))
	})

	It("agrees when exactly one open card is attributed to the session", func() {
		input := agreeingInput()
		withQuestion := record()
		withQuestion.Question = &pkg.SessionRecordQuestion{
			ID:      "toolu_01",
			Kind:    pkg.PermissionSessionRecordQuestionKind,
			Channel: pkg.PermissionToolSessionRecordQuestionChannel,
		}
		input.Records = pkg.SessionRecords{withQuestion}
		item := pkg.Item{
			ItemID:      pkg.ItemID("card-1"),
			ProducerID:  pkg.ProducerID(sessionID),
			LivenessRef: pkg.LivenessRef("session:" + sessionID),
			State:       pkg.OpenState,
		}
		input.OpenItems = pkg.Items{item}

		Expect(compare(input).Disagreements).To(BeEmpty())
	})

	It("reports wrapper.activity when the wrapper's state contradicts the record", func() {
		input := agreeingInput()
		input.Wrappers = map[string]pkg.WrapperSession{
			sessionID: {State: "generating", Mode: "headless"},
		}

		Expect(classesOf(compare(input))).To(Equal([]string{"wrapper.activity"}))
	})

	It("accepts the wrapper's idle for a record still starting", func() {
		input := agreeingInput()
		starting := record()
		starting.Activity = pkg.StartingSessionRecordActivity
		input.Records = pkg.SessionRecords{starting}
		input.Wrappers = map[string]pkg.WrapperSession{
			sessionID: {State: "idle", Mode: "headless"},
		}

		Expect(compare(input).Disagreements).To(BeEmpty())
	})

	It("reports a live heartbeat row with no record", func() {
		input := agreeingInput()
		input.Records = pkg.SessionRecords{}

		Expect(classesOf(compare(input))).To(
			Equal([]string{"heartbeat.record_absent", "ledger.record_absent"}),
		)
	})

	// The ledger is append-only spawn history, most of it finished long before
	// the record existed. Counting a finished row as a missing record would make
	// ledger.record_absent a measure of retention asymmetry and drown the live
	// rows it exists to find — the counter would jump by the whole ledger on the
	// first pass and never come back down.
	It("does not report a finished ledger row with no record", func() {
		input := agreeingInput()
		input.Records = pkg.SessionRecords{}
		input.Heartbeats = pkg.SessionHeartbeats{}
		endedAt := libtime.DateTime(stdtime.Time(now).Add(-2 * stdtime.Hour))
		finished := ledgerEntry()
		finished.EndedAt = &endedAt
		input.Ledger = pkg.SessionLedgerEntries{finished}

		Expect(compare(input).Disagreements).To(BeEmpty())
	})

	It("does not report a stopped ledger row with no record", func() {
		input := agreeingInput()
		input.Records = pkg.SessionRecords{}
		input.Heartbeats = pkg.SessionHeartbeats{}
		stoppedAt := libtime.DateTime(stdtime.Time(now).Add(-2 * stdtime.Hour))
		stopped := ledgerEntry()
		stopped.StoppedAt = &stoppedAt
		input.Ledger = pkg.SessionLedgerEntries{stopped}

		Expect(compare(input).Disagreements).To(BeEmpty())
	})

	It("does not compare a heartbeat row outside the freshness window", func() {
		input := agreeingInput()
		stale := heartbeat()
		stale.At = libtime.DateTime(stdtime.Time(now).Add(-5 * stdtime.Minute))
		stale.State = pkg.BusySessionHeartbeatState
		input.Heartbeats = pkg.SessionHeartbeats{stale}

		comparison := compare(input)
		Expect(comparison.Disagreements).To(BeEmpty())
		Expect(comparison.HeadlessSessions).To(Equal(1))
	})

	It("does not compare a record outside the freshness window", func() {
		input := agreeingInput()
		staleRecord := record()
		staleRecord.ObservedAt = libtime.DateTime(stdtime.Time(now).Add(-5 * stdtime.Minute))
		input.Records = pkg.SessionRecords{staleRecord}
		input.Heartbeats = pkg.SessionHeartbeats{}

		comparison := compare(input)
		Expect(comparison.HeadlessSessions).To(Equal(0))
		Expect(comparison.TabSessions).To(Equal(0))
		// A stale record is still a record: `record_absent` means no record
		// exists, not that the one that exists is old. The stale record's own
		// fields are simply not compared.
		Expect(comparison.Disagreements).To(BeEmpty())
	})

	It("counts tab sessions separately", func() {
		input := agreeingInput()
		tab := record()
		tab.SessionID = "5f2a1c34-0000-4000-8000-0000000000c2"
		tab.SessionType = pkg.TabSessionRecordSessionType
		input.Records = pkg.SessionRecords{record(), tab}
		input.Heartbeats = pkg.SessionHeartbeats{}
		input.Ledger = pkg.SessionLedgerEntries{}

		comparison := compare(input)
		Expect(comparison.HeadlessSessions).To(Equal(1))
		Expect(comparison.TabSessions).To(Equal(1))
		Expect(comparison.Disagreements).To(BeEmpty())
	})

	// counterValue reads one class's cumulative counter back out of a gathered
	// registry, so the spec asserts on what /metrics would serve rather than on
	// the collector's internal state.
	const familyName = "attention_session_record_disagreements_total"
	counterValue := func(registry *prometheus.Registry, class string) float64 {
		return labelledCounterValue(registry, familyName, "class", class)
	}

	It("pre-initialises every class to zero", func() {
		registry := prometheus.NewRegistry()
		pkg.NewSessionRecordComparisonMetrics(registry)

		for _, class := range pkg.AvailableSessionRecordComparisonClasses {
			Expect(counterValue(registry, class.String())).To(
				BeNumerically("==", 0),
				"class %s should be served at zero", class.String(),
			)
		}
	})

	It("moves the class counter by exactly one for one seeded disagreement", func() {
		registry := prometheus.NewRegistry()
		metrics := pkg.NewSessionRecordComparisonMetrics(registry)

		input := agreeingInput()
		busy := heartbeat()
		busy.State = pkg.BusySessionHeartbeatState
		input.Heartbeats = pkg.SessionHeartbeats{busy}

		comparison := compare(input)
		Expect(comparison.Disagreements).To(HaveLen(1))
		for _, class := range pkg.AvailableSessionRecordComparisonClasses {
			metrics.CountDisagreements(class, comparison.Disagreements.CountByClass()[class])
		}
		metrics.ReportSessionsCompared(comparison.HeadlessSessions, comparison.TabSessions)

		Expect(counterValue(registry, "heartbeat.activity")).To(
			BeNumerically("==", 1),
		)
		for _, class := range pkg.AvailableSessionRecordComparisonClasses {
			if class == pkg.HeartbeatActivitySessionRecordComparisonClass {
				continue
			}
			Expect(counterValue(registry, class.String())).To(BeNumerically("==", 0))
		}
	})

	// The 72-hour window's coverage is read as `increase(...[72h])` on this
	// counter, so it must move once per distinct session and never again for the
	// same one — a per-pass counter would count a 60 s fleet tick thousands of
	// times and no window reading could be quoted from it.
	const comparedFamilyName = "attention_session_record_sessions_compared_total"
	comparedValue := func(registry *prometheus.Registry, sessionType string) float64 {
		return labelledCounterValue(registry, comparedFamilyName, "type", sessionType)
	}

	It("counts a distinct session once and a repeated sighting not at all", func() {
		registry := prometheus.NewRegistry()
		metrics := pkg.NewSessionRecordComparisonMetrics(registry)

		metrics.ObserveSession(pkg.HeadlessSessionRecordSessionType, sessionID)
		metrics.ObserveSession(pkg.HeadlessSessionRecordSessionType, sessionID)
		Expect(comparedValue(registry, "headless")).To(BeNumerically("==", 1))

		metrics.ObserveSession(
			pkg.HeadlessSessionRecordSessionType,
			"5f2a1c34-0000-4000-8000-0000000000c3",
		)
		Expect(comparedValue(registry, "headless")).To(BeNumerically("==", 2))
		Expect(comparedValue(registry, "tab")).To(BeNumerically("==", 0))
	})

	It("counts a tab session under its own type", func() {
		registry := prometheus.NewRegistry()
		metrics := pkg.NewSessionRecordComparisonMetrics(registry)

		metrics.ObserveSession(pkg.TabSessionRecordSessionType, sessionID)
		Expect(comparedValue(registry, "tab")).To(BeNumerically("==", 1))
		Expect(comparedValue(registry, "headless")).To(BeNumerically("==", 0))
	})

	// The known positive SC1 names: the JOB's own read path, not just the pure
	// comparison function. Four records, one disagreement per store pair; the job
	// reads each store, compares, and moves exactly that pair's class counter by
	// one. Every seed lives on the STORE side — busy heartbeat, differing ledger
	// task, an open attention card for a record with no question, wrapper
	// generating — so a job that never reads one of the stores compares against
	// nothing and reports 0, failing the expected 1.
	It(
		"moves each store pair's class counter by exactly one through the job's own read path",
		func() {
			registry := prometheus.NewRegistry()
			metrics := pkg.NewSessionRecordComparisonMetrics(registry)

			observedAt := libtime.NewCurrentDateTime().Now()
			headless := func(sid string) pkg.SessionRecord {
				return pkg.SessionRecord{
					SessionID:   sid,
					Role:        pkg.WorkerSessionRecordRole,
					Task:        taskTitle,
					Vault:       vaultName,
					SessionType: pkg.HeadlessSessionRecordSessionType,
					Location: &pkg.SessionRecordLocation{
						Host: pkg.LocalSessionRecordLocationHost,
					},
					Activity:   pkg.IdleSessionRecordActivity,
					ObservedAt: observedAt,
				}
			}
			hb := func(sid string) pkg.SessionHeartbeat {
				return pkg.SessionHeartbeat{
					SessionID: sid,
					Task:      taskTitle,
					Vault:     vaultName,
					Location:  pkg.LocalSessionHeartbeatLocation,
					State:     pkg.IdleSessionHeartbeatState,
					Source:    pkg.MCPTimerSessionHeartbeatSource,
					At:        observedAt,
				}
			}
			le := func(sid string) pkg.SessionLedgerEntry {
				return pkg.SessionLedgerEntry{
					SessionID: sid,
					AgentID:   "agent_1",
					Label:     "worker",
					Mode:      "headless",
					Role:      "agent",
					Task:      taskTitle,
					Vault:     vaultName,
					Location:  pkg.LocalSessionHeartbeatLocation,
					SpawnedAt: observedAt,
				}
			}

			const (
				heartbeatBusyID = "5f2a1c34-0000-4000-8000-0000000001a1"
				ledgerTaskID    = "5f2a1c34-0000-4000-8000-0000000001b1"
				questionID      = "5f2a1c34-0000-4000-8000-0000000001c1"
				wrapperBusyID   = "5f2a1c34-0000-4000-8000-0000000001d1"
			)

			records := pkg.SessionRecords{
				headless(heartbeatBusyID),
				headless(ledgerTaskID),
				headless(questionID),
				headless(wrapperBusyID),
			}
			// The attention seed lives on the STORE side: the record for
			// questionID has no open question and the attention store holds one
			// open card for it. A job that never calls store.Read sees zero cards
			// and compares 0 against 0 (no disagreement, counter 0), so the
			// expected 1 fails — the seed discriminates the attention read path,
			// which a record-side question with an empty store did not.

			busyHeartbeat := hb(heartbeatBusyID)
			busyHeartbeat.State = pkg.BusySessionHeartbeatState
			heartbeats := pkg.SessionHeartbeats{
				busyHeartbeat,
				hb(ledgerTaskID),
				hb(questionID),
				hb(wrapperBusyID),
			}
			otherTaskLedger := le(ledgerTaskID)
			otherTaskLedger.Task = otherTitle
			ledger := pkg.SessionLedgerEntries{
				le(heartbeatBusyID),
				otherTaskLedger,
				le(questionID),
				le(wrapperBusyID),
			}

			recordStore := &mocks.SessionRecordStore{}
			recordStore.ListReturns(records, nil)
			heartbeatStore := &mocks.SessionHeartbeatStore{}
			heartbeatStore.ListReturns(heartbeats, nil)
			ledgerStore := &mocks.SessionLedgerStore{}
			ledgerStore.ListReturns(ledger, nil)
			attentionStore := &mocks.AttentionStore{}
			attentionStore.ReadReturns(pkg.Items{
				pkg.Item{
					ItemID:      pkg.ItemID("card-question"),
					ProducerID:  pkg.ProducerID(questionID),
					LivenessRef: pkg.LivenessRef("session:" + questionID),
					State:       pkg.OpenState,
				},
			}, nil)

			wrapper := &perSessionWrapper{
				fakeWrapper: &fakeWrapper{state: pkg.WrapperProbeOK},
				sessions: map[string]pkg.WrapperSession{
					heartbeatBusyID: {State: "idle", Mode: "headless"},
					ledgerTaskID:    {State: "idle", Mode: "headless"},
					questionID:      {State: "idle", Mode: "headless"},
					wrapperBusyID:   {State: "generating", Mode: "headless"},
				},
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			jobDone := make(chan error, 1)
			go func() {
				jobDone <- pkg.NewSessionRecordComparisonJob(
					recordStore,
					heartbeatStore,
					ledgerStore,
					attentionStore,
					wrapper,
					metrics,
					libtime.NewCurrentDateTime(),
					libtime.Duration(60*stdtime.Second),
					stdtime.Hour,
				)(ctx)
			}()

			Eventually(func() float64 {
				return comparedValue(registry, "headless")
			}, 2*stdtime.Second, 10*stdtime.Millisecond).Should(BeNumerically("==", 4))
			cancel()
			Eventually(jobDone, 2*stdtime.Second).Should(Receive(BeNil()))

			Expect(attentionStore.ReadCallCount()).To(BeNumerically(">=", 1))
			Expect(counterValue(registry, "heartbeat.activity")).To(BeNumerically("==", 1))
			Expect(counterValue(registry, "ledger.task")).To(BeNumerically("==", 1))
			Expect(counterValue(registry, "attention.question")).To(BeNumerically("==", 1))
			Expect(counterValue(registry, "wrapper.activity")).To(BeNumerically("==", 1))
			for _, class := range pkg.AvailableSessionRecordComparisonClasses {
				switch class {
				case pkg.HeartbeatActivitySessionRecordComparisonClass,
					pkg.LedgerTaskSessionRecordComparisonClass,
					pkg.AttentionQuestionSessionRecordComparisonClass,
					pkg.WrapperActivitySessionRecordComparisonClass:
					continue
				}
				Expect(counterValue(registry, class.String())).To(BeNumerically("==", 0))
			}
		},
	)
})

// perSessionWrapper overrides fakeWrapper's single-session Probe so the job
// spec can script a different wrapper state per session id.
type perSessionWrapper struct {
	*fakeWrapper
	sessions map[string]pkg.WrapperSession
}

func (p *perSessionWrapper) Probe(
	_ context.Context,
	sessionID string,
) (pkg.WrapperProbeState, *pkg.WrapperSession) {
	if session, found := p.sessions[sessionID]; found {
		return pkg.WrapperProbeOK, &session
	}
	return pkg.WrapperProbeOK, nil
}

// labelledCounterValue reads one labelled counter series back out of a gathered
// registry, so a spec asserts on what /metrics would serve rather than on the
// collector's internal state.
func labelledCounterValue(
	registry *prometheus.Registry,
	familyName string,
	labelName string,
	labelValue string,
) float64 {
	families, err := registry.Gather()
	Expect(err).To(BeNil())
	for _, family := range families {
		if family.GetName() != familyName {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == labelName && label.GetValue() == labelValue {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	Fail("series " + familyName + "{" + labelName + "=" + labelValue + "} is absent")
	return 0
}
