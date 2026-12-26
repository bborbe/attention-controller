// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type transcriptTestLiveness struct {
	live bool
}

func (l transcriptTestLiveness) IsLive(_ context.Context, _ string) bool { return l.live }

func (l transcriptTestLiveness) Liveness(ctx context.Context, sessionID string) SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

var _ = Describe("questionTranscriptChecker", func() {
	var ctx context.Context

	const sessionID = "11111111-1111-4111-8111-111111111111"

	BeforeEach(func() {
		ctx = context.Background()
	})

	// install copies a fixture transcript into a temp transcript root under the
	// session id, returning the checker reading that root.
	install := func(fixture string, live bool) QuestionEndedChecker {
		root := GinkgoT().TempDir()
		projectDir := filepath.Join(root, "project")
		Expect(os.MkdirAll(projectDir, 0o750)).To(Succeed())
		data, err := os.ReadFile(filepath.Join("testdata", "question-transcript", fixture))
		Expect(err).To(BeNil())
		Expect(os.WriteFile(
			filepath.Join(projectDir, sessionID+".jsonl"), data, 0o600,
		)).To(Succeed())
		return NewQuestionTranscriptChecker(
			NewTranscriptReader(root),
			transcriptTestLiveness{live: live},
		)
	}

	// fixtureQuestion reads the first AskUserQuestion question text a fixture
	// holds, so the card's payload matches the recorded tool_use.
	fixtureQuestion := func(fixture string) string {
		data, err := os.ReadFile(filepath.Join("testdata", "question-transcript", fixture))
		Expect(err).To(BeNil())
		for _, line := range splitFixtureLines(data) {
			var raw transcriptJSONLine
			Expect(json.Unmarshal(line, &raw)).To(Succeed())
			var blocks []transcriptJSONBlock
			Expect(json.Unmarshal(raw.Message.Content, &blocks)).To(Succeed())
			for _, block := range blocks {
				if block.Type == "tool_use" && block.Name == AskUserQuestionTool {
					return transcriptToolUseQuestions(block.Input)[0]
				}
			}
		}
		Fail("fixture has no AskUserQuestion tool_use: " + fixture)
		return ""
	}

	fixtureToolUseTime := func(fixture string) time.Time {
		data, err := os.ReadFile(filepath.Join("testdata", "question-transcript", fixture))
		Expect(err).To(BeNil())
		for _, line := range splitFixtureLines(data) {
			var raw transcriptJSONLine
			Expect(json.Unmarshal(line, &raw)).To(Succeed())
			if len(raw.Message.Content) == 0 {
				continue
			}
			var blocks []transcriptJSONBlock
			Expect(json.Unmarshal(raw.Message.Content, &blocks)).To(Succeed())
			for _, block := range blocks {
				if block.Type == "tool_use" && block.Name == AskUserQuestionTool {
					ts, err := time.Parse(time.RFC3339Nano, raw.Timestamp)
					Expect(err).To(BeNil())
					return ts
				}
			}
		}
		Fail("fixture has no AskUserQuestion tool_use: " + fixture)
		return time.Time{}
	}

	cardFor := func(fixture, questionID string) Item {
		asked := libtime.DateTime(fixtureToolUseTime(fixture).Add(time.Second))
		return Item{
			ItemID:      "card-1",
			ProducerID:  ProducerID(sessionID),
			LivenessRef: LivenessRef("session:" + sessionID),
			AskTool:     AskUserQuestionTool,
			QuestionID:  questionID,
			Payload:     Payload(fixtureQuestion(fixture)),
			AskedAt:     &asked,
			State:       OpenState,
		}
	}

	It("closes a refused menu with question_refused", func() {
		checker := install("rig-refusal.jsonl", true)
		reason, ended := checker.QuestionEnded(ctx, cardFor("rig-refusal.jsonl", ""))
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionRefusedCloseReason))
	})

	It("closes an Esc-cancelled menu with question_cancelled", func() {
		checker := install("rig-esc.jsonl", true)
		reason, ended := checker.QuestionEnded(ctx, cardFor("rig-esc.jsonl", ""))
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionCancelledCloseReason))
	})

	It("closes a Ctrl+C-cancelled menu with question_cancelled", func() {
		checker := install("rig-ctrlc.jsonl", true)
		reason, ended := checker.QuestionEnded(ctx, cardFor("rig-ctrlc.jsonl", ""))
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionCancelledCloseReason))
	})

	It("leaves an open menu open past the bound (no tool_result exists)", func() {
		checker := install("rig-open.jsonl", true)
		_, ended := checker.QuestionEnded(ctx, cardFor("rig-open.jsonl", ""))
		Expect(ended).To(BeFalse())
	})

	It("closes a normally answered menu with question_closed", func() {
		checker := install("rig-answered.jsonl", true)
		reason, ended := checker.QuestionEnded(ctx, cardFor("rig-answered.jsonl", ""))
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionClosedCloseReason))
	})

	It("matches by the card's own tool_use_id when it carries one", func() {
		checker := install("rig-esc.jsonl", true)
		item := cardFor("rig-esc.jsonl", "toolu_rig_esc_01")
		item.Payload = ""
		reason, ended := checker.QuestionEnded(ctx, item)
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionCancelledCloseReason))
	})

	It("closes the four real refused/cancelled losses with their reasons", func() {
		for _, tc := range []struct {
			fixture string
			reason  CloseReason
		}{
			{"loss-refusal-1.jsonl", QuestionRefusedCloseReason},
			{"loss-refusal-2.jsonl", QuestionRefusedCloseReason},
			{"loss-esc-1.jsonl", QuestionCancelledCloseReason},
			{"loss-esc-2.jsonl", QuestionCancelledCloseReason},
		} {
			checker := install(tc.fixture, true)
			reason, ended := checker.QuestionEnded(ctx, cardFor(tc.fixture, ""))
			Expect(ended).To(BeTrue(), tc.fixture)
			Expect(reason).To(Equal(tc.reason), tc.fixture)
		}
	})

	It("closes the real timed-out gate with question_timed_out", func() {
		checker := install("loss-timeout-1.jsonl", true)
		reason, ended := checker.QuestionEnded(ctx, cardFor("loss-timeout-1.jsonl", ""))
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionTimedOutCloseReason))
	})

	It("names a supervisor-delivered answer as answered elsewhere", func() {
		checker := installSynthetic(
			sessionID,
			`{"type":"assistant","timestamp":"2026-12-23T12:00:00.000Z","message":{"content":[{"type":"tool_use","id":"tu-sup","name":"AskUserQuestion","input":{"questions":[{"question":"Which one?"}]}}]}}`+"\n"+
				`{"type":"user","timestamp":"2026-12-23T12:00:01.000Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu-sup","is_error":true,"content":"Operator answer, via supervisor: option 1"}]}}`+"\n",
			true,
		)
		reason, ended := checker.QuestionEnded(
			ctx,
			syntheticCard("tu-sup", "Which one?", "2026-12-23T12:00:00Z"),
		)
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionAnsweredElsewhereCloseReason))
	})

	It("uses the neutral reason for an unknown tool_result text", func() {
		checker := installSynthetic(
			sessionID,
			`{"type":"assistant","timestamp":"2026-12-23T12:00:00.000Z","message":{"content":[{"type":"tool_use","id":"tu-u","name":"AskUserQuestion","input":{"questions":[{"question":"Which one?"}]}}]}}`+"\n"+
				`{"type":"user","timestamp":"2026-12-23T12:00:01.000Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu-u","is_error":true,"content":"some new wording"}]}}`+"\n",
			true,
		)
		reason, ended := checker.QuestionEnded(
			ctx,
			syntheticCard("tu-u", "Which one?", "2026-12-23T12:00:00Z"),
		)
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionEndedCloseReason))
	})

	It("closes a card whose session is positively gone, with no tool_result", func() {
		checker := install("rig-open.jsonl", false)
		reason, ended := checker.QuestionEnded(ctx, cardFor("rig-open.jsonl", ""))
		Expect(ended).To(BeTrue())
		Expect(reason).To(Equal(QuestionSessionEndedCloseReason))
	})

	It("keeps the card open when the transcript is missing and the session is live", func() {
		checker := NewQuestionTranscriptChecker(
			NewTranscriptReader(GinkgoT().TempDir()),
			transcriptTestLiveness{live: true},
		)
		_, ended := checker.QuestionEnded(ctx, cardFor("rig-open.jsonl", ""))
		Expect(ended).To(BeFalse())
	})

	It("keeps the card open when the transcript is unreadable", func() {
		root := GinkgoT().TempDir()
		projectDir := filepath.Join(root, "project")
		Expect(os.MkdirAll(projectDir, 0o750)).To(Succeed())
		path := filepath.Join(projectDir, sessionID+".jsonl")
		Expect(os.WriteFile(path, []byte(`{"broken`), 0o000)).To(Succeed())
		checker := NewQuestionTranscriptChecker(
			NewTranscriptReader(root),
			transcriptTestLiveness{live: true},
		)
		_, ended := checker.QuestionEnded(ctx, cardFor("rig-open.jsonl", ""))
		Expect(ended).To(BeFalse())
	})

	It("does not close a live ask when an earlier identical ask has a result", func() {
		checker := installSynthetic(
			sessionID,
			`{"type":"assistant","timestamp":"2026-12-23T12:00:00.000Z","message":{"content":[{"type":"tool_use","id":"tu-old","name":"AskUserQuestion","input":{"questions":[{"question":"Which one?"}]}}]}}`+"\n"+
				`{"type":"user","timestamp":"2026-12-23T12:00:01.000Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu-old","is_error":true,"content":"The user doesn't want to proceed with this tool use."}]}}`+"\n"+
				`{"type":"assistant","timestamp":"2026-12-23T12:05:00.000Z","message":{"content":[{"type":"tool_use","id":"tu-new","name":"AskUserQuestion","input":{"questions":[{"question":"Which one?"}]}}]}}`+"\n",
			true,
		)
		_, ended := checker.QuestionEnded(
			ctx,
			syntheticCard("", "Which one?", "2026-12-23T12:05:00Z"),
		)
		Expect(ended).To(BeFalse())
	})

	It("does not close a text-identified card on an older identical ask's result", func() {
		checker := installSynthetic(
			sessionID,
			`{"type":"assistant","timestamp":"2026-12-23T12:00:00.000Z","message":{"content":[{"type":"tool_use","id":"tu-old","name":"AskUserQuestion","input":{"questions":[{"question":"Which one?"}]}}]}}`+"\n"+
				`{"type":"user","timestamp":"2026-12-23T12:00:01.000Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu-old","is_error":true,"content":"The user doesn't want to proceed with this tool use."}]}}`+"\n",
			true,
		)
		_, ended := checker.QuestionEnded(
			ctx,
			syntheticCard("", "Which one?", "2026-12-23T12:05:00Z"),
		)
		Expect(ended).To(BeFalse())
	})

	It("is race-free when the transcript grows while readers check it", func() {
		root := GinkgoT().TempDir()
		projectDir := filepath.Join(root, "project")
		Expect(os.MkdirAll(projectDir, 0o750)).To(Succeed())
		path := filepath.Join(projectDir, sessionID+".jsonl")
		base := `{"type":"assistant","timestamp":"2026-11-03T14:40:00.000Z","message":{"content":[{"type":"tool_use","id":"tu-race-open","name":"AskUserQuestion","input":{"questions":[{"question":"Race question?"}]}}]}}` + "\n"
		Expect(os.WriteFile(path, []byte(base), 0o600)).To(Succeed())
		checker := NewQuestionTranscriptChecker(
			NewTranscriptReader(root),
			transcriptTestLiveness{live: true},
		)
		asked := libtime.DateTime(time.Date(2026, 11, 3, 14, 40, 0, 0, time.UTC))
		item := Item{
			ItemID:      "card-race",
			ProducerID:  ProducerID(sessionID),
			LivenessRef: LivenessRef("session:" + sessionID),
			AskTool:     AskUserQuestionTool,
			Payload:     "Race question?",
			AskedAt:     &asked,
			State:       OpenState,
		}
		var wg sync.WaitGroup
		stop := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(stop)
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return
			}
			defer func() { _ = file.Close() }()
			for i := 0; i < 200; i++ {
				_, _ = fmt.Fprintf(
					file,
					`{"type":"assistant","timestamp":"2026-11-03T14:40:00.000Z","message":{"content":[{"type":"tool_use","id":"tu-race-%d","name":"AskUserQuestion","input":{"questions":[{"question":"Race question?"}]}}]}}`+"\n",
					i,
				)
				_, _ = fmt.Fprintf(
					file,
					`{"type":"user","timestamp":"2026-11-03T14:40:00.500Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu-race-%d","is_error":true,"content":"some wording"}]}}`+"\n",
					i,
				)
			}
		}()
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						_, _ = checker.QuestionEnded(context.Background(), item)
					}
				}
			}()
		}
		wg.Wait()
	})
})

func splitFixtureLines(data []byte) [][]byte {
	lines := [][]byte{}
	start := 0
	for i, b := range data {
		if b == '\n' {
			if i > start {
				lines = append(lines, data[start:i])
			}
			start = i + 1
		}
	}
	return lines
}

func installSynthetic(sessionID, body string, live bool) QuestionEndedChecker {
	root := GinkgoT().TempDir()
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0o750); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, sessionID+".jsonl"), []byte(body), 0o600); err != nil {
		panic(err)
	}
	return NewQuestionTranscriptChecker(
		NewTranscriptReader(root),
		transcriptTestLiveness{live: live},
	)
}

func syntheticCard(questionID, payload, asked string) Item {
	ts, err := time.Parse(time.RFC3339, asked)
	if err != nil {
		panic(err)
	}
	askedAt := libtime.DateTime(ts)
	return Item{
		ItemID:      "card-syn",
		ProducerID:  ProducerID("11111111-1111-4111-8111-111111111111"),
		LivenessRef: LivenessRef("session:11111111-1111-4111-8111-111111111111"),
		AskTool:     AskUserQuestionTool,
		QuestionID:  questionID,
		Payload:     Payload(payload),
		AskedAt:     &askedAt,
		State:       OpenState,
	}
}
