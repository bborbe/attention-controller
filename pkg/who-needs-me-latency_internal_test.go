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
	"testing"
	"time"

	libtime "github.com/bborbe/time"
)

// whoNeedsMeLatencyReader builds a reader over a temp datadir for the latency
// specs: no store, no registry, a real transcript reader over projectsRoot.
func whoNeedsMeLatencyReader(
	t *testing.T,
	stateDir, projectsRoot string,
	now time.Time,
) *whoNeedsMeReader {
	t.Helper()
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(now)
	})
	return &whoNeedsMeReader{
		transcripts: NewTranscriptReader(projectsRoot),
		stateDir:    stateDir,
		now:         clock,
		caches:      newWhoNeedsMeCaches(),
	}
}

func writeLatencyFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func latencyTranscript(text string) string {
	payload, err := json.Marshal(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []map[string]string{{"type": "text", "text": text}},
		},
	})
	if err != nil {
		panic(err)
	}
	return string(payload) + "\n"
}

func latencyEvent(sessionID, itemID, pane, detail string, ts int64) string {
	return fmt.Sprintf(
		`{"type":"open","item_id":%q,"session_id":%q,"kind":"question","detail":%q,"pane":%q,"ts":%d}`,
		itemID,
		sessionID,
		detail,
		pane,
		ts,
	)
}

// SC2: the section population keeps a record whose pane is live or whose
// timestamp is within 24 h of now, and excludes an old record whose pane is gone.
func TestWhoNeedsMeRecentWindowExcludesOldRecords(t *testing.T) {
	now := time.Unix(1765000000, 0)
	stateDir := t.TempDir()
	writeLatencyFile(t, filepath.Join(stateDir, "sess-old-gone.events.jsonl"),
		latencyEvent("sess-old-gone", "a1", "99", "old gate", now.Add(-48*time.Hour).Unix())+"\n")
	writeLatencyFile(
		t,
		filepath.Join(stateDir, "sess-old-live.events.jsonl"),
		latencyEvent(
			"sess-old-live",
			"b1",
			"10",
			"old live gate",
			now.Add(-48*time.Hour).Unix(),
		)+"\n",
	)
	writeLatencyFile(t, filepath.Join(stateDir, "sess-new.events.jsonl"),
		latencyEvent("sess-new", "c1", "", "recent gate", now.Add(-time.Hour).Unix())+"\n")

	reader := whoNeedsMeLatencyReader(t, stateDir, t.TempDir(), now)
	// A store-backed open card older than the window is a live gate, not
	// history: the window narrows the event-log population only.
	storeNeeds := []whoNeedsMeEvent{{
		SessionID: "sess-store",
		ItemID:    "s1",
		Kind:      "question",
		Detail:    "store gate",
		TS:        floatPtr(float64(now.Add(-72 * time.Hour).Unix())),
	}}
	sections := reader.buildSections(
		context.Background(), now, storeNeeds, nil, false,
		map[string]struct{}{"sess-old-live": {}}, true,
	)
	seen := map[string]bool{}
	for _, row := range sections.LastClosers {
		seen[row.SessionID] = true
	}
	if !seen["sess-old-live"] || !seen["sess-new"] || !seen["sess-store"] {
		t.Fatalf("live-session, recent and store records must stay: %v", seen)
	}
	if seen["sess-old-gone"] {
		t.Fatalf("an old record whose session is not live must be excluded: %v", seen)
	}
	if len(sections.LastClosers) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(sections.LastClosers))
	}

	// A failed pane listing makes no claim about live sessions: no record is
	// dropped by the window.
	failed := reader.buildSections(
		context.Background(), now, storeNeeds, nil, false, nil, false,
	)
	if len(failed.LastClosers) != 4 {
		t.Fatalf("a failed pane listing must keep every record, got %d", len(failed.LastClosers))
	}
}

// SC2 boundary: exactly 24 h old is inside the window, one second past is not.
func TestWhoNeedsMeRecentWindowBoundary(t *testing.T) {
	now := time.Unix(1765000000, 0)
	at := now.Add(-24 * time.Hour).Unix()
	over := now.Add(-24*time.Hour - time.Second).Unix()
	kept := recentNeeds([]whoNeedsMeEvent{
		{SessionID: "at", ItemID: "1", TS: floatPtr(float64(at))},
		{SessionID: "over", ItemID: "2", TS: floatPtr(float64(over))},
		{SessionID: "none", ItemID: "3"},
	}, now, map[string]struct{}{}, true)
	if len(kept) != 2 {
		t.Fatalf("expected at-boundary and nil-ts records kept, got %d", len(kept))
	}
	for _, ev := range kept {
		if ev.SessionID == "over" {
			t.Fatalf("a record 24h+1s old with no live pane must be excluded")
		}
	}
}

func floatPtr(v float64) *float64 { return &v }

