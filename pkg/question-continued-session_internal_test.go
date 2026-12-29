// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// A session continued under a new id keeps the conversation in the new
// session's transcript while the old transcript ends with a `continued-in`
// record. The question-ended check and the transcript answer check must read
// the continuation chain, not only the old transcript.

import (
	"context"
	"os"
	"path/filepath"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// continuedSessionLiveness answers live only for the ids it is given.
type continuedSessionLiveness struct {
	live map[string]bool
}

func (l continuedSessionLiveness) IsLive(_ context.Context, sessionID string) bool {
	return l.live[sessionID]
}

func (l continuedSessionLiveness) Liveness(ctx context.Context, sessionID string) SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

var _ = Describe("a question in a continued session", func() {
	const (
		oldID = "aaaaaaaa-1111-4222-8333-444444444444"
		newID = "bbbbbbbb-1111-4222-8333-444444444444"
	)

	var (
		ctx   context.Context
		clock libtime.CurrentDateTime
		root  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		clock = libtime.NewCurrentDateTime()
		root = GinkgoT().TempDir()
	})

	writeTranscript := func(sessionID, content string) {
		dir := filepath.Join(root, "project")
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, sessionID+".jsonl"), []byte(content), 0o600,
		)).To(Succeed())
	}
	continuedIn := func(at string) string {
		return `{"type":"continued-in","timestamp":"` + at + `","sessionId":"` + oldID +
			`","continuedInSessionId":"` + newID + `"}` + "\n"
	}

	It("is not closed as ended while the continued session is live", func() {
		writeTranscript(
			oldID,
			`{"type":"user","timestamp":"2026-01-02T09:59:00Z","message":{"role":"user","content":"hello"}}`+"\n"+
				continuedIn(
					"2026-01-02T10:00:00Z",
				),
		)
		writeTranscript(
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"still open"}}`+"\n",
		)

		checker := NewQuestionTranscriptChecker(
			NewTranscriptReader(root),
			continuedSessionLiveness{live: map[string]bool{newID: true}},
		)
		item := Item{
			AskTool:     AskUserQuestionTool,
			LivenessRef: LivenessRef("session:" + oldID),
		}

		reason, ended := checker.QuestionEnded(ctx, item)

		Expect(ended).To(BeFalse(),
			"the session continued under the new id, which is live; the question stays open")
		Expect(reason).To(Equal(CloseReason("")))
	})

	It("counts an answer line present in the continued transcript", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		writeTranscript(
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"still open"}}`+"\n",
		)

		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		store := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
			WithTranscriptLineReader(NewTranscriptReader(root)),
		)
		pushed, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID(oldID),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + oldID),
			DedupKey:        "continued-answer-reached",
			InterruptClass:  "pick",
			Payload:         "pick — 1. TEST yes · 2. TEST no",
			AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		answered, err := store.Answer(
			ctx, pushed.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		line, ok := renderedBoardAnswerLine(*answered)
		Expect(ok).To(BeTrue())
		writeTranscript(
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"`+line+`"}}`+"\n",
		)

		concrete, ok := store.(*attentionStore)
		Expect(ok).To(BeTrue())
		reached := concrete.answerReachedTranscript(answered)

		Expect(reached).To(BeTrue(),
			"the answer line sits in the transcript of the session that continued the asker")
	})

	It("still closes a session that really ended without a continuation", func() {
		// A real end without a continuation stays ended: the chain has no
		// continued-in record.
		writeTranscript(
			oldID,
			`{"type":"user","timestamp":"2026-01-02T09:59:00Z","message":{"role":"user","content":"hello"}}`+"\n",
		)

		checker := NewQuestionTranscriptChecker(
			NewTranscriptReader(root),
			continuedSessionLiveness{live: map[string]bool{}},
		)
		item := Item{
			AskTool:     AskUserQuestionTool,
			LivenessRef: LivenessRef("session:" + oldID),
		}

		reason, ended := checker.QuestionEnded(ctx, item)

		Expect(
			ended,
		).To(BeTrue(), "a session that really ended without a continuation is still ended")
		Expect(reason).To(Equal(QuestionSessionEndedCloseReason))
	})

	It("keeps the question open when the continuation chain loops", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		writeTranscript(newID,
			`{"type":"continued-in","timestamp":"2026-01-02T10:01:00Z","sessionId":"`+newID+
				`","continuedInSessionId":"`+oldID+`"}`+"\n")

		checker := NewQuestionTranscriptChecker(
			NewTranscriptReader(root),
			continuedSessionLiveness{live: map[string]bool{}},
		)
		item := Item{
			AskTool:     AskUserQuestionTool,
			LivenessRef: LivenessRef("session:" + oldID),
		}

		reason, ended := checker.QuestionEnded(ctx, item)

		Expect(
			ended,
		).To(BeFalse(), "a loop makes the chain unclear — not provable, the question stays open")
		Expect(reason).To(Equal(CloseReason("")))
	})

	It("keeps the question open when the continued transcript is missing", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))

		checker := NewQuestionTranscriptChecker(
			NewTranscriptReader(root),
			continuedSessionLiveness{live: map[string]bool{}},
		)
		item := Item{
			AskTool:     AskUserQuestionTool,
			LivenessRef: LivenessRef("session:" + oldID),
		}

		reason, ended := checker.QuestionEnded(ctx, item)

		Expect(
			ended,
		).To(BeFalse(), "a missing continued transcript makes the chain unclear — the question stays open")
		Expect(reason).To(Equal(CloseReason("")))
	})

	It("keeps the question open when several successors are named", func() {
		otherID := "cccccccc-1111-4222-8333-444444444444"
		writeTranscript(oldID,
			continuedIn("2026-01-02T10:00:00Z")+
				`{"type":"continued-in","timestamp":"2026-01-02T10:01:00Z","sessionId":"`+oldID+
				`","continuedInSessionId":"`+otherID+`"}`+"\n")
		writeTranscript(
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:02:00Z","message":{"role":"user","content":"one"}}`+"\n",
		)
		writeTranscript(
			otherID,
			`{"type":"user","timestamp":"2026-01-02T10:02:00Z","message":{"role":"user","content":"other"}}`+"\n",
		)

		checker := NewQuestionTranscriptChecker(
			NewTranscriptReader(root),
			continuedSessionLiveness{live: map[string]bool{}},
		)
		item := Item{
			AskTool:     AskUserQuestionTool,
			LivenessRef: LivenessRef("session:" + oldID),
		}

		reason, ended := checker.QuestionEnded(ctx, item)

		Expect(
			ended,
		).To(BeFalse(), "several successors make the chain unclear — the question stays open")
		Expect(reason).To(Equal(CloseReason("")))
	})
})
