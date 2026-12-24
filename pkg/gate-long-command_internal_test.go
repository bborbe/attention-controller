// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/attnlog"
)

// tailTierer rates a payload operator when it carries the marker, else manager,
// so a spec can prove which text reached the classifier.
type tailTierer struct {
	marker string
}

func (t tailTierer) tier(payload string) (string, error) {
	if strings.Contains(payload, t.marker) {
		return "operator", nil
	}
	return RoutineBashTierManager, nil
}

// ClassifyPayload rates a payload at the store's cap operator, as the real
// classifier does: the text may be cut.
func (t tailTierer) ClassifyPayload(_ context.Context, payload string) (string, error) {
	if len([]rune(payload)) >= eventIngestPayloadLimit {
		return "operator", nil
	}
	return t.tier(payload)
}

func (t tailTierer) ClassifyFullPayload(_ context.Context, payload string) (string, error) {
	return t.tier(payload)
}

var _ = Describe("permission card for a command longer than the hook's cut", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	longCommand := func(tail string) string {
		return "echo " + strings.Repeat("a", 6000) + "\n" + tail
	}

	// hookID is the id the live hook writes: the hash of the uncut detail.
	hookID := func(detail string) string {
		sum := sha256.Sum256([]byte(sessionID + ":permission:" + detail))
		return hex.EncodeToString(sum[:])
	}

	// event is the open record the hook writes: the id covers the whole detail,
	// the stored detail is cut.
	event := func(masked string) EventIngestRecord {
		detail := "Bash: " + masked
		return gateEvent(
			sessionID, hookID(detail), truncateRunes(detail, attnlog.DetailLimit), `{}`,
		)
	}

	park := func(rec EventIngestRecord, requestID, toolUseID, command string) *WrapperQuestion {
		input, err := json.Marshal(map[string]string{"command": command})
		Expect(err).NotTo(HaveOccurred())
		return &WrapperQuestion{
			RequestID:   requestID,
			Kind:        "permission",
			ToolName:    "Bash",
			ToolUseID:   toolUseID,
			RequestedAt: time.Unix(int64(*rec.TS), 0),
			Input:       input,
		}
	}

	commandLine := func(id, command string) string {
		input, err := json.Marshal(map[string]string{"command": command})
		Expect(err).NotTo(HaveOccurred())
		return toolUseLine(id, "Bash", string(input))
	}

	newStore := func(tierer PermissionTierer) AttentionStore {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = db.Close() })
		return NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			WithOwnerTier(goalOwner{
				target: "goal:Some Goal", ok: true, reason: RoutingReasonResolved,
			}),
			WithPermissionTier(tierer),
		)
	}

	open := func(
		store AttentionStore,
		prober *gateTestProber,
		locator eventIngestTranscriptLocator,
		rec EventIngestRecord,
	) Item {
		sink := NewStoreEventSink(store, nil, WithEventIngestGateProber(prober))
		storeSink, ok := sink.(*StoreEventSink)
		Expect(ok).To(BeTrue())
		storeSink.transcripts = locator
		Expect(sink.Open(ctx, rec)).To(Succeed())
		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		return items[0]
	}

	noTranscript := &fixedTranscriptLocator{}

	It("binds at creation and offers an answer", func() {
		command := longCommand("true")
		rec := event(command)
		prober := &gateTestProber{mode: "headless", question: park(rec, "req-1", "tu-1", command)}

		item := open(newStore(tailTierer{marker: "never"}), prober, noTranscript, rec)

		Expect(item.RequestID).To(Equal("req-1"))
		Expect(item.QuestionID).To(Equal("tu-1"))
		Expect(item.AnswerDeliverableByBoard(false)).To(BeTrue())
	})

	It("never binds another command that shares the first 4000 characters", func() {
		rec := event(longCommand("true"))
		prober := &gateTestProber{
			mode:     "headless",
			question: park(rec, "req-other", "tu-other", longCommand("rm -rf /tmp/x")),
		}

		item := open(newStore(tailTierer{marker: "never"}), prober, noTranscript, rec)

		Expect(item.RequestID).To(BeEmpty())
		Expect(item.AnswerDeliverableByBoard(false)).To(BeFalse())
	})

	It("does not bind a command that equals the cut text of a longer one", func() {
		rec := event(longCommand("true"))
		prober := &gateTestProber{
			mode: "headless",
			question: park(
				rec, "req-other", "tu-other", strings.TrimPrefix(rec.Detail, "Bash: "),
			),
		}

		item := open(newStore(tailTierer{marker: "never"}), prober, noTranscript, rec)

		Expect(item.RequestID).To(BeEmpty())
	})

	It("binds a queued command when its own park registers later", func() {
		command := longCommand("true")
		rec := event(command)
		prober := &gateTestProber{
			mode: "headless", question: park(rec, "req-earlier", "tu-earlier", "sleep 5"),
		}
		locator := writeGateTranscript(
			sessionID, "", commandLine("tu-1", command), commandLine("tu-2", longCommand("false")),
		)
		store := newStore(tailTierer{marker: "never"})
		item := open(store, prober, locator, rec)
		Expect(item.GateWaiting()).To(BeTrue())
		Expect(item.QuestionID).To(Equal("tu-1"))

		job := &gateBindJob{
			store: store, prober: prober, clock: libtime.NewCurrentDateTime(),
			interval: GateBindDefaultInterval,
		}
		prober.set(park(rec, "req-wrong", "tu-1", longCommand("false")))
		job.cycle(ctx)
		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items[0].RequestID).To(BeEmpty())

		prober.set(park(rec, "req-1", "tu-1", command))
		job.cycle(ctx)
		items, err = store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items[0].RequestID).To(Equal("req-1"))
		Expect(items[0].AnswerDeliverableByBoard(false)).To(BeTrue())
	})

	DescribeTable("rates the full command, not the cut text",
		func(tail string, viaTranscript bool, wantOperator bool) {
			command := longCommand(tail)
			rec := event(command)
			prober := &gateTestProber{mode: "headless"}
			locator := noTranscript
			if viaTranscript {
				locator = writeGateTranscript(sessionID, "", commandLine("tu-1", command))
			} else {
				prober.question = park(rec, "req-1", "tu-1", command)
			}

			item := open(newStore(tailTierer{marker: "OPERATOR-ONLY"}), prober, locator, rec)

			Expect(item.Target == OperatorTarget).To(Equal(wantOperator))
		},
		Entry("harmless tail, proven by the park", "true", false, false),
		Entry("deciding tail, proven by the park", "OPERATOR-ONLY", false, true),
		Entry("harmless tail, proven by the transcript", "true", true, false),
		Entry("deciding tail, proven by the transcript", "OPERATOR-ONLY", true, true),
	)

	It("keeps the operator when no call proves the full command", func() {
		item := open(
			newStore(tailTierer{marker: "never"}),
			&gateTestProber{mode: "headless"}, noTranscript, event(longCommand("true")),
		)
		Expect(item.Target).To(Equal(OperatorTarget))
	})

	It("binds a short command whose assignment only this side masks", func() {
		// The live hook stores `tokens=$(…)` unmasked; ScrubDetail masks it.
		command := `echo "tokens=$(grep -c x f)"`
		rec := event(command)
		prober := &gateTestProber{mode: "headless", question: park(rec, "req-1", "tu-1", command)}

		item := open(newStore(tailTierer{marker: "never"}), prober, noTranscript, rec)

		Expect(item.RequestID).To(Equal("req-1"))
	})
})
