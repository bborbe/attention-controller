// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// evidenceVaultFakeLookup records the vault-api page lookups the evidence probe
// makes.
type evidenceVaultFakeLookup struct {
	exists bool
	err    error
	calls  []evidenceVaultLookupCall
}

type evidenceVaultLookupCall struct {
	vault string
	path  string
}

func (f *evidenceVaultFakeLookup) PageExists(
	_ context.Context,
	vault, path string,
) (bool, error) {
	f.calls = append(f.calls, evidenceVaultLookupCall{vault: vault, path: path})
	return f.exists, f.err
}

// A `done` answer is a CLAIM. Measured 2026-11-13: a card was answered
// `done — reviewed and flipped both` and the two PRs it named were still open
// drafts with unchanged heads minutes later. These specs pin the state that
// keeps that from reading as satisfied.
var _ = Describe("Evidence-backed close", func() {
	var ctx context.Context
	var store *attentionStore
	var now libtime.DateTime

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })

		now = libtime.NewCurrentDateTime().Now()
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })

		built, ok := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			clock,
			libtime.Duration(15*60*1e9),
		).(*attentionStore)
		Expect(ok).To(BeTrue(), "the constructor must build the concrete store")
		store = built
	})

	pushQuestion := func() *Item {
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:session-a"),
			DedupKey:        "question-evidence",
			InterruptClass:  "pick",
			Payload:         "Did the flip land?",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "done — reviewed and flipped both", Recommended: true},
				{Label: "not yet"},
			},
		})
		Expect(err).To(BeNil())
		return item
	}

	answerWith := func(itemID ItemID, answer *Answer) *Item {
		answered, err := store.Answer(ctx, itemID, "attention-board", "", "", answer, nil, nil)
		Expect(err).To(BeNil())
		return answered
	}

	It("parks a done-class answer in awaiting_evidence instead of satisfied", func() {
		item := pushQuestion()

		// ⚠️ The answer must NAME an artifact: an empty claim set no longer parks
		// (see "does not park a bare done answer that names no artifact"), so a
		// claim-free `done` here would assert the opposite of the new rule.
		answered := answerWith(item.ItemID, &Answer{
			Kind:  TextAnswerKind,
			Value: "done — reviewed and flipped both https://github.com/bborbe/attention-controller/pull/77",
		})

		Expect(answered.State).To(Equal(AwaitingEvidenceState))
		Expect(answered.AnsweredAt).NotTo(BeNil(), "the answer itself is still recorded")
		Expect(answered.EvidenceDeadline).NotTo(BeNil())
		Expect(
			answered.EvidenceDeadline.Time().Sub(now.Time()),
		).To(Equal(time.Duration(EvidenceDeadline)))
	})

	// The failing shape measured 2026-11-20: a card whose positive option is a
	// bare `done` and whose work names no artifact. It parked, the probe could
	// never observe an empty claim set, and it reopened every 30 minutes — 27
	// times on one card, each reopen clearing the answer that caused it.
	It("does not park a bare done answer that names no artifact", func() {
		item, err := store.Push(ctx, PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("session:session-a"),
			DedupKey:        "question-bare-done",
			InterruptClass:  "pick",
			Payload:         "you run: /mcp → Reconnect (TTS binding, independent of the task)",
			AnswerMechanism: MessageAnswerMechanism,
			Options: AnswerOptions{
				{Label: "done"},
				{Label: "not now"},
			},
		})
		Expect(err).To(BeNil())

		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: OptionAnswerKind, Value: "done"}, nil, nil,
		)
		Expect(err).To(BeNil())

		// Not PARKED. It is HELD (open + answered_at) — a deliverable answer waits
		// for delivery since 2026-12-12 — so `open` is the legal end state and
		// `awaiting_evidence` is not.
		Expect(answered.State).To(Equal(OpenState), "an unverifiable claim is not parked")
		Expect(answered.AnsweredAt).NotTo(BeNil(), "the answer itself is still recorded")
		Expect(answered.EvidenceDeadline).To(BeNil())
		Expect(answered.EvidenceClaims).To(BeEmpty())

		// The loop is what the fix is for: parking is only its first half, so the
		// sweep must not reopen the item either.
		now = now.Add(libtime.Duration(EvidenceDeadline))
		_, err = store.SweepAnswered(ctx, libtime.Duration(15*60*1e9))
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		// The answered sweep closes an answered item once it is older than the
		// store's max age. A HELD card (open + answered_at) is not closed by it —
		// the answer has not been delivered — so `open` is a legal end state here;
		// what must never happen is the reopen that made this card a loop.
		Expect(got.State).NotTo(Equal(AwaitingEvidenceState), "a bare done never parks")
		Expect(string(got.Context)).NotTo(ContainSubstring("reopened"))
	})

	// Negative control: without this, "parked" could be the state every answer
	// reaches and the specs above would pass on a store that parks everything.
	It("still answers an ordinary answer immediately", func() {
		item := pushQuestion()

		answered := answerWith(item.ItemID, &Answer{
			Kind:  OptionAnswerKind,
			Value: "not yet",
		})

		// An ordinary (non-done) answer does not park for evidence. It is HELD
		// (open + answered_at) until an arm observes delivery — `answered` waits for
		// SettleAnswer, for every class since 2026-12-12.
		Expect(answered.State).To(Equal(OpenState))
		Expect(answered.AnsweredAt).NotTo(BeNil())
		Expect(answered.EvidenceDeadline).To(BeNil())
	})

	It("records the pull request a text answer names", func() {
		item := pushQuestion()

		answered := answerWith(item.ItemID, &Answer{
			Kind:  TextAnswerKind,
			Value: "done, see https://github.com/bborbe/attention-controller/pull/77",
		})

		Expect(answered.State).To(Equal(AwaitingEvidenceState))
		Expect(
			answered.EvidenceClaims,
		).To(Equal([]string{"https://github.com/bborbe/attention-controller/pull/77"}))
	})

	It("closes the item once the claimed pull request is merged", func() {
		item := pushQuestion()
		answerWith(item.ItemID, &Answer{
			Kind:  TextAnswerKind,
			Value: "done https://github.com/bborbe/attention-controller/pull/77",
		})

		original := store.evidenceRunner
		DeferCleanup(func() { store.evidenceRunner = original })
		store.evidenceRunner = func(ctx context.Context, name string, args ...string) (string, error) {
			return "MERGED", nil
		}

		_, err := store.SweepAnswered(ctx, libtime.Duration(15*60*1e9))
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AnsweredState))
		Expect(got.EvidenceDeadline).To(BeNil())
	})

	It("reopens the item on the board when the deadline passes unobserved", func() {
		item := pushQuestion()
		// ⚠️ A NON-NIL client, so the nil assertion after the reopen can actually
		// fail. With a nil client stamped the assertion would pass even if the
		// reopen stopped clearing the field.
		answeredWithClient, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{
				Kind:  TextAnswerKind,
				Value: "done https://github.com/bborbe/attention-controller/pull/77",
			}, nil,
			&AnsweredClient{UserAgent: "curl/8", RemoteAddr: "127.0.0.1:4242"},
		)
		Expect(err).To(BeNil())
		Expect(answeredWithClient.AnsweredClient).NotTo(BeNil(), "the client must land first")

		original := store.evidenceRunner
		DeferCleanup(func() { store.evidenceRunner = original })
		store.evidenceRunner = func(ctx context.Context, name string, args ...string) (string, error) {
			return "OPEN", nil
		}

		now = now.Add(libtime.Duration(EvidenceDeadline))
		_, err = store.SweepAnswered(ctx, libtime.Duration(15*60*1e9))
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.AnsweredClient).To(BeNil(), "the reopen clears the client it cannot attribute")
		Expect(got.State).To(Equal(OpenState))
		Expect(got.EvidenceDeadline).To(BeNil())
		Expect(
			got.EvidenceClaims,
		).NotTo(BeEmpty(), "the claim survives so the card can say what it waits for")
		// The card must actually reappear: a leftover answer stamp keeps the ask
		// in the durable answered index, which makes the board suppress the
		// reopened card and the re-raise sweep close it.
		Expect(got.AnsweredAt).To(BeNil(), "a reopened card is not answered")
		Expect(got.AnsweredBy).To(BeEmpty())
		Expect(got.Answer).To(BeNil())
		// ⚠️ The assertion above reads the item bucket, which bypasses every read
		// filter. The reopen only counts if the BOARD shows the card again — the
		// durable answered index is add-only, so a leftover entry makes
		// suppressAnsweredTwins hide it while the item still reads `open`.
		board, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		visible := false
		for _, candidate := range board {
			if candidate.ItemID == item.ItemID {
				visible = true
			}
		}
		Expect(visible).To(BeTrue(), "a reopened card must reappear on the board")
		Expect(string(got.Context)).To(MatchRegexp(`reopened ×\d+, last \d{2}:\d{2}`))
	})

	// The window matters: a sweep that reopened everything parked would pass the
	// spec above and destroy the feature. This is the absence half's positive
	// control.
	It("leaves a parked item alone while its deadline is still in the future", func() {
		item := pushQuestion()
		answerWith(item.ItemID, &Answer{
			Kind:  TextAnswerKind,
			Value: "done https://github.com/bborbe/attention-controller/pull/77",
		})

		original := store.evidenceRunner
		DeferCleanup(func() { store.evidenceRunner = original })
		store.evidenceRunner = func(ctx context.Context, name string, args ...string) (string, error) {
			return "OPEN", nil
		}

		_, err := store.SweepAnswered(ctx, libtime.Duration(15*60*1e9))
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AwaitingEvidenceState))
	})

	It("treats a failed probe as unobserved rather than verified", func() {
		original := store.evidenceRunner
		DeferCleanup(func() { store.evidenceRunner = original })
		store.evidenceRunner = func(ctx context.Context, name string, args ...string) (string, error) {
			return "", errors.New("gh: not logged in")
		}

		Expect(
			EvidenceObserved(
				ctx,
				"https://github.com/bborbe/attention-controller/pull/77",
				store.evidenceRunner,
				EvidenceVault{},
			),
		).To(BeFalse())
	})

	It("never guesses an artifact from an answer that named none", func() {
		Expect(EvidenceClaimsFromText("done — reviewed and flipped both")).To(BeEmpty())
		Expect(EvidenceClaimsFromText("/etc/hosts")).To(Equal([]string{"/etc/hosts"}))
		Expect(IsDoneClassAnswer(&Answer{Kind: OptionAnswerKind, Value: "Done"})).To(BeTrue())
		Expect(IsDoneClassAnswer(&Answer{Kind: OptionAnswerKind, Value: "not yet"})).To(BeFalse())
	})

	// The two blocking review findings, pinned: a closed-unmerged PR is not
	// proof, and a two-artifact answer needs both artifacts.
	It("does not accept a closed-unmerged pull request as proof", func() {
		original := store.evidenceRunner
		DeferCleanup(func() { store.evidenceRunner = original })
		store.evidenceRunner = func(ctx context.Context, name string, args ...string) (string, error) {
			return "CLOSED", nil
		}

		Expect(
			EvidenceObserved(
				ctx,
				"https://github.com/bborbe/attention-controller/pull/77",
				store.evidenceRunner,
				EvidenceVault{},
			),
		).To(BeFalse())
	})

	It("records every artifact a two-pull-request answer names", func() {
		item := pushQuestion()

		answered := answerWith(item.ItemID, &Answer{
			Kind:  TextAnswerKind,
			Value: "done — reviewed and flipped both https://github.com/bborbe/attention-controller/pull/77 https://github.com/bborbe/attention-controller/pull/80",
		})

		Expect(answered.State).To(Equal(AwaitingEvidenceState))
		Expect(answered.EvidenceClaims).To(HaveLen(2))
	})

	It("keeps the item parked while only one of two claimed artifacts is observed", func() {
		item := pushQuestion()
		answerWith(item.ItemID, &Answer{
			Kind:  TextAnswerKind,
			Value: "done https://github.com/bborbe/attention-controller/pull/77 https://github.com/bborbe/attention-controller/pull/80",
		})

		original := store.evidenceRunner
		DeferCleanup(func() { store.evidenceRunner = original })
		store.evidenceRunner = func(ctx context.Context, name string, args ...string) (string, error) {
			for _, arg := range args {
				if arg == "77" {
					return "MERGED", nil
				}
			}
			return "OPEN", nil
		}

		_, err := store.SweepAnswered(ctx, libtime.Duration(15*60*1e9))
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AwaitingEvidenceState), "one merged PR is not the whole claim")
	})

	// The review's path findings, pinned: prose punctuation and a markdown link
	// both have to yield the path itself, or a real artifact never verifies.
	It("extracts a path from prose and from a markdown link", func() {
		Expect(
			EvidenceClaimsFromText("done, see /srv/app/build.log."),
		).To(Equal([]string{"/srv/app/build.log"}))
		Expect(
			EvidenceClaimsFromText("done [build](/srv/app/build.log)"),
		).To(Equal([]string{"/srv/app/build.log"}))
	})

	// The option-label finding, pinned: a closed option set must not acquire
	// false positives from a bare prefix.
	It("parks a whole-word done option but not a label that merely starts with it", func() {
		Expect(
			IsDoneClassAnswer(
				&Answer{Kind: OptionAnswerKind, Value: "done — reviewed and flipped both"},
			),
		).To(BeTrue())
		Expect(IsDoneClassAnswer(&Answer{Kind: OptionAnswerKind, Value: "done"})).To(BeTrue())
		Expect(
			IsDoneClassAnswer(&Answer{Kind: OptionAnswerKind, Value: "done for now"}),
		).To(BeFalse())
		Expect(
			IsDoneClassAnswer(&Answer{Kind: OptionAnswerKind, Value: "deployed to staging"}),
		).To(BeFalse())
		Expect(
			IsDoneClassAnswer(&Answer{Kind: OptionAnswerKind, Value: "fixed pending review"}),
		).To(BeFalse())
		// Free text keeps the prefix rule that the motivating answer needs.
		Expect(
			IsDoneClassAnswer(
				&Answer{Kind: TextAnswerKind, Value: "done — reviewed and flipped both"},
			),
		).To(BeTrue())
	})

	// The free-text finding, pinned: a bare prefix must not make an unfinished
	// answer a claim, while an artifact right after the word still must.
	It("rejects a free-text answer that only starts with a done word", func() {
		Expect(
			IsDoneClassAnswer(&Answer{Kind: TextAnswerKind, Value: "done for now"}),
		).To(BeFalse())
		Expect(
			IsDoneClassAnswer(&Answer{Kind: TextAnswerKind, Value: "fixed pending review"}),
		).To(BeFalse())
		Expect(
			IsDoneClassAnswer(&Answer{Kind: TextAnswerKind, Value: "done? no, still working"}),
		).To(BeFalse())
		Expect(
			IsDoneClassAnswer(
				&Answer{
					Kind:  TextAnswerKind,
					Value: "done https://github.com/bborbe/attention-controller/pull/77",
				},
			),
		).To(BeTrue())
		Expect(
			IsDoneClassAnswer(&Answer{Kind: TextAnswerKind, Value: "done /srv/app/build.log"}),
		).To(BeTrue())
	})

	// The blocking review finding, pinned: a permission gate's ARM re-answer
	// carries `resolved_by` and can carry a done-class answer, and parking it
	// would erase the operator's verdict on the later reopen.
	It("never parks an item that was already answered", func() {
		item := pushQuestion()
		// Simulate the ARM's second write arriving on an answered item by
		// parking through the helper with the answered state as the prior one.
		item.State = AnsweredState
		item.parkForEvidence(AnsweredState, &Answer{
			Kind:  OptionAnswerKind,
			Value: "done — reviewed and flipped both",
		}, nil, now)

		Expect(
			item.State,
		).To(Equal(AnsweredState), "an answered item must not become awaiting_evidence")
		Expect(item.EvidenceDeadline).To(BeNil())
	})

	// The two blocking findings from the tenth round, pinned.
	It("records the claims of every done-class answer, not just the first", func() {
		item := pushQuestion()
		item.parkForEvidence(OpenState, nil, Answers{
			{
				Question: "first",
				Answer: Answer{
					Kind:  TextAnswerKind,
					Value: "done https://github.com/bborbe/attention-controller/pull/77",
				},
			},
			{
				Question: "second",
				Answer: Answer{
					Kind:  TextAnswerKind,
					Value: "done https://github.com/bborbe/attention-controller/pull/80",
				},
			},
		}, now)

		Expect(item.State).To(Equal(AwaitingEvidenceState))
		Expect(item.EvidenceClaims).To(HaveLen(2), "both tabs' artifacts are the claim")
	})

	It("parks nothing when no answer of a multi-question card is done-class", func() {
		item := pushQuestion()
		item.parkForEvidence(OpenState, nil, Answers{
			{Question: "first", Answer: Answer{Kind: OptionAnswerKind, Value: "not yet"}},
		}, now)

		Expect(item.State).NotTo(Equal(AwaitingEvidenceState))
	})

	// The starvation finding, pinned: an item with more claims than the whole
	// budget must still be probed, or it can never be closed or reopened.
	It("probes an item whose claim count exceeds the sweep budget", func() {
		item := pushQuestion()
		answerWith(item.ItemID, &Answer{
			Kind:  TextAnswerKind,
			Value: "done https://github.com/o/r/pull/1 https://github.com/o/r/pull/2 https://github.com/o/r/pull/3",
		})
		parked, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(parked.EvidenceClaims).To(HaveLen(3))

		original := store.evidenceRunner
		DeferCleanup(func() { store.evidenceRunner = original })
		probes := 0
		store.evidenceRunner = func(ctx context.Context, name string, args ...string) (string, error) {
			probes++
			return "MERGED", nil
		}

		_, err = store.SweepAnswered(ctx, libtime.Duration(15*60*1e9))
		Expect(err).To(BeNil())
		Expect(probes).To(BeNumerically(">=", 3), "every claim of the first item is probed")

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AnsweredState))
	})

	It("closes a parked item when vault-api reports its vault-path claim exists", func() {
		vaultDir := GinkgoT().TempDir()
		taskDir := filepath.Join(vaultDir, "notes")
		Expect(os.MkdirAll(taskDir, 0o755)).To(BeNil())
		// No spaces in the path: the free-text claim extractor stops at
		// whitespace, and this spec is about the store passing its vault through,
		// not about claim extraction.
		claim := filepath.Join(taskDir, "Demo-Task.md")
		Expect(os.WriteFile(claim, []byte("---\n---\n"), 0o644)).To(BeNil())

		lookup := &evidenceVaultFakeLookup{exists: true}
		original := store.evidenceVault
		DeferCleanup(func() { store.evidenceVault = original })
		store.evidenceVault = NewEvidenceVault(vaultDir, "private-personal", lookup)

		item := pushQuestion()
		answerWith(item.ItemID, &Answer{
			Kind:  TextAnswerKind,
			Value: "done " + claim,
		})

		_, err := store.SweepAnswered(ctx, libtime.Duration(15*60*1e9))
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(AnsweredState))
		Expect(lookup.calls).To(Equal([]evidenceVaultLookupCall{
			{vault: "private-personal", path: "notes/Demo-Task.md"},
		}))
	})
})

