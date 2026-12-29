// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// A held card whose asking session continued under a new id must not start the
// session-ended wait (or list as gone) while the new id is live; a really
// ended session still does. Both callers of askingSessionGone are pinned here:
// the reconcile job's ended wait and the store's gone-held-card list.

import (
	"context"
	"os"
	"path/filepath"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// goneLiveness answers live only for the ids it is given.
type goneLiveness map[string]bool

func (l goneLiveness) IsLive(_ context.Context, sessionID string) bool { return l[sessionID] }

func (l goneLiveness) Liveness(ctx context.Context, sessionID string) SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

var _ = Describe("a held card whose continued session is live under the new id", func() {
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

	newStore := func(liveness SessionLivenessChecker, reader TranscriptReader) AttentionStore {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		return NewAttentionStore(
			db,
			NewItemIDGenerator(),
			liveness,
			clock,
			libtime.Duration(15*60*1e9),
			WithTranscriptLineReader(reader),
		)
	}
	pushHeld := func(st AttentionStore) Item {
		pushed, err := st.Push(ctx, PushRequest{
			ProducerID:      ProducerID(oldID),
			ProducerKind:    SessionProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     LivenessRef("session:" + oldID),
			DedupKey:        "continuation-gone",
			InterruptClass:  "pick",
			Payload:         "pick — 1. Option A · 2. Option B",
			AnswerMechanism: MessageAnswerMechanism,
			AskTool:         AskUserQuestionTool,
			QuestionID:      "tu-continuation-gone",
		})
		Expect(err).To(BeNil())
		answered, err := st.Answer(
			ctx, pushed.ItemID, "attention-board", "", AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.State).To(Equal(OpenState))
		Expect(answered.AnsweredAt).NotTo(BeNil())
		return *answered
	}

	It("does not start the ended wait while the new id is live", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		writeTranscript(
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
		)
		liveness := goneLiveness{newID: true}
		reader := NewTranscriptReader(root)
		st := newStore(liveness, reader)
		held := pushHeld(st)
		job := &questionReconcileJob{
			store:       st,
			liveness:    liveness,
			transcripts: reader,
			clock:       clock,
		}

		candidate, closed := job.reconcileEndedWait(ctx, held)

		Expect(candidate).To(BeFalse(), "the session is live under the new id — not gone")
		Expect(closed).To(BeFalse())
		got, err := st.Get(ctx, held.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).To(BeNil(), "no ended wait is started")
	})

	It("does not list the held card as gone while the new id is live", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		writeTranscript(
			newID,
			`{"type":"user","timestamp":"2026-01-02T10:01:00Z","message":{"role":"user","content":"continued"}}`+"\n",
		)
		st := newStore(goneLiveness{newID: true}, NewTranscriptReader(root))
		held := pushHeld(st)
		concrete, ok := st.(*attentionStore)
		Expect(ok).To(BeTrue())

		gone := concrete.goneHeldCards(ctx, []storedItem{{item: held}})

		Expect(gone).To(BeEmpty(), "the session is live under the new id — not gone")
	})

	It("does not list the held card as gone when the chain is unclear", func() {
		writeTranscript(oldID, continuedIn("2026-01-02T10:00:00Z"))
		// no transcript for the new id → the chain is unclear
		st := newStore(goneLiveness{}, NewTranscriptReader(root))
		held := pushHeld(st)
		concrete, ok := st.(*attentionStore)
		Expect(ok).To(BeTrue())

		gone := concrete.goneHeldCards(ctx, []storedItem{{item: held}})

		Expect(gone).To(BeEmpty(), "an unclear chain is not provable — not gone")
	})

	It("still starts the ended wait when the session really ended without a continuation", func() {
		writeTranscript(
			oldID,
			`{"type":"user","timestamp":"2026-01-02T09:59:00Z","message":{"role":"user","content":"hello"}}`+"\n",
		)
		liveness := goneLiveness{}
		reader := NewTranscriptReader(root)
		st := newStore(liveness, reader)
		held := pushHeld(st)
		job := &questionReconcileJob{
			store:       st,
			liveness:    liveness,
			transcripts: reader,
			clock:       clock,
		}

		candidate, closed := job.reconcileEndedWait(ctx, held)

		Expect(candidate).To(BeTrue(), "a session that really ended is gone")
		Expect(closed).To(BeFalse(), "the wait starts open; it closes only at the final bound")
		got, err := st.Get(ctx, held.ItemID)
		Expect(err).To(BeNil())
		Expect(got.SessionEndedAt).NotTo(BeNil())
	})

})