// SC3: transcript-tail reads scale with sessions (M), not records (N), and a
// changed transcript or an expired TTL re-reads.
func TestWhoNeedsMeTranscriptReadsScaleWithSessions(t *testing.T) {
	now := time.Unix(1765000000, 0)
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	proj := filepath.Join(projectsRoot, "proj")
	for _, sid := range []string{"s1", "s2"} {
		writeLatencyFile(t, filepath.Join(proj, sid+".jsonl"),
			latencyTranscript("working\n👤 You: approve: /vault-cli:session-close"))
	}
	var needs []whoNeedsMeEvent
	for _, sid := range []string{"s1", "s2"} {
		for i := 0; i < 3; i++ {
			needs = append(needs, whoNeedsMeEvent{
				SessionID: sid,
				ItemID:    fmt.Sprintf("%s-%d", sid, i),
				Kind:      "question",
				Detail:    "gate",
				TS:        floatPtr(float64(now.Unix() - 60)),
			})
		}
	}
	reader := whoNeedsMeLatencyReader(t, stateDir, projectsRoot, now)
	reads := 0
	orig := reader.caches.readTurn
	reader.caches.readTurn = func(path string) ([]string, bool) {
		reads++
		return orig(path)
	}

	enriched := reader.enrichAll(context.Background(), needs, now)
	if reads != 2 {
		t.Fatalf("expected 2 transcript reads for 2 sessions over 6 records, got %d", reads)
	}
	for _, e := range enriched {
		if e.superseded {
			t.Fatalf("a closer with no later turn must not be superseded")
		}
	}

	// Second pass with unchanged transcripts: no new reads.
	reader.enrichAll(context.Background(), needs, now)
	if reads != 2 {
		t.Fatalf("unchanged transcripts must not re-read, got %d reads", reads)
	}

	// Changed transcript: s1 gets a later user turn, so it is re-read and superseded.
	f, err := os.OpenFile(filepath.Join(proj, "s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	if _, err := f.WriteString(`{"type":"user","message":{"content":[]}}` + "\n"); err != nil {
		t.Fatalf("append transcript: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	enriched = reader.enrichAll(context.Background(), needs, now)
	if reads != 3 {
		t.Fatalf("a changed transcript must re-read that session once, got %d reads", reads)
	}
	superseded := map[string]bool{}
	for _, e := range enriched {
		superseded[e.ev.SessionID] = e.superseded
	}
	if !superseded["s1"] || superseded["s2"] {
		t.Fatalf("expected s1 superseded and s2 not: %v", superseded)
	}

	// TTL expiry re-reads even an unchanged transcript.
	reader.enrichAll(context.Background(), needs, now.Add(whoNeedsMeTurnCacheTTL+time.Second))
	if reads != 5 {
		t.Fatalf("expected both sessions re-read after TTL expiry, got %d reads", reads)
	}
}

// SC4: the vault listing is cached across K task-link records (≤ 1 per
// request), and a changed task file is re-read via its mtime/size.
func TestWhoNeedsMeTaskStatusListsVaultsAtMostOnce(t *testing.T) {
	now := time.Unix(1765000000, 0)
	obsidianDir := t.TempDir()
	t.Setenv("OBSIDIAN", obsidianDir)
	taskPath := filepath.Join(obsidianDir, "Vault", "25 Tasks", "T.md")
	writeLatencyFile(t, taskPath, "---\nstatus: completed\n---\n\n# Task\n")

	projectsRoot := t.TempDir()
	proj := filepath.Join(projectsRoot, "proj")
	link := "📌 Task: [T](obsidian://open?vault=Vault&file=25%20Tasks%2FT)"
	var needs []whoNeedsMeEvent
	for i := 0; i < 3; i++ {
		sid := fmt.Sprintf("s%d", i)
		writeLatencyFile(t, filepath.Join(proj, sid+".jsonl"),
			latencyTranscript("done\n👤 You: "+link))
		needs = append(needs, whoNeedsMeEvent{
			SessionID: sid,
			ItemID:    fmt.Sprintf("id-%d", i),
			Kind:      "question",
			Detail:    "approve: /vault-cli:session-close",
			TS:        floatPtr(float64(now.Unix() - 60)),
		})
	}
	reader := whoNeedsMeLatencyReader(t, t.TempDir(), projectsRoot, now)
	listings := 0
	orig := reader.caches.listVaults
	reader.caches.listVaults = func(root string) []string {
		listings++
		return orig(root)
	}

	enriched := reader.enrichAll(context.Background(), needs, now)
	if listings != 1 {
		t.Fatalf("expected 1 vault listing for 3 task-link records, got %d", listings)
	}
	for _, e := range enriched {
		if e.taskStatus != "completed" {
			t.Fatalf("expected task status completed, got %q", e.taskStatus)
		}
	}

	// A changed task file is re-read (mtime/size keyed) without another listing.
	writeLatencyFile(t, taskPath, "---\nstatus: in_progress\n---\n\n# Task\n")
	enriched = reader.enrichAll(context.Background(), needs, now)
	if listings != 1 {
		t.Fatalf("vault listing must stay cached across requests, got %d", listings)
	}
	for _, e := range enriched {
		if e.taskStatus != "in_progress" {
			t.Fatalf("expected re-read task status in_progress, got %q", e.taskStatus)
		}
	}
}