// A vault-path claim must resolve through vault-api, never os.Stat on the
// vault: a live fs_usage trace of the daemon showed 8 lstat64 hits on
// `25 Tasks/...` paths from EvidenceObserved's os.Stat (2026-12-16).
var _ = Describe("Evidence probe vault-path claims", func() {
	var ctx context.Context
	var vaultDir string
	var claim string

	BeforeEach(func() {
		ctx = context.Background()
		vaultDir = GinkgoT().TempDir()
		taskDir := filepath.Join(vaultDir, "25 Tasks")
		Expect(os.MkdirAll(taskDir, 0o755)).To(BeNil())
		claim = filepath.Join(taskDir, "Demo Task.md")
		Expect(os.WriteFile(claim, []byte("---\n---\n"), 0o644)).To(BeNil())
	})

	It("resolves a vault-path claim through vault-api", func() {
		lookup := &evidenceVaultFakeLookup{exists: true}
		vault := NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(EvidenceObserved(ctx, claim, nil, vault)).To(BeTrue())
		Expect(lookup.calls).To(Equal([]evidenceVaultLookupCall{
			{vault: "private-personal", path: "25 Tasks/Demo Task.md"},
		}))
	})

	// The file EXISTS on disk and the lookup answers false: the probe must trust
	// vault-api, not stat the vault file — an os.Stat would answer true here.
	It("does not stat the vault file when vault-api reports the page absent", func() {
		lookup := &evidenceVaultFakeLookup{exists: false}
		vault := NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(EvidenceObserved(ctx, claim, nil, vault)).To(BeFalse())
		Expect(lookup.calls).To(HaveLen(1), "the lookup is what answered, not os.Stat")
	})

	It("treats a failed vault-api lookup as unobserved", func() {
		lookup := &evidenceVaultFakeLookup{err: errors.New("vault-api down")}
		vault := NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(EvidenceObserved(ctx, claim, nil, vault)).To(BeFalse())
	})

	It("never stats a vault path when no vault-api lookup is configured", func() {
		vault := NewEvidenceVault(vaultDir, "private-personal", nil)

		Expect(EvidenceObserved(ctx, claim, nil, vault)).To(BeFalse())
	})

	It("never stats the vault root itself", func() {
		lookup := &evidenceVaultFakeLookup{exists: true}
		vault := NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(EvidenceObserved(ctx, vaultDir, nil, vault)).To(BeFalse())
		Expect(lookup.calls).To(BeEmpty())
	})

	It("still stats an absolute path outside the vault root", func() {
		outside := filepath.Join(GinkgoT().TempDir(), "build.log")
		Expect(os.WriteFile(outside, []byte("ok"), 0o644)).To(BeNil())
		lookup := &evidenceVaultFakeLookup{exists: false}
		vault := NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(EvidenceObserved(ctx, outside, nil, vault)).To(BeTrue())
		Expect(lookup.calls).To(BeEmpty(), "a path outside the vault is not a vault page")
	})
})
