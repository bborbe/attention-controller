// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// managerTranscriptTestNow is the fixed instant the source's clock reads.
var managerTranscriptTestNow = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

// managerTranscriptTestHeartbeats is a hand-written SessionHeartbeatStore: the
// source reads the List snapshot, and only a listed session reads fresh.
type managerTranscriptTestHeartbeats struct {
	fresh     map[string]bool
	listCalls int
}

func (h *managerTranscriptTestHeartbeats) Post(
	context.Context,
	SessionHeartbeat,
) error {
	return nil
}

func (h *managerTranscriptTestHeartbeats) Get(
	_ context.Context,
	sessionID string,
) (SessionHeartbeat, bool, error) {
	if !h.fresh[sessionID] {
		return SessionHeartbeat{}, false, nil
	}
	return SessionHeartbeat{
		SessionID: sessionID,
		At:        libtime.DateTime(managerTranscriptTestNow),
	}, true, nil
}

func (h *managerTranscriptTestHeartbeats) List(context.Context) (SessionHeartbeats, error) {
	h.listCalls++
	rows := make(SessionHeartbeats, 0, len(h.fresh))
	for sessionID, fresh := range h.fresh {
		if !fresh {
			continue
		}
		rows = append(rows, SessionHeartbeat{
			SessionID: sessionID,
			At:        libtime.DateTime(managerTranscriptTestNow),
		})
	}
	return rows, nil
}

