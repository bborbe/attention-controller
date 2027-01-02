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
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// countingVaultClient counts the vault-api task-list calls a spec makes.
type countingVaultClient struct {
	vaultapi.Client
	lists int
}

func (c *countingVaultClient) ListTasks(
	ctx context.Context,
	filter vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	c.lists++
	return c.Client.ListTasks(ctx, filter)
}

// filterCapturingClient records every TaskFilter it receives and returns one
// task row.
type filterCapturingClient struct {
	vaultapi.Client
	filters []vaultapi.TaskFilter
}

func (c *filterCapturingClient) ListTasks(
	_ context.Context,
	filter vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	c.filters = append(c.filters, filter)
	return []vaultapi.TaskItem{{Path: "25 Tasks/A.md", Status: "in_progress"}}, nil
}

// failingListClient answers every ListTasks call with err and counts the calls.
type failingListClient struct {
	vaultapi.Client
	err   error
	lists int
}

func (c *failingListClient) ListTasks(
	_ context.Context,
	_ vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	c.lists++
	return nil, c.err
}

// whoNeedsMeLatencyReader builds a reader over a temp datadir for the latency
// specs: no store, no registry, a real transcript reader over projectsRoot.
func whoNeedsMeLatencyReader(stateDir, projectsRoot string, now time.Time) *whoNeedsMeReader {
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(now)
	})
	return &whoNeedsMeReader{
		transcripts: NewTranscriptReader(projectsRoot),
		stateDir:    stateDir,
		now:         clock,
		caches:      newWhoNeedsMeCaches(nil, ""),
	}
}

