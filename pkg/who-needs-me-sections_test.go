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
	var paneMap map[int]pkg.Pane
	var provenanceMap pkg.Provenances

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
		provenance.ResolveReturns(provenanceMap)
		panes := &mocks.PaneLister{}
		panes.ListReturns(paneMap, nil)
		return pkg.NewWhoNeedsMeReader(
			store, provenance, panes, pkg.NewTranscriptReader(transcriptsRoot),
			sessionsDir, stateDir,
			pkg.FixtureVaultClient(filepath.Join(obsidianDir, "Vault")), "Vault", now,
		)
	}

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.NewCurrentDateTime()
		// A readable pane listing with no panes: the liveness filter drops every
		// non-store-vouched row unless the spec populates the live panes it needs.
		paneMap = map[int]pkg.Pane{}
		provenanceMap = pkg.Provenances{}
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

		// Sessions A (carded, Stop panel), B (uncarded, board-missing), C (idle),
		// D (reapable), E (stuck tool). One events file per session. B, C and D
		// are in the registry so the liveness filter keeps them (an unregistered
		// session with no fresh transcript is quiet); A, B, C, D and E record
		// panes that are in the live pane map.
		paneMap = map[int]pkg.Pane{
			10: {PaneID: 10}, 20: {PaneID: 20}, 40: {PaneID: 40},
			50: {PaneID: 50}, 60: {PaneID: 60},
		}
		for _, id := range []string{"sess-aaaa", "sess-bbbb", "sess-cccc", "sess-dddd"} {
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

		writeEvent("sess-aaaa", fmt.Sprintf(
			`{"type":"open","item_id":"a1","session_id":"sess-aaaa","kind":"question","event":"Stop","detail":"approve: /vault-cli:session-close","pane":"10","ts":%d}`,
			nowUnix-100,
		))
		writeEvent("sess-bbbb", fmt.Sprintf(
			`{"type":"open","item_id":"b1","session_id":"sess-bbbb","kind":"question","detail":"Answer me","pane":"20","ts":%d}`,
			nowUnix-200,
		))
		writeEvent("sess-cccc", fmt.Sprintf(
			`{"type":"open","item_id":"c1","session_id":"sess-cccc","kind":"idle","detail":"idle","pane":"60","ts":%d}`,
			nowUnix-300,
		))
		writeEvent("sess-dddd", fmt.Sprintf(
			`{"type":"open","item_id":"d1","session_id":"sess-dddd","kind":"question","detail":"approve: /vault-cli:session-close","pane":"40","ts":%d}`,
			nowUnix-400,
		))
		writeFile(
			filepath.Join(stateDir, "sess-eeee.tool.json"),
			fmt.Sprintf(
				`{"session_id":"sess-eeee","kind":"tool","detail":"Bash","pane":"50","ts":%d}`,
				nowUnix-3600,
			),
		)

		// The store carries only permission/question items (`idle` is never
		// stored — the script's needs_source takes idle from the event log), so C
		// is event-log-only.
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{
			storeItem("sess-aaaa", "a1"),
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

		// last_closers: one row per session. A and D carry an approve closer
		// (ask); C (idle) reads none. B (the uncarded question) is board_missing
		// and never gets a last-closers row — the script builds last-closers from
		// `needs`, which with a healthy store holds only the store-backed rows.
		Expect(feed.LastClosers).To(HaveLen(3))
		classes := map[string]string{}
		for _, row := range feed.LastClosers {
			classes[row.SessionID] = row.Class
		}
		Expect(classes).To(HaveKeyWithValue("sess-aaaa", "ask"))
		Expect(classes).To(HaveKeyWithValue("sess-dddd", "ask"))
		Expect(classes).To(HaveKeyWithValue("sess-cccc", "none"))
		Expect(classes).NotTo(HaveKey("sess-bbbb"))

		// Shape (SC5): every section is a typed list, and no row carries a
		// pre-rendered table row or a newline.
		expectSectionShape(map[string][]pkg.WhoNeedsMeSectionRow{
			"rendered_panels": feed.RenderedPanels,
			"stuck":           feed.Stuck,
			"reapable":        feed.Reapable,
			"idle_turn_ended": feed.IdleTurnEnded,
			"last_closers":    feed.LastClosers,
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
		Expect(empty.IdleTurnEnded).To(BeEmpty())
		Expect(empty.Reapable).To(BeEmpty())
		Expect(empty.Stuck).To(BeEmpty())
		Expect(empty.LastClosers).To(BeEmpty())
		Expect(empty.BoardMissing).To(BeEmpty())
		expectSectionShape(map[string][]pkg.WhoNeedsMeSectionRow{
			"rendered_panels": empty.RenderedPanels,
			"stuck":           empty.Stuck,
			"reapable":        empty.Reapable,
			"idle_turn_ended": empty.IdleTurnEnded,
			"last_closers":    empty.LastClosers,
			"board_missing":   empty.BoardMissing,
		})
	})

	It("classifies fresh active, absent quiet, and stale quiet (SC2, SC3)", func() {
		writeFile(
			filepath.Join(sessionsDir, "sess-fresh.json"),
			registryEntry("sess-fresh", "fresh", "idle"),
		)
		writeFile(
			filepath.Join(sessionsDir, "sess-absent.json"),
			registryEntry("sess-absent", "absent", "idle"),
		)
		writeFile(
			filepath.Join(sessionsDir, "sess-stale.json"),
			registryEntry("sess-stale", "stale", "idle"),
		)
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-fresh.jsonl"),
			transcriptWith("👤 You: nothing — continuing"),
		)
		stalePath := filepath.Join(transcriptsRoot, "proj", "sess-stale.jsonl")
		writeFile(stalePath, transcriptWith("👤 You: nothing — continuing"))
		// Push the stale transcript's mtime past STALL_TRANSCRIPT_SECONDS (1800 s).
		staleAt := stdtime.Now().Add(-31 * stdtime.Minute)
		Expect(os.Chtimes(stalePath, staleAt, staleAt)).To(Succeed())

		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.Sessions).To(HaveLen(3))

		byID := map[string]pkg.WhoNeedsMeSession{}
		for _, session := range feed.Sessions {
			byID[session.SessionID] = session
		}
		Expect(byID["sess-fresh"].Classification).To(Equal("active"))
		Expect(byID["sess-fresh"].AgeState).To(Equal("active"))
		Expect(byID["sess-fresh"].AgeSeconds).To(BeNumerically("<", 1800))
		Expect(byID["sess-absent"].Classification).To(Equal("quiet"))
		Expect(byID["sess-stale"].Classification).To(Equal("quiet"))
		Expect(byID["sess-stale"].AgeSeconds).To(BeNumerically(">=", 1800))
	})

	It("folds a store-only gate into the sections (fidelity gap #1)", func() {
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
		Expect(store.ReadCallCount()).To(BeNumerically(">", 0))

		// Without the store-merge this gate is absent from every section, because
		// the event log carries no record for it.
		Expect(feed.Reapable).To(HaveLen(1), "store-only close gate must reach reapable")
		Expect(feed.Reapable[0].SessionID).To(Equal("sess-storeonly"))
		Expect(feed.BoardMissing).To(BeEmpty(), "the gate is carded")

		// Negative control: the SAME transcript with an EMPTY store yields no
		// reapable row, so the row is proven to come from the store merge.
		emptyStore := &mocks.AttentionStore{}
		emptyStore.ReadReturns(pkg.Items{}, nil)
		emptyFeed, err := newReader(emptyStore).Read(ctx)
		Expect(err).To(BeNil())
		Expect(emptyFeed.Reapable).To(BeEmpty())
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
		// Gate A is a live idle-promoted open gate on pane 10; panel B on pane 20
		// names pane 10. open_panes is built without peer-dedup, so pane 10 lands
		// in the set and panel B is suppressed as restating it.
		nowUnix := stdtime.Now().Unix()
		paneMap = map[int]pkg.Pane{10: {PaneID: 10}, 20: {PaneID: 20}}
		for _, id := range []string{"sess-p10", "sess-p20"} {
			writeFile(
				filepath.Join(sessionsDir, id+".json"),
				registryEntry(id, "name-"+id, "idle"),
			)
		}
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-p10.jsonl"),
			transcriptWith("working\n👤 You: the approval in pane 20 is yours"),
		)
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-p20.jsonl"),
			transcriptWith("working\n👤 You: the approval in pane 10 is yours"),
		)
		writeEvent("sess-p10", fmt.Sprintf(
			`{"type":"open","item_id":"p10","session_id":"sess-p10","kind":"idle","detail":"idle","pane":"10","ts":%d}`,
			nowUnix-100,
		))
		writeEvent("sess-p20", fmt.Sprintf(
			`{"type":"open","item_id":"p20","session_id":"sess-p20","kind":"idle","event":"Stop","detail":"idle","pane":"20","ts":%d}`,
			nowUnix-200,
		))

		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.LastClosers).To(HaveLen(2), "control: both records are live")
		Expect(feed.RenderedPanels).To(BeEmpty(),
			"the panel restates pane 10, which is itself an open gate, so it is suppressed")
	})

	It("reads the posted-card exemption from the reader's own state dir", func() {
		// An idle record whose closer is the one this session already posted is not
		// a new gate — the hook's echoes_posted_card exemption. It only fires when
		// `<sid>.posted.json` is read from the directory the writer uses, which is
		// the reader's configured state dir.
		nowUnix := stdtime.Now().Unix()
		closer := "approve: /vault-cli:session-close"
		paneMap = map[int]pkg.Pane{60: {PaneID: 60}}
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-posted.jsonl"),
			transcriptWith("working\n👤 You: "+closer),
		)
		writeEvent("sess-posted", fmt.Sprintf(
			`{"type":"open","item_id":"id1","session_id":"sess-posted","kind":"idle","detail":"idle","pane":"60","ts":%d}`,
			nowUnix-100,
		))

		// Control: with no posted record the idle record IS reclassified to a
		// question and reaches board_missing, so the empty result below is not an
		// artifact of the row never qualifying.
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		before, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(
			before.BoardMissing,
		).To(HaveLen(1), "control: the echo is a gate while no card is posted")

		writeFile(
			filepath.Join(stateDir, "sess-posted.posted.json"),
			fmt.Sprintf(`{"ts":%d,"closer":%q}`, nowUnix, closer),
		)
		after, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(after.BoardMissing).To(BeEmpty(),
			"the closer echoes the posted card, so it is not a new gate")
	})

	It("applies the script's liveness filter to every section (SC1, SC3)", func() {
		nowUnix := stdtime.Now().Unix()
		paneMap = map[int]pkg.Pane{10: {PaneID: 10, Title: "name-sess-live"}}

		// A live registered session whose name matches the live pane 10.
		writeFile(
			filepath.Join(sessionsDir, "sess-live.json"),
			registryEntry("sess-live", "name-sess-live", "idle"),
		)
		// Dead-pane rows: registered (so NOT quiet) but their recorded pane is
		// absent from the live pane map. Each would otherwise land in one section.
		// sess-deadreap is NOT registered: it has a fresh transcript (so not
		// quiet) and its dead pane drops it; keeping it out of the registry also
		// keeps the pane-free last-closers population from adding a row for it.
		for _, id := range []string{"sess-deadpane", "sess-deadidle"} {
			writeFile(
				filepath.Join(sessionsDir, id+".json"),
				registryEntry(id, "name-"+id, "idle"),
			)
		}
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-deadreap.jsonl"),
			transcriptWith("done\n👤 You: approve: /vault-cli:session-close\n"+
				"📌 Task: [T](obsidian://open?vault=Vault&file=25%20Tasks%2FT)"),
		)
		writeFile(
			filepath.Join(obsidianDir, "Vault", "25 Tasks", "T.md"),
			"---\nstatus: completed\n---\n\n# Task\n",
		)

		// Live row: pane 10 is in the live pane map and the session is registered.
		writeEvent("sess-live", fmt.Sprintf(
			`{"type":"open","item_id":"live1","session_id":"sess-live","kind":"question","detail":"Answer me","pane":"10","ts":%d}`,
			nowUnix-100,
		))
		// Dead pane, non-vouched: a Stop panel that would reach rendered_panels
		// and last_closers, a reapable close gate, and an idle record.
		writeEvent("sess-deadpane", fmt.Sprintf(
			`{"type":"open","item_id":"dp1","session_id":"sess-deadpane","kind":"question","event":"Stop","detail":"approve: /vault-cli:session-close","pane":"99","ts":%d}`,
			nowUnix-200,
		))
		writeEvent("sess-deadreap", fmt.Sprintf(
			`{"type":"open","item_id":"dr1","session_id":"sess-deadreap","kind":"question","detail":"approve: /vault-cli:session-close","pane":"98","ts":%d}`,
			nowUnix-300,
		))
		writeEvent("sess-deadidle", fmt.Sprintf(
			`{"type":"open","item_id":"di1","session_id":"sess-deadidle","kind":"idle","detail":"idle","pane":"97","ts":%d}`,
			nowUnix-400,
		))
		// Quiet row: its pane 10 IS live, but the session is not in the registry
		// and has no transcript — the quiet clause alone drops it. It is an idle
		// record so it sits in the needs population the quiet set is computed over.
		writeEvent("sess-quiet", fmt.Sprintf(
			`{"type":"open","item_id":"q1","session_id":"sess-quiet","kind":"idle","detail":"idle","pane":"10","ts":%d}`,
			nowUnix-500,
		))
		// Dead-pane tool marker: would reach stuck without the filter.
		writeFile(
			filepath.Join(stateDir, "sess-deadtool.tool.json"),
			fmt.Sprintf(
				`{"session_id":"sess-deadtool","kind":"tool","detail":"Bash","pane":"96","ts":%d}`,
				nowUnix-3600,
			),
		)

		// Positive control: a store-vouched row with an empty pane stays included
		// (the script's is_live exemption needs an empty pane AND the voucher).
		// A store-vouched row with a non-empty dead pane is dropped.
		provenanceMap = pkg.Provenances{"store-v2": {Pane: "95"}}
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{
			storeItem("sess-vouched", "v1"),
			storeItem("sess-voucheddead", "v2"),
		}, nil)

		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())

		sessionIDs := func(rows []pkg.WhoNeedsMeSectionRow) map[string]bool {
			out := map[string]bool{}
			for _, row := range rows {
				out[row.SessionID] = true
			}
			return out
		}
		Expect(sessionIDs(feed.LastClosers)).To(HaveKey("sess-vouched"),
			"a store-vouched empty-pane row must stay included")
		Expect(sessionIDs(feed.BoardMissing)).To(HaveKey("sess-live"),
			"a row whose pane is live and whose session is not quiet must stay included")

		// Non-live rows are excluded from every section.
		for name, rows := range map[string][]pkg.WhoNeedsMeSectionRow{
			"rendered_panels": feed.RenderedPanels,
			"stuck":           feed.Stuck,
			"reapable":        feed.Reapable,
			"idle_turn_ended": feed.IdleTurnEnded,
			"last_closers":    feed.LastClosers,
			"board_missing":   feed.BoardMissing,
		} {
			ids := sessionIDs(rows)
			Expect(ids).NotTo(HaveKey("sess-deadpane"), name)
			Expect(ids).NotTo(HaveKey("sess-deadreap"), name)
			Expect(ids).NotTo(HaveKey("sess-deadidle"), name)
			Expect(ids).NotTo(HaveKey("sess-quiet"), name)
			Expect(ids).NotTo(HaveKey("sess-deadtool"), name)
			Expect(ids).NotTo(HaveKey("sess-voucheddead"), name)
		}
		Expect(feed.Reapable).To(BeEmpty(), "the dead-pane reapable row is dropped")
		Expect(feed.Stuck).To(BeEmpty(), "the dead-pane tool marker is dropped")
	})

	It(
		"keeps a store-backed Stop panel whose event-log record was closed (parity: rendered_panels)",
		func() {
			nowUnix := stdtime.Now().Unix()
			paneMap = map[int]pkg.Pane{}
			// Store item open; its event log has an open Stop record (empty pane)
			// followed by a close line. The script's normalize_store_item still merges
			// the open record's `event: Stop`, so the row renders as a panel.
			writeFile(filepath.Join(stateDir, "sess-panel.events.jsonl"),
				fmt.Sprintf(
					`{"type":"open","item_id":"p1","session_id":"sess-panel","kind":"question","event":"Stop","detail":"closer","pane":"","ts":%d}`,
					nowUnix-100,
				)+"\n"+`{"type":"close","item_id":"p1"}`+"\n")
			// A closed event-log record NOT backed by the store is excluded (answered).
			writeFile(filepath.Join(stateDir, "sess-closed.events.jsonl"),
				fmt.Sprintf(
					`{"type":"open","item_id":"c1","session_id":"sess-closed","kind":"question","event":"Stop","detail":"closer","pane":"","ts":%d}`,
					nowUnix-100,
				)+"\n"+`{"type":"close","item_id":"c1"}`+"\n")

			store := &mocks.AttentionStore{}
			store.ReadReturns(pkg.Items{storeItem("sess-panel", "p1")}, nil)
			feed, err := newReader(store).Read(ctx)
			Expect(err).To(BeNil())
			Expect(feed.RenderedPanels).To(HaveLen(1), "the store-backed Stop panel renders")
			Expect(feed.RenderedPanels[0].SessionID).To(Equal("sess-panel"))
			for _, row := range feed.RenderedPanels {
				Expect(row.SessionID).NotTo(Equal("sess-closed"),
					"a closed non-store record stays out of the sections")
			}
		},
	)

	It(
		"keeps an item re-opened after a close (last record decides the state)",
		func() {
			nowUnix := stdtime.Now().Unix()
			paneMap = map[int]pkg.Pane{70: {PaneID: 70}}
			writeFile(
				filepath.Join(sessionsDir, "sess-reopen.json"),
				registryEntry("sess-reopen", "name-sess-reopen", "idle"),
			)
			// open -> close -> open on the SAME item id (a re-asked gate reuses the
			// deterministic session:kind:detail hash). The last record is open, so
			// the gate is live and must stay in the sections.
			writeFile(filepath.Join(stateDir, "sess-reopen.events.jsonl"),
				fmt.Sprintf(
					`{"type":"open","item_id":"r1","session_id":"sess-reopen","kind":"question","detail":"Re-asked?","pane":"70","ts":%d}`,
					nowUnix-300,
				)+"\n"+`{"type":"close","item_id":"r1"}`+"\n"+
					fmt.Sprintf(
						`{"type":"open","item_id":"r1","session_id":"sess-reopen","kind":"question","detail":"Re-asked?","pane":"70","ts":%d}`,
						nowUnix-100,
					)+"\n")
			store := &mocks.AttentionStore{}
			store.ReadReturns(pkg.Items{}, nil)
			feed, err := newReader(store).Read(ctx)
			Expect(err).To(BeNil())
			Expect(feed.BoardMissing).To(HaveLen(1), "the re-opened gate is live")
			Expect(feed.BoardMissing[0].SessionID).To(Equal("sess-reopen"))
		},
	)

	It("excludes a store item targeted at a manager tier from the sections", func() {
		paneMap = map[int]pkg.Pane{}
		item := storeItem("sess-fleet", "f1")
		item.Target = pkg.Target("fleet")
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{item}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.LastClosers).To(BeEmpty(),
			"a fleet-targeted item is not the operator's row")

		// Control: the same item targeted at the operator is included.
		operatorItem := storeItem("sess-fleet", "f1")
		operatorItem.Target = pkg.OperatorTarget
		operatorStore := &mocks.AttentionStore{}
		operatorStore.ReadReturns(pkg.Items{operatorItem}, nil)
		operatorFeed, err := newReader(operatorStore).Read(ctx)
		Expect(err).To(BeNil())
		Expect(operatorFeed.LastClosers).To(HaveLen(1))
	})

	It("keys a store row on the item's ProducerID, not the LivenessRef session", func() {
		paneMap = map[int]pkg.Pane{}
		item := storeItem("sess-owner", "p1")
		item.ProducerID = pkg.ProducerID("attention-unforwarded-closers")
		item.LivenessRef = pkg.LivenessRef("session:sess-other")
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{item}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.LastClosers).To(HaveLen(1))
		Expect(feed.LastClosers[0].SessionID).To(Equal("attention-unforwarded-closers"),
			"the script keys a store row on ProducerID")
	})

	It("keeps a legacy .needs.json snapshot in the needs population", func() {
		paneMap = map[int]pkg.Pane{70: {PaneID: 70}}
		writeFile(
			filepath.Join(sessionsDir, "sess-legacy.json"),
			registryEntry("sess-legacy", "name-sess-legacy", "idle"),
		)
		writeFile(filepath.Join(stateDir, "sess-legacy.needs.json"), fmt.Sprintf(
			`{"session_id":"sess-legacy","kind":"question","pane":"70","detail":"Legacy gate","ts":%d}`,
			stdtime.Now().Unix()-100,
		))
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.LastClosers).To(HaveLen(1))
		Expect(feed.LastClosers[0].SessionID).To(Equal("sess-legacy"))
	})

	It("reads a post-compact resume block's Open decision as the closer", func() {
		paneMap = map[int]pkg.Pane{70: {PaneID: 70}}
		writeFile(
			filepath.Join(sessionsDir, "sess-resume.json"),
			registryEntry("sess-resume", "name-sess-resume", "idle"),
		)
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-resume.jsonl"),
			transcriptWith(
				"working\nOpen decision: pick — 1. re-scope the SC3 bar now · 2. leave it held",
			),
		)
		writeEvent("sess-resume", fmt.Sprintf(
			`{"type":"open","item_id":"rs1","session_id":"sess-resume","kind":"idle","event":"Stop","detail":"idle","pane":"70","ts":%d}`,
			stdtime.Now().Unix()-100,
		))
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.RenderedPanels).To(HaveLen(1),
			"the resume block's Open decision promotes the idle record to a panel")
		Expect(feed.RenderedPanels[0].SessionID).To(Equal("sess-resume"))
		Expect(feed.IdleTurnEnded).To(BeEmpty())
	})

	It("reads a standalone Ends line as the closer", func() {
		paneMap = map[int]pkg.Pane{71: {PaneID: 71}}
		writeFile(
			filepath.Join(sessionsDir, "sess-ends.json"),
			registryEntry("sess-ends", "name-sess-ends", "idle"),
		)
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-ends.jsonl"),
			transcriptWith("working\n⏰ Ends: wait for the next tick"),
		)
		writeEvent("sess-ends", fmt.Sprintf(
			`{"type":"open","item_id":"es1","session_id":"sess-ends","kind":"idle","event":"Stop","detail":"idle","pane":"71","ts":%d}`,
			stdtime.Now().Unix()-100,
		))
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.RenderedPanels).To(HaveLen(1))
		Expect(feed.RenderedPanels[0].SessionID).To(Equal("sess-ends"))
	})

	It(
		"drops a stale tool marker whose session has an idle event-log record (quiet)",
		func() {
			nowUnix := stdtime.Now().Unix()
			paneMap = map[int]pkg.Pane{50: {PaneID: 50}, 51: {PaneID: 51}}
			// The idle record is 48h old and its file is aged past the 24h
			// open/recent window, so it never enters the needs population — yet
			// the session's own idle record still makes it quiet for the tool
			// marker (the script's quiet set is computed over the idle record).
			idleFile := filepath.Join(stateDir, "sess-quiettool.events.jsonl")
			writeFile(idleFile, fmt.Sprintf(
				`{"type":"open","item_id":"q1","session_id":"sess-quiettool","kind":"idle","detail":"idle","pane":"50","ts":%d}`,
				nowUnix-48*3600,
			)+"\n")
			old := stdtime.Now().Add(-48 * stdtime.Hour)
			Expect(os.Chtimes(idleFile, old, old)).To(Succeed())
			writeFile(filepath.Join(stateDir, "sess-quiettool.tool.json"), fmt.Sprintf(
				`{"session_id":"sess-quiettool","kind":"tool","detail":"Bash","pane":"50","ts":%d}`,
				nowUnix-3600,
			))
			// Control: a stale tool marker with no idle record and no registry
			// entry is not quiet (the script's quiet set holds only sessions in
			// the needs population), so it stays.
			writeFile(filepath.Join(stateDir, "sess-livetool.tool.json"), fmt.Sprintf(
				`{"session_id":"sess-livetool","kind":"tool","detail":"Bash","pane":"51","ts":%d}`,
				nowUnix-3600,
			))
			store := &mocks.AttentionStore{}
			store.ReadReturns(pkg.Items{}, nil)
			feed, err := newReader(store).Read(ctx)
			Expect(err).To(BeNil())
			Expect(feed.Stuck).To(HaveLen(1), "only the session without an idle record stays")
			Expect(feed.Stuck[0].SessionID).To(Equal("sess-livetool"))
		},
	)

	It("keeps a store-vouched session's tool marker (vouched beats quiet)", func() {
		nowUnix := stdtime.Now().Unix()
		paneMap = map[int]pkg.Pane{52: {PaneID: 52}}
		idleFile := filepath.Join(stateDir, "sess-vouchedtool.events.jsonl")
		writeFile(idleFile, fmt.Sprintf(
			`{"type":"open","item_id":"i1","session_id":"sess-vouchedtool","kind":"idle","detail":"idle","pane":"52","ts":%d}`,
			nowUnix-48*3600,
		)+"\n")
		old := stdtime.Now().Add(-48 * stdtime.Hour)
		Expect(os.Chtimes(idleFile, old, old)).To(Succeed())
		writeFile(filepath.Join(stateDir, "sess-vouchedtool.tool.json"), fmt.Sprintf(
			`{"session_id":"sess-vouchedtool","kind":"tool","detail":"Bash","pane":"52","ts":%d}`,
			nowUnix-3600,
		))
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{storeItem("sess-vouchedtool", "sv1")}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.Stuck).To(HaveLen(1), "a store-vouched session is never quiet")
		Expect(feed.Stuck[0].SessionID).To(Equal("sess-vouchedtool"))
	})

	It("keeps a store-backed Stop panel whose event log fell outside the recent window", func() {
		nowUnix := stdtime.Now().Unix()
		paneMap = map[int]pkg.Pane{}
		// The open Stop record + close line are 30 h old and the file's mtime is
		// aged past the 24 h window, so the file is skipped by loadNeeds — the
		// store item must still pick up event: Stop from its own session log.
		eventsFile := filepath.Join(stateDir, "sess-oldpanel.events.jsonl")
		writeFile(eventsFile, fmt.Sprintf(
			`{"type":"open","item_id":"op1","session_id":"sess-oldpanel","kind":"question","event":"Stop","detail":"closer","pane":"","ts":%d}`,
			nowUnix-30*3600,
		)+"\n"+`{"type":"close","item_id":"op1"}`+"\n")
		old := stdtime.Now().Add(-30 * stdtime.Hour)
		Expect(os.Chtimes(eventsFile, old, old)).To(Succeed())
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{storeItem("sess-oldpanel", "op1")}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.RenderedPanels).To(HaveLen(1),
			"the store-backed Stop panel renders even from an out-of-window log file")
		Expect(feed.RenderedPanels[0].SessionID).To(Equal("sess-oldpanel"))
	})

	It("adds a pane-free last-closers row for a live session with no needs record", func() {
		paneMap = map[int]pkg.Pane{}
		writeFile(
			filepath.Join(sessionsDir, "sess-idleonly.json"),
			registryEntry("sess-idleonly", "name-sess-idleonly", "idle"),
		)
		writeFile(
			filepath.Join(transcriptsRoot, "proj", "sess-idleonly.jsonl"),
			transcriptWith("working\n👤 You: nothing — continuing"),
		)
		store := &mocks.AttentionStore{}
		store.ReadReturns(pkg.Items{}, nil)
		feed, err := newReader(store).Read(ctx)
		Expect(err).To(BeNil())
		Expect(feed.LastClosers).To(HaveLen(1))
		Expect(feed.LastClosers[0].SessionID).To(Equal("sess-idleonly"))
		Expect(feed.LastClosers[0].Class).To(Equal("routine"))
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
