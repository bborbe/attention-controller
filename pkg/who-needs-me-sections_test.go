// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// The section contract: the six sections the Python `who-needs-me.py` renders are
// served as typed, non-empty data on a populated fixture and empty on an empty
// one. These are the fields the parity fixtures (SC8) pin; the test proves the
// Go reader's answer CHANGES with the datadir rather than echoing one golden.
var _ = Describe("WhoNeedsMeReader sections", func() {
	var ctx context.Context
	var stateDir, sessionsDir, transcriptsRoot, obsidianDir string
	var now libtime.CurrentDateTimeGetter

	writeFile := func(path, content string) {
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	}

	// storeItem cards one session: its LivenessRef names the session, so the
	// store's carded set includes it. itemID is the event log's join id (the
	// store's DedupKey), so mergeNeeds dedups it against the event record of the
	// same id — the real system's `DedupKey == event item_id`.
	storeItem := func(sessionID, itemID string) pkg.Item {
		return pkg.Item{
			ItemID:          pkg.ItemID("store-" + itemID),
			ProducerID:      pkg.ProducerID("session:" + sessionID),
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			DedupKey:        pkg.DedupKey(itemID),
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Payload:         "Which option?",
			State:           pkg.OpenState,
			CreatedAt:       libtime.DateTime(stdtime.Now().Add(-2 * stdtime.Minute)),
		}
	}

	registryEntry := func(sessionID, name, status string) string {
		payload, err := json.Marshal(map[string]string{
			"sessionId": sessionID,
			"name":      name,
			"status":    status,
		})
		Expect(err).To(BeNil())
		return string(payload)
	}

	transcriptWith := func(text string) string {
		payload, err := json.Marshal(map[string]any{
			"type": "assistant",
			"message": map[string]any{
				"content": []map[string]string{{"type": "text", "text": text}},
			},
		})
		Expect(err).To(BeNil())
		return string(payload) + "\n"
	}

	beforeEach := func() {
		ctx = context.Background()
		now = libtime.NewCurrentDateTime()
		root := GinkgoT().TempDir()
		stateDir = filepath.Join(root, "state")
		sessionsDir = filepath.Join(root, "sessions")
		transcriptsRoot = filepath.Join(root, "projects")
		obsidianDir = filepath.Join(root, "obsidian")
		Expect(os.MkdirAll(stateDir, 0o755)).To(Succeed())
		Expect(os.MkdirAll(sessionsDir, 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(transcriptsRoot, "proj"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(obsidianDir, "Vault"), 0o755)).To(Succeed())
		Expect(os.Setenv("OBSIDIAN", obsidianDir)).To(Succeed())
	}

	newReader := func(store pkg.AttentionStore) pkg.WhoNeedsMeReader {
		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		panes := &mocks.PaneLister{}
		panes.ListReturns(map[int]pkg.Pane{}, nil)
		return pkg.NewWhoNeedsMeReader(
			store, provenance, panes, pkg.NewTranscriptReader(transcriptsRoot),
			sessionsDir, stateDir, now,
		)
	}

	It("serves every section non-empty on a populated datadir, and empty on an empty one", func() {
		beforeEach()
		nowUnix := stdtime.Now().Unix()

		// Sessions A (carded, Stop panel), B (uncarded, board-missing), C (idle),
		// D (reapable), E (stuck tool).
		for _, id := range []string{"sess-aaaa", "sess-cccc", "sess-dddd"} {
			writeFile(
				filepath.Join(sessionsDir, id+".json"),
				registryEntry(id, "name-"+id, "idle"),
			)
		}
		// A: a Stop panel whose transcript carries a closer but no task link.
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-aaaa.jsonl"),
			transcriptWith("working\n👤 You: approve: /vault-cli:session-close"),
		)
		// D: a close gate whose transcript links a COMPLETED task.
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-dddd.jsonl"),
			transcriptWith("done\n👤 You: approve: /vault-cli:session-close\n"+
				"📌 Task: [T](obsidian://open?vault=Vault&file=25%20Tasks%2FT)"),
		)
		writeFile(
			filepath.Join(obsidianDir, "Vault", "25 Tasks", "T.md"),
			"---\nstatus: completed\n---\n\n# Task\n",
		)

		events := fmt.Sprintf(
			`{"type":"open","item_id":"a1","session_id":"sess-aaaa","kind":"question","event":"Stop","detail":"approve: /vault-cli:session-close","pane":"10","ts":%d}
{"type":"open","item_id":"b1","session_id":"sess-bbbb","kind":"question","detail":"Answer me","pane":"20","ts":%d}
{"type":"open","item_id":"c1","session_id":"sess-cccc","kind":"idle","detail":"idle","ts":%d}
{"type":"open","item_id":"d1","session_id":"sess-dddd","kind":"question","detail":"approve: /vault-cli:session-close","pane":"40","ts":%d}
`,
			nowUnix-100,
			nowUnix-200,
			nowUnix-300,
			nowUnix-400,
		)
		writeFile(filepath.Join(stateDir, "sess-aaaa.events.jsonl"), events)
		writeFile(
			filepath.Join(stateDir, "sess-eeee.tool.json"),
			fmt.Sprintf(`{"session_id":"sess-eeee","kind":"tool","detail":"Bash","ts":%d}`,
				nowUnix-3600),
		)

		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{
			storeItem("sess-aaaa", "a1"),
			storeItem("sess-cccc", "c1"),
			storeItem("sess-dddd", "d1"),
		}, nil)

		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())

		Expect(feed.RenderedPanels).To(HaveLen(1), "A's Stop panel")
		Expect(feed.RenderedPanels[0].SessionID).To(Equal("sess-aaaa"))
		Expect(feed.IdleTurnEnded).To(HaveLen(1), "C's idle record")
		Expect(feed.IdleTurnEnded[0].SessionID).To(Equal("sess-cccc"))
		Expect(feed.Reapable).To(HaveLen(1), "D's close gate on a completed task")
		Expect(feed.Reapable[0].SessionID).To(Equal("sess-dddd"))
		Expect(feed.Stuck).To(HaveLen(1), "E's stale tool marker")
		Expect(feed.Stuck[0].SessionID).To(Equal("sess-eeee"))
		Expect(feed.BoardMissing).To(HaveLen(1), "B is uncarded")
		Expect(feed.BoardMissing[0].SessionID).To(Equal("sess-bbbb"))
		Expect(feed.LastClosers).ToNot(BeEmpty())

		// Shape (SC5): every section is a typed list, and no row carries a
		// pre-rendered table row or a newline.
		for _, rows := range [][]pkg.WhoNeedsMeSectionRow{
			feed.RenderedPanels, feed.Stuck, feed.Reapable,
			feed.IdleTurnEnded, feed.LastClosers, feed.BoardMissing,
		} {
			Expect(rows).ToNot(BeNil())
			for _, row := range rows {
				Expect(row.Detail).ToNot(ContainSubstring("\n"))
				Expect(row.Detail).ToNot(ContainSubstring(" | "))
				Expect(row.Kind).ToNot(BeEmpty())
			}
		}

		// last_closers carries the class vocabulary.
		for _, row := range feed.LastClosers {
			Expect(row.Class).To(BeElementOf("ask", "routine", "parked-wait", "none"))
		}

		// Empty datadir: every section empty, and the answer CHANGES with the
		// datadir (SC8's discrimination requirement).
		Expect(os.RemoveAll(stateDir)).To(Succeed())
		Expect(os.MkdirAll(stateDir, 0o755)).To(Succeed())
		Expect(os.RemoveAll(transcriptsRoot)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(transcriptsRoot, "proj"), 0o755)).To(Succeed())
		emptyStore := &mocks.AttentionStore{}
		emptyStore.ReadReturns(pkg.Items{}, nil)
		empty, err := newReader(emptyStore).Read(ctx)
		Expect(err).To(BeNil())
		Expect(empty.RenderedPanels).To(BeEmpty())
		Expect(empty.IdleTurnEnded).To(BeEmpty())
		Expect(empty.Reapable).To(BeEmpty())
		Expect(empty.Stuck).To(BeEmpty())
		Expect(empty.BoardMissing).To(BeEmpty())
	})

	It("classifies a fresh transcript active and an absent one quiet (SC2, SC3)", func() {
		beforeEach()
		writeFile(
			filepath.Join(sessionsDir, "sess-fresh.json"),
			registryEntry("sess-fresh", "fresh", "idle"),
		)
		writeFile(
			filepath.Join(sessionsDir, "sess-absent.json"),
			registryEntry("sess-absent", "absent", "idle"),
		)
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-fresh.jsonl"),
			transcriptWith("👤 You: nothing — continuing"),
		)

		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.Sessions).To(HaveLen(2))

		byID := map[string]pkg.WhoNeedsMeSession{}
		for _, session := range feed.Sessions {
			byID[session.SessionID] = session
		}
		Expect(byID["sess-fresh"].Classification).To(Equal("active"))
		Expect(byID["sess-fresh"].AgeState).To(Equal("active"))
		Expect(byID["sess-absent"].Classification).To(Equal("quiet"))
		Expect(byID["sess-absent"].AgeState).To(Equal("quiet"))
		// The constant "ok" is gone — the field carries the real verdict.
		Expect(byID["sess-fresh"].AgeState).ToNot(Equal("ok"))
	})

	It("folds a store-only gate into the sections (fidelity gap #1)", func() {
		beforeEach()
		// The session has a transcript with a close gate on a completed task, but
		// NO event-log record — the gate lives only in the store.
		writeFile(
			filepath.Join(sessionsDir, "sess-storeonly.json"),
			registryEntry("sess-storeonly", "storeonly", "idle"),
		)
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-storeonly.jsonl"),
			transcriptWith("done\n👤 You: approve: /vault-cli:session-close\n"+
				"📌 Task: [T](obsidian://open?vault=Vault&file=25%20Tasks%2FT)"),
		)
		writeFile(
			filepath.Join(obsidianDir, "Vault", "25 Tasks", "T.md"),
			"---\nstatus: completed\n---\n\n# Task\n",
		)

		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{storeItem("sess-storeonly", "storeonly-dedup")}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())

		// Without the store-merge this gate is absent from every section, because
		// the event log carries no record for it.
		Expect(feed.Reapable).To(HaveLen(1), "store-only close gate must reach reapable")
		Expect(feed.Reapable[0].SessionID).To(Equal("sess-storeonly"))
		Expect(feed.BoardMissing).To(BeEmpty(), "the gate is carded")
	})
})