func writeLatencyFile(path, content string) {
	ExpectWithOffset(1, os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
	ExpectWithOffset(1, os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
}

func latencyTranscript(text string) string {
	payload, err := json.Marshal(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []map[string]string{{"type": "text", "text": text}},
		},
	})
	ExpectWithOffset(1, err).To(BeNil())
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

func floatPtr(v float64) *float64 { return &v }

var _ = Describe("who-needs-me open/recent window and caches", func() {
	var ctx context.Context
	var now time.Time

	BeforeEach(func() {
		ctx = context.Background()
		now = time.Unix(1765000000, 0)
	})

	It(
		"excludes an old record whose session is not live and keeps live-session, recent and store records",
		func() {
			stateDir := GinkgoT().TempDir()
			projectsRoot := GinkgoT().TempDir()
			writeLatencyFile(
				filepath.Join(stateDir, "sess-old-gone.events.jsonl"),
				latencyEvent(
					"sess-old-gone",
					"a1",
					"99",
					"old gate",
					now.Add(-48*time.Hour).Unix(),
				)+"\n",
			)
			writeLatencyFile(
				filepath.Join(stateDir, "sess-old-live.events.jsonl"),
				latencyEvent(
					"sess-old-live",
					"b1",
					"10",
					"old live gate",
					now.Add(-48*time.Hour).Unix(),
				)+"\n",
			)
			writeLatencyFile(filepath.Join(stateDir, "sess-new.events.jsonl"),
				latencyEvent("sess-new", "c1", "", "recent gate", now.Add(-time.Hour).Unix())+"\n")
			// sess-new is not in the registry; a fresh transcript keeps it out of the
			// quiet set (the liveness filter would drop it otherwise).
			writeLatencyFile(filepath.Join(projectsRoot, "proj", "sess-new.jsonl"),
				latencyTranscript("working\n👤 You: nothing — continuing"))

			reader := whoNeedsMeLatencyReader(stateDir, projectsRoot, now)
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
				ctx, now, storeNeeds, nil, false,
				map[string]struct{}{"sess-old-live": {}}, true,
				nil, nil,
			)
			seen := map[string]bool{}
			for _, row := range sections.LastClosers {
				seen[row.SessionID] = true
			}
			Expect(seen).To(HaveKey("sess-old-live"))
			Expect(seen).To(HaveKey("sess-new"))
			Expect(seen).To(HaveKey("sess-store"))
			Expect(seen).NotTo(HaveKey("sess-old-gone"))
			Expect(sections.LastClosers).To(HaveLen(3))
		},
	)

	It("keeps a record exactly at the 24 h boundary and drops one a second past", func() {
		reader := whoNeedsMeLatencyReader(GinkgoT().TempDir(), GinkgoT().TempDir(), now)
		at := now.Add(-24 * time.Hour).Unix()
		over := now.Add(-24*time.Hour - time.Second).Unix()
		kept := reader.recentNeeds([]whoNeedsMeEvent{
			{SessionID: "at", ItemID: "1", TS: floatPtr(float64(at))},
			{SessionID: "over", ItemID: "2", TS: floatPtr(float64(over))},
			{SessionID: "none", ItemID: "3"},
		}, now, map[string]struct{}{}, true)
		Expect(kept).To(HaveLen(2))
		for _, ev := range kept {
			Expect(ev.SessionID).NotTo(Equal("over"))
		}
	})

	It("does not apply the window when the session-registry read failed", func() {
		stateDir := GinkgoT().TempDir()
		writeLatencyFile(filepath.Join(stateDir, "sess-old.events.jsonl"),
			latencyEvent("sess-old", "a1", "99", "old gate", now.Add(-48*time.Hour).Unix())+"\n")
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		failed := reader.buildSections(ctx, now, nil, nil, false, nil, false, nil, nil)
		Expect(failed.LastClosers).To(HaveLen(1),
			"a failed registry read must keep every record")
	})

	It("treats every registry session as live, even without a resolved pane", func() {
		set := liveSessionSet([]WhoNeedsMeSession{
			{SessionID: "s-headless"},
			{SessionID: "s-paned", Pane: "10"},
		})
		Expect(set).To(HaveKey("s-headless"))
		Expect(set).To(HaveKey("s-paned"))
	})

	It("reads transcript tails once per session, not once per record", func() {
		stateDir := GinkgoT().TempDir()
		projectsRoot := GinkgoT().TempDir()
		proj := filepath.Join(projectsRoot, "proj")
		for _, sid := range []string{"s1", "s2"} {
			writeLatencyFile(filepath.Join(proj, sid+".jsonl"),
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
		reader := whoNeedsMeLatencyReader(stateDir, projectsRoot, now)
		reads := 0
		orig := reader.caches.readTurn
		reader.caches.readTurn = func(path string) ([]string, bool) {
			reads++
			return orig(path)
		}

		enriched := reader.enrichAll(ctx, needs, now)
		Expect(reads).To(Equal(2), "2 transcript reads for 2 sessions over 6 records")
		for _, e := range enriched {
			Expect(e.superseded).To(BeFalse(), "a closer with no later turn is not superseded")
		}

		// Second pass with unchanged transcripts: no new reads.
		reader.enrichAll(ctx, needs, now)
		Expect(reads).To(Equal(2), "unchanged transcripts must not re-read")

		// Changed transcript: s1 gets a later user turn, so it is re-read and superseded.
		f, err := os.OpenFile(filepath.Join(proj, "s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = f.WriteString(`{"type":"user","message":{"content":[]}}` + "\n")
		Expect(err).To(BeNil())
		Expect(f.Close()).To(Succeed())

		enriched = reader.enrichAll(ctx, needs, now)
		Expect(reads).To(Equal(3), "a changed transcript re-reads that session once")
		superseded := map[string]bool{}
		for _, e := range enriched {
			superseded[e.ev.SessionID] = e.superseded
		}
		Expect(superseded["s1"]).To(BeTrue())
		Expect(superseded["s2"]).To(BeFalse())

		// TTL expiry re-reads even an unchanged transcript.
		reader.enrichAll(ctx, needs, now.Add(whoNeedsMeTurnCacheTTL+time.Second))
		Expect(reads).To(Equal(5), "both sessions re-read after TTL expiry")
	})

	It(
		"reads task status from vault-api, lists once per TTL, and never touches the vault files",
		func() {
			vaultDir := GinkgoT().TempDir()
			taskPath := filepath.Join(vaultDir, "25 Tasks", "T.md")
			writeLatencyFile(taskPath, "---\nstatus: completed\n---\n\n# Task\n")
			client := &countingVaultClient{Client: fixtureVaultClient(vaultDir)}

			// The direct-file fallback would find this completed file; the vault-api
			// answer is in_progress, so a file read would return the wrong status.
			obsidianDir := GinkgoT().TempDir()
			GinkgoT().Setenv("OBSIDIAN", obsidianDir)
			writeLatencyFile(filepath.Join(obsidianDir, "Vault", "25 Tasks", "T.md"),
				"---\nstatus: in_progress\n---\n\n# Task\n")

			projectsRoot := GinkgoT().TempDir()
			proj := filepath.Join(projectsRoot, "proj")
			link := "📌 Task: [T](obsidian://open?vault=Vault&file=25%20Tasks%2FT)"
			var needs []whoNeedsMeEvent
			for i := 0; i < 3; i++ {
				sid := fmt.Sprintf("s%d", i)
				writeLatencyFile(filepath.Join(proj, sid+".jsonl"),
					latencyTranscript("done\n👤 You: "+link))
				needs = append(needs, whoNeedsMeEvent{
					SessionID: sid,
					ItemID:    fmt.Sprintf("id-%d", i),
					Kind:      "question",
					Detail:    "approve: /vault-cli:session-close",
					TS:        floatPtr(float64(now.Unix() - 60)),
				})
			}
			reader := whoNeedsMeLatencyReader(GinkgoT().TempDir(), projectsRoot, now)
			reader.caches.client = client
			reader.caches.vaultName = "Vault"
			var vaultStats []string
			origStat := reader.caches.stat
			reader.caches.stat = func(path string) (os.FileInfo, error) {
				if strings.HasPrefix(path, obsidianDir) || strings.HasPrefix(path, vaultDir) {
					vaultStats = append(vaultStats, path)
				}
				return origStat(path)
			}

			enriched := reader.enrichAll(ctx, needs, now)
			Expect(client.lists).To(Equal(1), "1 vault-api task list for 3 task-link records")
			for _, e := range enriched {
				Expect(e.taskStatus).To(Equal("completed"))
			}
			Expect(vaultStats).To(BeEmpty(), "no stat under the vault root")

			// A changed task is re-read after the TTL, from vault-api only.
			writeLatencyFile(taskPath, "---\nstatus: in_progress\n---\n\n# Task\n")
			enriched = reader.enrichAll(ctx, needs, now.Add(whoNeedsMeTaskCacheTTL+time.Second))
			Expect(client.lists).To(Equal(2), "task list re-read after TTL expiry")
			for _, e := range enriched {
				Expect(e.taskStatus).To(Equal("in_progress"))
			}
			Expect(vaultStats).To(BeEmpty(), "no stat under the vault root")
		},
	)

	It("returns no task status on a missing or unready index, never a file read", func() {
		obsidianDir := GinkgoT().TempDir()
		GinkgoT().Setenv("OBSIDIAN", obsidianDir)
		writeLatencyFile(filepath.Join(obsidianDir, "Vault", "25 Tasks", "T.md"),
			"---\nstatus: completed\n---\n\n# Task\n")
		link := "📌 Task: [T](obsidian://open?vault=Vault&file=25%20Tasks%2FT)"
		reader := whoNeedsMeLatencyReader(GinkgoT().TempDir(), GinkgoT().TempDir(), now)
		reader.caches.vaultName = "Vault"
		unready := &failingListClient{err: &vaultapi.UnreadyIndexError{
			Path: "/api/v1/tasks", Status: 503, Body: `{"status":"starting"}`,
		}}
		reader.caches.client = unready
		statCalled := false
		reader.caches.stat = func(path string) (os.FileInfo, error) {
			statCalled = true
			return nil, os.ErrNotExist
		}
		Expect(reader.caches.taskStatusCached(ctx, link, now)).To(Equal(""))
		Expect(statCalled).To(BeFalse(), "no file-call seam is invoked on an unready index")
		// A failed list is cached for the TTL: the second record does not retry.
		Expect(reader.caches.taskStatusCached(ctx, link, now)).To(Equal(""))
		Expect(unready.lists).To(Equal(1), "a failed list is cached for the TTL")
		Expect(
			reader.caches.taskStatusCached(ctx, link, now.Add(whoNeedsMeTaskCacheTTL+time.Second)),
		).To(Equal(""))
		Expect(unready.lists).To(Equal(2), "a failed list is retried after TTL expiry")

		// A list that answers without the linked task also yields no status.
		later := now.Add(2*whoNeedsMeTaskCacheTTL + 2*time.Second)
		reader.caches.client = fixtureVaultClient(GinkgoT().TempDir())
		Expect(reader.caches.taskStatusCached(ctx, link, later)).To(Equal(""))

		// An empty vault name disables the vault-api read entirely.
		reader.caches.vaultName = ""
		Expect(reader.caches.taskStatusCached(ctx, link, later)).To(Equal(""))
		Expect(statCalled).To(BeFalse())
	})

	It(
		"skips an old event-log file whose session is not live, and folds a live session's old file",
		func() {
			stateDir := GinkgoT().TempDir()
			oldGone := filepath.Join(stateDir, "sess-old-gone.events.jsonl")
			writeLatencyFile(
				oldGone,
				latencyEvent(
					"sess-old-gone",
					"a1",
					"99",
					"old gate",
					now.Add(-48*time.Hour).Unix(),
				)+"\n",
			)
			oldLive := filepath.Join(stateDir, "sess-old-live.events.jsonl")
			writeLatencyFile(
				oldLive,
				latencyEvent(
					"sess-old-live",
					"b1",
					"10",
					"old live gate",
					now.Add(-48*time.Hour).Unix(),
				)+"\n",
			)
			oldTime := now.Add(-48 * time.Hour)
			Expect(os.Chtimes(oldGone, oldTime, oldTime)).To(Succeed())
			Expect(os.Chtimes(oldLive, oldTime, oldTime)).To(Succeed())
			recentFile := filepath.Join(stateDir, "sess-recent.events.jsonl")
			writeLatencyFile(
				recentFile,
				latencyEvent(
					"sess-recent",
					"c1",
					"",
					"recent gate",
					now.Add(-time.Hour).Unix(),
				)+"\n",
			)
			Expect(os.Chtimes(recentFile, now, now)).To(Succeed())

			reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
			needs := reader.loadNeeds(ctx, now, map[string]struct{}{"sess-old-live": {}}, true)
			ids := map[string]bool{}
			for _, ev := range needs {
				ids[ev.SessionID] = true
			}
			Expect(ids).To(HaveKey("sess-old-live"))
			Expect(ids).To(HaveKey("sess-recent"))
			Expect(ids).NotTo(HaveKey("sess-old-gone"),
				"an old file whose session is not live is skipped without folding")

			// Unknown liveness folds every file — the window is not applied.
			all := reader.loadNeeds(ctx, now, nil, false)
			Expect(all).To(HaveLen(3))
		},
	)

	It("caches a per-file fold until the file's size or mtime changes", func() {
		stateDir := GinkgoT().TempDir()
		path := filepath.Join(stateDir, "s1.events.jsonl")
		writeLatencyFile(
			path,
			latencyEvent("s1", "a1", "", "gate", now.Add(-time.Minute).Unix())+"\n",
		)
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		folds := 0
		fold := func(p string) []whoNeedsMeEvent {
			folds++
			return foldEventLogFile(p)
		}
		first := reader.caches.cachedFileEvents(path, now, fold)
		Expect(first).To(HaveLen(1))
		Expect(folds).To(Equal(1))

		// Unchanged file: served from the cache, no fold.
		again := reader.caches.cachedFileEvents(path, now, fold)
		Expect(again).To(HaveLen(1))
		Expect(folds).To(Equal(1))

		// Changed file: re-folded.
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = f.WriteString(latencyEvent("s1", "a2", "", "gate2", now.Unix()) + "\n")
		Expect(err).To(BeNil())
		Expect(f.Close()).To(Succeed())
		changed := reader.caches.cachedFileEvents(path, now, fold)
		Expect(changed).To(HaveLen(2))
		Expect(folds).To(Equal(2))
	})

	It("does not cache a failed file read", func() {
		stateDir := GinkgoT().TempDir()
		path := filepath.Join(stateDir, "s1.events.jsonl")
		writeLatencyFile(
			path,
			latencyEvent("s1", "a1", "", "gate", now.Add(-time.Minute).Unix())+"\n",
		)
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		folds := 0
		fold := func(p string) []whoNeedsMeEvent {
			folds++
			return foldEventLogFile(p)
		}
		Expect(os.Chmod(path, 0o000)).To(Succeed())
		Expect(reader.caches.cachedFileEvents(path, now, fold)).To(BeNil())
		Expect(folds).To(Equal(1))

		// Once readable again the file folds normally — the failed read did not stick.
		Expect(os.Chmod(path, 0o600)).To(Succeed())
		got := reader.caches.cachedFileEvents(path, now, fold)
		Expect(got).To(HaveLen(1))
		Expect(folds).To(Equal(2))
	})

	It("folds an event log incrementally as it grows", func() {
		stateDir := GinkgoT().TempDir()
		path := filepath.Join(stateDir, "s1.events.jsonl")
		writeLatencyFile(
			path,
			latencyEvent("s1", "a1", "", "gate", now.Add(-time.Minute).Unix())+"\n",
		)
		reader := whoNeedsMeLatencyReader(stateDir, GinkgoT().TempDir(), now)
		bytesRead := 0
		origRead := reader.caches.readFrom
		reader.caches.readFrom = func(p string, offset int64) ([]byte, error) {
			content, err := origRead(p, offset)
			bytesRead += len(content)
			return content, err
		}
		first := reader.caches.cachedEventLogFold(path, now)
		Expect(first).To(HaveLen(1))
		Expect(bytesRead).To(Equal(0), "the first fold reads the whole file, not from an offset")

		// Append a new open item: the incremental fold reads the overlap prefix
		// plus ONLY the appended bytes.
		appended := latencyEvent("s1", "a2", "", "gate2", now.Unix()) + "\n"
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = f.WriteString(appended)
		Expect(err).To(BeNil())
		Expect(f.Close()).To(Succeed())
		second := reader.caches.cachedEventLogFold(path, now)
		Expect(second).To(HaveLen(2))
		Expect(bytesRead).To(Equal(eventLogOverlapBytes+len(appended)),
			"only the overlap prefix and the appended bytes are read")

		// Unchanged file: served from the cache, no read.
		third := reader.caches.cachedEventLogFold(path, now)
		Expect(third).To(HaveLen(2))
		Expect(bytesRead).To(Equal(eventLogOverlapBytes + len(appended)))

		// Close the first item: the next fold marks it answered (the last record
		// decides the state) and keeps the open one.
		closed := `{"type":"close","item_id":"a1"}` + "\n"
		f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		Expect(err).To(BeNil())
		_, err = f.WriteString(closed)
		Expect(err).To(BeNil())
		Expect(f.Close()).To(Succeed())
		fourth := reader.caches.cachedEventLogFold(path, now)
		Expect(fourth).To(HaveLen(2))
		states := map[string]string{}
		for _, ev := range fourth {
			states[ev.ItemID] = ev.State
		}
		Expect(states["a1"]).To(Equal("answered"))
		Expect(states["a2"]).To(Equal("open"))

		// A replaced file (new inode) larger than the old offset is folded whole.
		replacement := filepath.Join(stateDir, "s1.events.jsonl.tmp")
		writeLatencyFile(replacement,
			latencyEvent("s1", "b1", "", "gate-b1", now.Unix())+"\n"+
				latencyEvent("s1", "b2", "", "gate-b2", now.Unix())+"\n"+
				latencyEvent("s1", "b3", "", "gate-b3", now.Unix())+"\n")
		Expect(os.Rename(replacement, path)).To(Succeed())
		fifth := reader.caches.cachedEventLogFold(path, now)
		Expect(fifth).To(HaveLen(3))
		Expect(fifth[0].ItemID).To(Equal("b1"))

		// A shrunk file falls back to a full fold.
		writeLatencyFile(path, latencyEvent("s1", "c1", "", "gate-c1", now.Unix())+"\n")
		sixth := reader.caches.cachedEventLogFold(path, now)
		Expect(sixth).To(HaveLen(1))
		Expect(sixth[0].ItemID).To(Equal("c1"))

		// An in-place rewrite (same inode) that reaches a size >= the old offset
		// is caught by the overlap bytes and folded whole, not read as an append.
		writeLatencyFile(path,
			latencyEvent("s1", "d1", "", "gate-d1", now.Unix())+"\n"+
				latencyEvent("s1", "d2", "", "gate-d2", now.Unix())+"\n")
		seventh := reader.caches.cachedEventLogFold(path, now)
		Expect(seventh).To(HaveLen(2))
		Expect(seventh[0].ItemID).To(Equal("d1"))
		Expect(seventh[1].ItemID).To(Equal("d2"))
	})

	It("projects the who-needs-me task list to path and status", func() {
		client := &filterCapturingClient{}
		caches := newWhoNeedsMeCaches(client, "private-personal")

		statuses, ok := caches.taskStatuses(ctx, now)
		Expect(ok).To(BeTrue())
		Expect(statuses).To(Equal(map[string]string{"25 Tasks/A.md": "in_progress"}))
		Expect(client.filters).To(HaveLen(1))
		Expect(client.filters[0].Vault).To(Equal("private-personal"))
		Expect(client.filters[0].Fields).To(Equal([]string{"path", "status"}))
	})
})
