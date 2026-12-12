// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// managerAnswerViewReference is the PRE-CHANGE projection, written out rather
// than called.
//
// ⚠️ It exists because the function it replaces no longer exists: a spec that
// called the old projection would be asserting the new code against itself. This
// is the original fold over the original read — `History`'s whole-page `Items` —
// so the comparison is between two independent implementations of one rule.
func managerAnswerViewReference(items Items) map[string]ManagerParkAnswer {
	want := make(map[string]ManagerParkAnswer, len(items))
	keep := func(key string, answer ManagerParkAnswer) {
		if prev, ok := want[key]; ok && !answer.AnsweredAt.Time().After(prev.AnsweredAt.Time()) {
			return
		}
		want[key] = answer
	}
	for _, item := range items {
		if item.Answer == nil {
			continue
		}
		answer := ManagerParkAnswer{ItemID: item.ItemID, CreatedAt: item.CreatedAt}
		if item.AnsweredAt != nil {
			answer.AnsweredAt = *item.AnsweredAt
		}
		answer.Answer = item.Answer.Value
		if item.ProducerID != "" {
			keep(string(item.ProducerID), answer)
		}
		session := strings.TrimPrefix(string(item.DedupKey), "park:")
		if session != "" && session != string(item.DedupKey) {
			keep(session, answer)
		}
	}
	return want
}

// The park page is ~7 MB of ~10,000 rows on the live board, and the answered view
// keeps four fields of a few hundred sessions. `History` decoded all of it into
// `Items` to build that map; `HistoryJSON` + a narrow row does not.
//
// ⚠️ These specs pin the HALF that is easy to get wrong: the cheap read must
// answer exactly what the expensive one answered. A decode that silently dropped
// a row, reordered the last-write-wins fold, or stopped skipping non-park keys
// would show up here and nowhere else — the view's consumers would just wake the
// wrong sessions.
var _ = Describe("managerAnswerView", func() {
	var (
		ctx   context.Context
		store AttentionStore
	)

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = db.Close() })
		store = NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
	})

	// parkAndAnswer pushes one park row for a session and answers it, which is the
	// only way a row reaches history: an open row is filtered out of the page.
	parkAndAnswer := func(session string) Item {
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      ProducerID("session-" + session),
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:" + session),
			DedupKey:        DedupKey("park:" + session),
			InterruptClass:  "pick",
			Payload:         "Pick one",
			AnswerMechanism: MessageAnswerMechanism,
			Options:         AnswerOptions{{Label: "allow"}},
		})
		Expect(err).NotTo(HaveOccurred())
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "allow"}, nil, nil,
		)
		Expect(err).NotTo(HaveOccurred())
		return *answered
	}

	It("returns the same parked-session set as the unbounded History read", func() {
		parkAndAnswer("aaaaaaaa")
		parkAndAnswer("bbbbbbbb")
		parkAndAnswer("cccccccc")

		items, err := store.History(ctx, 0, 0, HistoryFilter{DedupKeyPrefix: "park:"})
		Expect(err).NotTo(HaveOccurred())
		// ⚠️ The population is asserted, not assumed: an equality over an EMPTY
		// page holds on broken code too, and that is the failure this line rules out.
		Expect(items).To(HaveLen(3))

		body, err := store.HistoryJSON(ctx, 0, 0, HistoryFilter{DedupKeyPrefix: "park:"})
		Expect(err).NotTo(HaveOccurred())

		got, err := managerAnswerView(ctx, body)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.ByProducer).To(HaveLen(6)) // three producers + their three aliases
		Expect(got.ByProducer).To(Equal(managerAnswerViewReference(items)))
	})

	It("keeps the last-write-wins fold when one session parks twice", func() {
		first := parkAndAnswer("eeeeeeee")
		second := parkAndAnswer("eeeeeeee")

		items, err := store.History(ctx, 0, 0, HistoryFilter{DedupKeyPrefix: "park:"})
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(2))

		body, err := store.HistoryJSON(ctx, 0, 0, HistoryFilter{DedupKeyPrefix: "park:"})
		Expect(err).NotTo(HaveOccurred())
		got, err := managerAnswerView(ctx, body)
		Expect(err).NotTo(HaveOccurred())

		Expect(got.ByProducer).To(HaveLen(2)) // the producer id and its 8-char alias
		Expect(got.ByProducer).To(Equal(managerAnswerViewReference(items)))
		// ⚠️ NEWEST row wins, inverted 2026-12-12. The page is newest-first, so a
		// plain assignment kept the OLDEST answer, and the suppression asks "was
		// there an answer after the park began" — an old answer always fails that
		// even when a fresh one sits beside it (found by the bot review on #555).
		Expect(got.ByProducer["eeeeeeee"].ItemID).To(Equal(second.ItemID))
		Expect(got.ByProducer["eeeeeeee"].ItemID).NotTo(Equal(first.ItemID))
	})

	It("keys a non-park answered row by its producer, never by an 8-char alias", func() {
		// ⚠️ Inverted 2026-12-12. This used to assert that a non-`park:` row was
		// SKIPPED, which is the defect: the operator's answer to a session's
		// question card carries a hashed dedup key, so a view that skips it cannot
		// suppress the park re-post and the board shows the answered question
		// beside an open, unanswerable park card.
		parkAndAnswer("dddddddd")
		body, err := store.HistoryJSON(ctx, 0, 0)
		Expect(err).NotTo(HaveOccurred())
		got, err := managerAnswerView(ctx, body)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.ByProducer).To(HaveKey("session-dddddddd"))
		Expect(got.ByProducer).To(HaveKey("dddddddd"))
	})

	It("fails on a body that is not a JSON array", func() {
		_, err := managerAnswerView(ctx, []byte(`{"not":"an array"}`))
		Expect(err).To(HaveOccurred())
	})
})