var _ = Describe("manager transcript source", func() {
	var (
		clock       libtime.CurrentDateTimeGetter
		transcripts *fakeTranscriptReader
		heartbeats  *managerTranscriptTestHeartbeats
	)

	BeforeEach(func() {
		clock = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(managerTranscriptTestNow)
		})
		transcripts = &fakeTranscriptReader{
			lastAssistantText: map[string]string{},
			pendingToolCall:   map[string]string{},
			modifiedAt:        map[string]time.Time{},
			pathBySess:        map[string]string{},
		}
		heartbeats = &managerTranscriptTestHeartbeats{fresh: map[string]bool{}}
	})

	It("FailOpenIsSplitByInput", func() {
		registryDir := GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(registryDir, "waiting.json"),
			[]byte(`{"sessionId":"waiting","status":"waiting"}`),
			0o600,
		)).To(Succeed())

		By("(a) an unreadable transcript removes only that session's transcript half")
		source := NewManagerTranscriptSource(registryDir, heartbeats, transcripts, clock)
		states, err := source.GateStates(
			context.Background(),
			[]string{"waiting", "silent"},
			nil,
			nil,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(states).To(HaveLen(2))
		// The waiting session is still gated by the registry half.
		Expect(states[0].Decision).To(Equal(ManagerGateGated))
		Expect(states[0].Reason).To(Equal("registry:waiting"))
		// A session whose only evidence was the transcript contributes no gate.
		Expect(states[1].Decision).NotTo(Equal(ManagerGateGated))

		By("(b) an unreadable registry holds a session without a fresh heartbeat")
		missing := filepath.Join(registryDir, "does-not-exist")
		source = NewManagerTranscriptSource(missing, heartbeats, transcripts, clock)
		states, err = source.GateStates(context.Background(), []string{"dead"}, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(states[0].Decision).To(Equal(ManagerGateHeld))
		Expect(states[0].Reason).To(Equal("unregistered"))

		By("(c) the same unreadable registry leaves a headless-live session to the transcript half")
		heartbeats.fresh["live"] = true
		// The gate now resolves every session's path once via Paths() and reads its
		// evidence from that path, so a session with a transcript must be mapped —
		// exactly as the real reader maps it from the project tree.
		transcripts.pathBySess = map[string]string{"live": "live.jsonl"}
		transcripts.lastAssistantText["live"] = "👤 You: nothing"
		states, err = source.GateStates(context.Background(), []string{"live"}, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(states[0].Decision).To(Equal(ManagerGateCleared))
		Expect(states[0].Reason).To(Equal("headless:no-ask"))
	})

	It("OpenItemSetGates", func() {
		registryDir := GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(registryDir, "idle.json"),
			[]byte(`{"sessionId":"idle","status":"idle"}`),
			0o600,
		)).To(Succeed())
		// The gate reads its evidence from the path Paths() resolved, so a
		// session with a transcript must be mapped, as the real reader maps it.
		transcripts.pathBySess = map[string]string{"idle": "idle.jsonl"}
		transcripts.lastAssistantText["idle"] = "👤 You: nothing"
		source := NewManagerTranscriptSource(registryDir, heartbeats, transcripts, clock)

		By("gating an idle session the open set names")
		states, err := source.GateStates(
			context.Background(),
			[]string{"idle"},
			map[string]struct{}{"idle": {}},
			nil,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(states[0].Decision).To(Equal(ManagerGateGated))
		Expect(states[0].Reason).To(Equal("store:open-item"))

		By("leaving it cleared when the set does not name it")
		states, err = source.GateStates(
			context.Background(),
			[]string{"idle"},
			map[string]struct{}{},
			nil,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(states[0].Decision).To(Equal(ManagerGateCleared))
		Expect(states[0].Reason).To(Equal("idle:no-ask"))
	})

	It("ResolvesOnePathsSnapshotPerGateStates", func() {
		registryDir := GinkgoT().TempDir()
		transcripts.pathBySess["a"] = "a.jsonl"
		transcripts.pathBySess["b"] = "b.jsonl"
		source := NewManagerTranscriptSource(registryDir, heartbeats, transcripts, clock)

		_, err := source.GateStates(context.Background(), []string{"a", "b"}, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(transcripts.pathsCalls).To(Equal(1))
		Expect(transcripts.pathCalls).To(Equal(0))
	})

	It("VerdictBranchesThroughGateStates", func() {
		ptr := func(s string) *string { return &s }
		frozenAt := managerTranscriptTestNow.Add(-6 * time.Minute)

		cases := []struct {
			name              string
			status            *string
			headless          bool
			lastAssistantText string
			pendingTool       string
			modifiedAt        time.Time
			openItems         map[string]struct{}
			decision          ManagerGateDecision
			reason            string
		}{
			{
				"1-unregistered",
				nil,
				false,
				"",
				"",
				time.Time{},
				nil,
				ManagerGateHeld,
				"unregistered",
			},
			{
				"2-stuck",
				nil,
				true,
				"🔴 BLOCKED\n👤 You: nothing",
				"",
				time.Time{},
				nil,
				ManagerGateGated,
				"stuck:blocked-closer",
			},
			{
				"3-headless-closer-unknown",
				nil,
				true,
				"",
				"",
				time.Time{},
				nil,
				ManagerGateHeld,
				"closer-unknown",
			},
			{
				"4-headless+closer",
				nil,
				true,
				"👤 You: pick — x",
				"",
				time.Time{},
				nil,
				ManagerGateGated,
				"headless+closer",
			},
			{
				"5-headless-store",
				nil,
				true,
				"👤 You: nothing",
				"",
				time.Time{},
				map[string]struct{}{"s": {}},
				ManagerGateGated,
				"store:open-item",
			},
			{
				"6-headless-no-ask",
				nil,
				true,
				"👤 You: nothing",
				"",
				time.Time{},
				nil,
				ManagerGateCleared,
				"headless:no-ask",
			},
			{
				"7-registry-waiting",
				ptr("waiting"),
				false,
				"👤 You: nothing",
				"",
				time.Time{},
				nil,
				ManagerGateGated,
				"registry:waiting",
			},
			{
				"8-busy-parked-modal",
				ptr("busy"),
				false,
				"👤 You: nothing",
				"AskUserQuestion",
				frozenAt,
				nil,
				ManagerGateGated,
				"busy+parked-modal",
			},
			{
				"9-registered-closer-unknown",
				ptr("busy"),
				false,
				"",
				"",
				time.Time{},
				nil,
				ManagerGateHeld,
				"closer-unknown",
			},
			{
				"10-idle+closer",
				ptr("idle"),
				false,
				"👤 You: pick — x",
				"",
				time.Time{},
				nil,
				ManagerGateGated,
				"idle+closer",
			},
			{
				"11-idle-store",
				ptr("idle"),
				false,
				"👤 You: nothing",
				"",
				time.Time{},
				map[string]struct{}{"s": {}},
				ManagerGateGated,
				"store:open-item",
			},
			{
				"12-idle-no-ask",
				ptr("idle"),
				false,
				"👤 You: nothing",
				"",
				time.Time{},
				nil,
				ManagerGateCleared,
				"idle:no-ask",
			},
			{
				"13-held-shell",
				ptr("shell"),
				false,
				"👤 You: nothing",
				"",
				time.Time{},
				nil,
				ManagerGateHeld,
				"held:shell",
			},
		}
		Expect(cases).To(HaveLen(13))

		for _, c := range cases {
			By(c.name)
			registryDir := GinkgoT().TempDir()
			if c.status != nil {
				Expect(os.WriteFile(
					filepath.Join(registryDir, "s.json"),
					[]byte(`{"sessionId":"s","status":"`+*c.status+`"}`),
					0o600,
				)).To(Succeed())
			}
			transcripts.pathBySess = map[string]string{"s": "s.jsonl"}
			transcripts.lastAssistantText = map[string]string{}
			transcripts.pendingToolCall = map[string]string{}
			transcripts.modifiedAt = map[string]time.Time{}
			if c.lastAssistantText != "" {
				transcripts.lastAssistantText["s"] = c.lastAssistantText
			}
			transcripts.modifiedAt["s"] = c.modifiedAt
			if c.pendingTool != "" {
				transcripts.pendingToolCall["s"] = c.pendingTool
			}
			if c.headless {
				heartbeats.fresh["s"] = true
			}
			source := NewManagerTranscriptSource(registryDir, heartbeats, transcripts, clock)

			states, err := source.GateStates(context.Background(), []string{"s"}, c.openItems, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(states).To(HaveLen(1))
			Expect(states[0].Decision).To(Equal(c.decision), c.name)
			Expect(states[0].Reason).To(Equal(c.reason), c.name)
		}
	})

	It("ReadsTheHeartbeatSnapshotOncePerGateStates", func() {
		registryDir := GinkgoT().TempDir()
		for _, id := range []string{"s1", "s2", "s3"} {
			Expect(os.WriteFile(
				filepath.Join(registryDir, id+".json"),
				[]byte(`{"sessionId":"`+id+`","status":"idle"}`),
				0o600,
			)).To(Succeed())
			transcripts.pathBySess[id] = id + ".jsonl"
		}
		heartbeats.fresh["s1"] = true
		source := NewManagerTranscriptSource(registryDir, heartbeats, transcripts, clock)

		_, err := source.GateStates(
			context.Background(),
			[]string{"s1", "s2", "s3"},
			nil,
			nil,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(heartbeats.listCalls).To(Equal(1),
			"GateStates read the heartbeat store more than once per pass")
	})

	It("CachesRegistryStatusesWithinTheTTLAndRefreshesAfter", func() {
		registryDir := GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(registryDir, "s.json"),
			[]byte(`{"sessionId":"s","status":"waiting"}`),
			0o600,
		)).To(Succeed())
		transcripts.pathBySess = map[string]string{"s": "s.jsonl"}
		transcripts.lastAssistantText["s"] = "👤 You: nothing"
		now := managerTranscriptTestNow
		source := NewManagerTranscriptSource(
			registryDir,
			heartbeats,
			transcripts,
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
				return libtime.DateTime(now)
			}),
		)

		states, err := source.GateStates(context.Background(), []string{"s"}, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(states[0].Decision).To(Equal(ManagerGateGated))
		Expect(states[0].Reason).To(Equal("registry:waiting"))

		Expect(os.WriteFile(
			filepath.Join(registryDir, "s.json"),
			[]byte(`{"sessionId":"s","status":"idle"}`),
			0o600,
		)).To(Succeed())
		states, err = source.GateStates(context.Background(), []string{"s"}, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(states[0].Reason).To(Equal("registry:waiting"),
			"the cached statuses were re-read inside the TTL")

		now = now.Add(managerSessionStatusesTTL + time.Second)
		states, err = source.GateStates(context.Background(), []string{"s"}, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(states[0].Decision).To(Equal(ManagerGateCleared))
		Expect(states[0].Reason).To(Equal("idle:no-ask"))
	})
})
