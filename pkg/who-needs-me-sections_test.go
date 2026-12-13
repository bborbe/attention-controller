// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	stdErrors "errors"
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

	writeEvent := func(sessionID, line string) {
		writeFile(filepath.Join(stateDir, sessionID+".events.jsonl"), line+"\n")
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

	BeforeEach(func() {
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
		// GinkgoT().Setenv restores the value after the spec, so a deleted TempDir
		// never leaks into a later spec's OBSIDIAN.
		GinkgoT().Setenv("OBSIDIAN", obsidianDir)
	})

	It("serves every section non-empty on a populated datadir, and empty on an empty one", func() {
		nowUnix := stdtime.Now().Unix()

		// Sessions A (carded, Stop panel), B (uncarded, board-missing) and
		// E (stuck tool). One events file per session.
		writeFile(
			filepath.Join(sessionsDir, "sess-aaaa.json"),
			registryEntry("sess-aaaa", "name-sess-aaaa", "idle"),
		)
		// A: a Stop panel whose transcript carries a closer but no task link.
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-aaaa.jsonl"),
			transcriptWith("working\n👤 You: approve: /vault-cli:session-close"),
		)

		writeEvent("sess-aaaa", fmt.Sprintf(
			`{"type":"open","item_id":"a1","session_id":"sess-aaaa","kind":"question","event":"Stop","detail":"approve: /vault-cli:session-close","pane":"10","ts":%d}`,
			nowUnix-100,
		))
		writeEvent("sess-bbbb", fmt.Sprintf(
			`{"type":"open","item_id":"b1","session_id":"sess-bbbb","kind":"question","detail":"Answer me","pane":"20","ts":%d}`,
			nowUnix-200,
		))
		writeFile(
			filepath.Join(stateDir, "sess-eeee.tool.json"),
			fmt.Sprintf(`{"session_id":"sess-eeee","kind":"tool","detail":"Bash","ts":%d}`,
				nowUnix-3600),
		)

		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{
			storeItem("sess-aaaa", "a1"),
		}, nil)

		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())

		Expect(feed.RenderedPanels).To(HaveLen(1), "A's Stop panel")
		Expect(feed.RenderedPanels[0].SessionID).To(Equal("sess-aaaa"))
		Expect(feed.Stuck).To(HaveLen(1), "E's stale tool marker")
		Expect(feed.Stuck[0].SessionID).To(Equal("sess-eeee"))
		Expect(feed.BoardMissing).To(HaveLen(1), "B is uncarded")
		Expect(feed.BoardMissing[0].SessionID).To(Equal("sess-bbbb"))

		// Shape (SC5): every section is a typed list, and no row carries a
		// pre-rendered table row or a newline.
		expectSectionShape(map[string][]pkg.WhoNeedsMeSectionRow{
			"rendered_panels": feed.RenderedPanels,
			"stuck":           feed.Stuck,
			"board_missing":   feed.BoardMissing,
		})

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
		Expect(empty.Stuck).To(BeEmpty())
		Expect(empty.BoardMissing).To(BeEmpty())
		expectSectionShape(map[string][]pkg.WhoNeedsMeSectionRow{
			"rendered_panels": empty.RenderedPanels,
			"stuck":           empty.Stuck,
			"board_missing":   empty.BoardMissing,
		})
	})

	It("serves board_missing as [] rather than null on the store-down fallback", func() {
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, stdErrors.New("store unreachable"))
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.BoardMissing).NotTo(BeNil(), "the field must be a list, never nil")

		payload, err := json.Marshal(feed)
		Expect(err).To(BeNil())
		Expect(string(payload)).To(ContainSubstring(`"board_missing":[]`),
			"a consumer reads null as absent, not as empty")
	})

	It("suppresses two mutually restating gates regardless of arrival order", func() {
		// Each gate names the other's pane. Pass one must evaluate both against an
		// EMPTY peer set, so both panes land in the set and pass two suppresses
		// both. A single order-dependent pass would add only the first pane and
		// then let the second gate through as a real one.
		nowUnix := stdtime.Now().Unix()
		writeEvent("sess-p10", fmt.Sprintf(
			`{"type":"open","item_id":"p10","session_id":"sess-p10","kind":"question","detail":"the approval in pane 20 is yours","pane":"10","ts":%d}`,
			nowUnix-100,
		))
		writeEvent("sess-p20", fmt.Sprintf(
			`{"type":"open","item_id":"p20","session_id":"sess-p20","kind":"question","detail":"the approval in pane 10 is yours","pane":"20","ts":%d}`,
			nowUnix-200,
		))

		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.BoardMissing).To(BeEmpty(),
			"each gate restates a pane that is itself a gate, so neither is a missing card")
	})

})

// expectSectionShape asserts every section is a non-nil typed list and no row
// carries a pre-rendered table row or a newline.
func expectSectionShape(sections map[string][]pkg.WhoNeedsMeSectionRow) {
	for name, rows := range sections {
		Expect(rows).ToNot(BeNil(), "%s must be a non-nil list", name)
		for _, row := range rows {
			Expect(row.Detail).ToNot(ContainSubstring("\n"), "%s detail", name)
			Expect(row.Detail).ToNot(ContainSubstring(" | "), "%s detail", name)
			Expect(row.Kind).ToNot(BeEmpty(), "%s kind", name)
		}
	}
}
