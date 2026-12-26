// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

const (
	// whoNeedsMeRecentWindow is the open/recent record window: a record whose
	// session is not in the session registry is kept only while its timestamp
	// is within this window of `now`.
	whoNeedsMeRecentWindow = 24 * time.Hour
	// whoNeedsMeTurnCacheTTL bounds a cached transcript-tail verdict. The cache
	// is also keyed on the transcript's size and mtime, so a changed transcript
	// is re-read without waiting for the TTL.
	whoNeedsMeTurnCacheTTL = 30 * time.Second
	// whoNeedsMeTaskCacheTTL bounds a cached vault-api task list (path -> status),
	// so a burst of records does not list the vault once per record.
	whoNeedsMeTaskCacheTTL = 30 * time.Second
	// whoNeedsMeDirCacheTTL bounds how stale the shared state-dir listing may
	// be. The listing is the one the event-ingest full pass refreshes every
	// eventIngestFullPassInterval (300 s), so a who-needs-me read reuses it
	// instead of paying a getattrlistbulk over ~9k entries (0.16 s measured
	// 2026-12-21). A created, removed or renamed `.tool.json` / `.needs.json`
	// marker is therefore visible within 300 s; a new event log is seen sooner
	// because its session id lands in hot.jsonl and mergeHotEventLogs stats it.
	whoNeedsMeDirCacheTTL = 300 * time.Second
	// whoNeedsMeCacheMaxEntries bounds each per-key cache so a long-lived
	// process cannot accumulate an entry per session ever seen.
	whoNeedsMeCacheMaxEntries = 4096
)

// turnCacheEntry is one cached transcript-tail verdict.
type turnCacheEntry struct {
	path       string
	size       int64
	modTime    time.Time
	superseded bool
	at         time.Time
}

// vaultTasksEntry is the cached vault-api task-list projection: vault-relative
// path -> status. failed records a failed list so a vault-api outage is retried
// at most once per TTL rather than once per task-link record.
type vaultTasksEntry struct {
	statuses map[string]string
	valid    bool
	failed   bool
	at       time.Time
}

// postedCacheEntry is one cached `<sid>.posted.json` closer lookup.
type postedCacheEntry struct {
	path    string
	size    int64
	modTime time.Time
	// ts is the record's own timestamp, and valid reports whether it was a
	// finite number not more than a minute ahead of the read. The freshness
	// window (postedCloserTTL) is evaluated against `now` on every hit, so an
	// unchanged file is read once and still expires at the right instant.
	ts     float64
	valid  bool
	closer string
	at     time.Time
}

// postedCloserAt returns the cached closer while the record is still within
// postedCloserTTL of now, or "" when it has aged out or never carried a valid
// timestamp.
func postedCloserAt(entry postedCacheEntry, nowSeconds float64) string {
	if !entry.valid || nowSeconds-entry.ts > postedCloserTTL.Seconds() {
		return ""
	}
	return entry.closer
}

// whoNeedsMeCaches holds the per-process lookups the who-needs-me read reuses
// across records and requests: the transcript-tail supersession verdict and the
// vault-api task-status projection.
//
// ⚠️ Every cache is bounded by age (TTL) AND keyed on the underlying file's
// size+mtime, so a changed transcript is re-read immediately rather than waiting
// for the TTL to expire. The task-status projection is read through vault-api
// and cached by TTL only — it never opens a file under the vault root.
// fileEventsCacheEntry is one cached per-file fold result (event-log or tool
// marker), keyed on the file's size and mtime.
type fileEventsCacheEntry struct {
	size    int64
	modTime time.Time
	events  []whoNeedsMeEvent
	at      time.Time
}

// eventLogFoldEntry is the incremental fold state of one event-log file: the
// bytes consumed so far and the last record per item id those bytes decoded to.
// eventLogOverlapBytes is how many bytes before the fold offset are kept and
// re-read to prove an in-place rewrite did not change the prefix. A truncate-
// then-regrow of the same inode can reach a size >= the cached offset with
// different content; the overlap check turns that case into a full fold.
const eventLogOverlapBytes = 64

type eventLogFoldEntry struct {
	info   os.FileInfo
	offset int64
	tail   []byte
	opened map[string]whoNeedsMeEventLine
	closed map[string]struct{}
	order  []string
	events []whoNeedsMeEvent
	at     time.Time
}

type whoNeedsMeCaches struct {
	mu         sync.Mutex
	taskListMu sync.Mutex
	turns      map[string]turnCacheEntry
	posted     map[string]postedCacheEntry
	fileEvents map[string]fileEventsCacheEntry
	eventLogs  map[string]eventLogFoldEntry
	vaultTasks vaultTasksEntry
	client     vaultapi.Client
	vaultName  string
	readTurn   func(path string) ([]string, bool)
	readFrom   func(path string, offset int64) ([]byte, error)
	readFile   func(path string) ([]byte, error)
	stat       func(path string) (os.FileInfo, error)
	scanDir    func(ctx context.Context, dir string) ([]dirScanEntry, error)
}

// newWhoNeedsMeCaches creates the reader's caches over the real file system and
// the vault-api client the task-status read uses.
func newWhoNeedsMeCaches(client vaultapi.Client, vaultName string) *whoNeedsMeCaches {
	return &whoNeedsMeCaches{
		turns:      map[string]turnCacheEntry{},
		posted:     map[string]postedCacheEntry{},
		fileEvents: map[string]fileEventsCacheEntry{},
		eventLogs:  map[string]eventLogFoldEntry{},
		client:     client,
		vaultName:  vaultName,
		readTurn:   readCloserTurnTail,
		readFrom:   readFileFrom,
		readFile:   os.ReadFile,
		stat:       os.Stat,
		scanDir:    scanDirEntries,
	}
}

// cachedDirEntries returns dir's direct children from a bulk directory scan,
// re-scanning at most once per whoNeedsMeDirCacheTTL.
//
// It replaces a filepath.Glob per pattern on every who-needs-me read: the state
// directory holds ~9k entries, and three globs per request plus a per-file stat
// per event log were the top cost of the read (measured 2026-12-18).
//
// ⚠️ The cache is bounded by the TTL ALONE, not by the directory mtime. The
// state directory's mtime moves constantly (every new event log, tool marker
// or open-question file), so an mtime-keyed cache was invalidated by almost
// every request and paid the full ~9k-entry getattrlistbulk scan (measured
// 2026-12-19: 0.09 s on one request). A created, removed or renamed entry is
// now seen within one TTL, the same bound a file modified in place already
// had; file CONTENT stays keyed on the file's own size+mtime by the per-file
// fold cache, so an append to a file already in the listing is picked up
// immediately.
//
// A failed scan is not cached and yields nil — the same empty answer a failed
// glob gave. The returned slice is READ-ONLY and shared with the cache.
func (c *whoNeedsMeCaches) cachedDirEntries(
	ctx context.Context,
	dir string,
	now time.Time,
) []dirScanEntry {
	if dir == "" {
		return nil
	}
	entries, at, err := sharedStateDirListing(dir).entries(
		ctx, dir, now, whoNeedsMeDirCacheTTL, c.scanDir,
	)
	if err != nil {
		return nil
	}
	return c.mergeHotEventLogs(ctx, dir, entries, at)
}

// mergeHotEventLogs adds the event logs whose session ids the hook appended to
// hot.jsonl since the shared listing was taken. The listing is refreshed by the
// event-ingest full pass every eventIngestFullPassInterval (300 s), so without
// this a brand-new session's log would be invisible to the who-needs-me read
// until the next full pass. Each named log is stat-ed directly (a few files,
// not a directory walk). The cached listing slice is never mutated: a change
// returns a fresh copy.
func (c *whoNeedsMeCaches) mergeHotEventLogs(
	ctx context.Context,
	dir string,
	entries []dirScanEntry,
	since time.Time,
) []dirScanEntry {
	path := filepath.Join(dir, eventIngestHotIndexFile)
	fh, err := os.Open(path)
	if err != nil {
		return entries
	}
	defer fh.Close()
	scanner := newLineScanner(fh)
	seen := map[string]struct{}{}
	additions := make([]dirScanEntry, 0, 8)
	for scanner.Scan() {
		if err := checkCanceled(ctx); err != nil {
			return entries
		}
		var record struct {
			SessionID string  `json:"session_id"`
			TS        float64 `json:"ts"`
		}
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}
		if record.TS < float64(since.Unix()) {
			continue
		}
		// ⚠️ The session id becomes a file name below: a crafted id with a path
		// separator or `..` would escape the state dir. Same guard the ingest
		// reader applies to the hot index.
		if !validHotIndexSession(record.SessionID) {
			continue
		}
		if _, ok := seen[record.SessionID]; ok {
			continue
		}
		seen[record.SessionID] = struct{}{}
		name := record.SessionID + ".events.jsonl"
		info, err := c.stat(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		additions = append(additions, dirScanEntry{
			Name:      name,
			Size:      info.Size(),
			ModTime:   info.ModTime(),
			sizeKnown: true,
		})
	}
	if len(additions) == 0 {
		return entries
	}
	return mergeDirEntries(entries, additions)
}

// mergeDirEntries returns entries with additions replacing same-named entries
// whose size or mtime differ, or appended when absent. entries is not mutated.
func mergeDirEntries(entries []dirScanEntry, additions []dirScanEntry) []dirScanEntry {
	out := make([]dirScanEntry, len(entries), len(entries)+len(additions))
	copy(out, entries)
	index := make(map[string]int, len(out))
	for i, entry := range out {
		index[entry.Name] = i
	}
	for _, addition := range additions {
		if i, ok := index[addition.Name]; ok {
			if out[i].Size == addition.Size && out[i].ModTime.Equal(addition.ModTime) {
				continue
			}
			out[i] = addition
			continue
		}
		index[addition.Name] = len(out)
		out = append(out, addition)
	}
	return out
}

// turnAfterCloserCached answers turnAfterCloser for a session, reading the
// transcript tail at most once per session while its size and mtime are
// unchanged and the cache entry is younger than the TTL.
func (c *whoNeedsMeCaches) turnAfterCloserCached(
	sessionID string,
	path string,
	now time.Time,
) bool {
	if path == "" {
		return false
	}
	info, err := c.stat(path)
	if err != nil {
		// An unreadable transcript keeps the row (turnAfterCloser's contract).
		return false
	}
	c.mu.Lock()
	entry, ok := c.turns[sessionID]
	c.mu.Unlock()
	if ok && entry.path == path && entry.size == info.Size() &&
		entry.modTime.Equal(info.ModTime()) && now.Sub(entry.at) < whoNeedsMeTurnCacheTTL {
		return entry.superseded
	}
	lines, read := c.readTurn(path)
	superseded := false
	if read {
		found, after := scanCloserTurn(lines)
		superseded = found && after
	}
	c.mu.Lock()
	c.turns[sessionID] = turnCacheEntry{
		path:       path,
		size:       info.Size(),
		modTime:    info.ModTime(),
		superseded: superseded,
		at:         now,
	}
	pruneTurnsLocked(c.turns, now)
	c.mu.Unlock()
	return superseded
}

// taskStatusCached returns the status of the vault task a closer links to,
// read from the vault-api task list. It never opens a file under the vault
// root, and it returns "" when the index is missing or unready — never a
// file-read fallback.
func (c *whoNeedsMeCaches) taskStatusCached(
	ctx context.Context,
	text string,
	now time.Time,
) string {
	rel, ok := taskLinkRel(text)
	if !ok {
		return ""
	}
	statuses, ok := c.taskStatuses(ctx, now)
	if !ok {
		return ""
	}
	return statuses[rel+".md"]
}

// taskStatuses returns the vault-api task list projected to path -> status,
// listing at most once per TTL. A failed or unready list returns ok=false and is
// cached for the TTL too, so a vault-api outage costs one HTTP attempt per
// window rather than one per task-link record.
func (c *whoNeedsMeCaches) taskStatuses(
	ctx context.Context,
	now time.Time,
) (map[string]string, bool) {
	if c.client == nil || c.vaultName == "" {
		return nil, false
	}
	c.taskListMu.Lock()
	defer c.taskListMu.Unlock()
	c.mu.Lock()
	entry := c.vaultTasks
	c.mu.Unlock()
	if entry.valid && now.Sub(entry.at) < whoNeedsMeTaskCacheTTL {
		if entry.failed {
			return nil, false
		}
		return entry.statuses, true
	}
	// Only path and status are read below; projecting the list to those two
	// fields keeps the rest of each task row off the wire and out of the decode.
	items, err := c.client.ListTasks(ctx, vaultapi.TaskFilter{
		Vault:  c.vaultName,
		Fields: []string{"path", "status"},
	})
	if err != nil {
		glog.V(2).Infof("who-needs-me: list tasks failed: %v", err)
		c.mu.Lock()
		c.vaultTasks = vaultTasksEntry{failed: true, valid: true, at: now}
		c.mu.Unlock()
		return nil, false
	}
	statuses := make(map[string]string, len(items))
	for _, item := range items {
		if item.Path == "" || item.Status == "" {
			continue
		}
		statuses[item.Path] = item.Status
	}
	c.mu.Lock()
	c.vaultTasks = vaultTasksEntry{statuses: statuses, valid: true, at: now}
	c.mu.Unlock()
	return statuses, true
}

// taskLinkRel extracts the vault-relative task path from a closer's `📌 Task:`
// link. The link is transcript-supplied, so it is untrusted input: any path
// that could leave the vault root is refused before it is joined onto it.
func taskLinkRel(text string) (string, bool) {
	m := taskLinkRE.FindStringSubmatch(text)
	if len(m) != 2 {
		return "", false
	}
	rel, err := url.QueryUnescape(m[1])
	if err != nil {
		return "", false
	}
	rel = filepath.Clean(rel)
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	return rel, true
}

// postedCloserCached returns the closer this session already posted a card for,
// or "" when there is none within the TTL. It reads `<sid>.posted.json` at most
// once per session while its size and mtime are unchanged; the record's
// freshness window (postedCloserTTL) is evaluated against `now` on every call,
// so an unchanged file is not re-read on the cache TTL. It fails open.
func (c *whoNeedsMeCaches) postedCloserCached(
	stateDir string,
	sessionID string,
	now time.Time,
) string {
	if stateDir == "" || sessionID == "" || !safeSessionID(sessionID) {
		return ""
	}
	// #nosec G703 -- sessionID is validated by safeSessionID, so the path stays
	// under stateDir and cannot traverse.
	path := filepath.Join(stateDir, sessionID+".posted.json")
	info, err := c.stat(path)
	if err != nil {
		return ""
	}
	nowSeconds := float64(now.Unix())
	c.mu.Lock()
	entry, ok := c.posted[sessionID]
	c.mu.Unlock()
	if ok && entry.path == path && entry.size == info.Size() &&
		entry.modTime.Equal(info.ModTime()) {
		return postedCloserAt(entry, nowSeconds)
	}
	content, err := c.readFile(path)
	if err != nil {
		return ""
	}
	var rec struct {
		TS     float64 `json:"ts"`
		Closer string  `json:"closer"`
	}
	if err := json.Unmarshal(content, &rec); err != nil {
		return ""
	}
	// ⚠️ The record is cached even when its ts is stale: the freshness window
	// is evaluated on every hit against the caller's `now`, so an unchanged
	// file is read once instead of re-read every whoNeedsMeTurnCacheTTL. A
	// stale record still answers "" — postedCloserAt applies the same test the
	// read applied before.
	entry = postedCacheEntry{
		path:    path,
		size:    info.Size(),
		modTime: info.ModTime(),
		ts:      rec.TS,
		valid:   isFinite(rec.TS) && rec.TS <= nowSeconds+60,
		closer:  normalizeCloserText(rec.Closer),
		at:      now,
	}
	c.mu.Lock()
	c.posted[sessionID] = entry
	prunePostedLocked(c.posted, now)
	c.mu.Unlock()
	return postedCloserAt(entry, nowSeconds)
}

// cachedFileEvents returns the fold of one event-log or tool file, re-folding
// only when the file's size or mtime changed since the cached entry. A file
// whose stat fails is folded directly (fail open, cache nothing).
func (c *whoNeedsMeCaches) cachedFileEvents(
	path string,
	now time.Time,
	fold func(string) []whoNeedsMeEvent,
) []whoNeedsMeEvent {
	info, err := c.stat(path)
	if err != nil {
		return fold(path)
	}
	c.mu.Lock()
	entry, ok := c.fileEvents[path]
	c.mu.Unlock()
	if ok && entry.size == info.Size() && entry.modTime.Equal(info.ModTime()) {
		return entry.events
	}
	events := fold(path)
	if events == nil {
		// A failed read must not be cached: the empty answer would stick until
		// the file's size or mtime changed. A successful fold of an empty file
		// returns a non-nil empty slice.
		return nil
	}
	c.mu.Lock()
	c.fileEvents[path] = fileEventsCacheEntry{
		size:    info.Size(),
		modTime: info.ModTime(),
		events:  events,
		at:      now,
	}
	pruneFileEventsLocked(c.fileEvents, now)
	c.mu.Unlock()
	return events
}

// cachedEventLogFold returns the folded open items of one event log. An
// append-only file is folded incrementally: only the bytes written since the
// last request are read, because a hot session's log reaches several megabytes
// and re-folding it whole on every request was the remaining per-request cost
// (measured 2026-12-16: 10 hot files, 13.6 MB, re-read on each request).
//
// A file that shrank or was replaced falls back to a full fold; a failed read
// returns nil without caching, so a transient error cannot stick.
func (c *whoNeedsMeCaches) cachedEventLogFold(path string, now time.Time) []whoNeedsMeEvent {
	info, err := c.stat(path)
	if err != nil {
		return foldEventLogFile(path)
	}
	// The fold state (opened/closed maps, order slice) is shared with the cached
	// entry, so the whole read-fold-store runs under the lock: a concurrent
	// request must not mutate the same maps or append to the same order slice.
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.eventLogs[path]
	if ok && entry.info != nil && entry.info.Size() == info.Size() &&
		entry.info.ModTime().Equal(info.ModTime()) && os.SameFile(entry.info, info) {
		return entry.events
	}
	// Incremental append only when it is the SAME file (SameFile) that only grew
	// AND the overlap bytes before the cached offset are unchanged: a replaced
	// file (different inode) or an in-place truncate-then-regrow that reaches a
	// size >= the offset falls through to a full fold.
	if ok && entry.opened != nil && os.SameFile(entry.info, info) &&
		info.Size() >= entry.offset {
		overlap := len(entry.tail)
		start := entry.offset - int64(overlap)
		if start < 0 {
			start = 0
			overlap = int(entry.offset)
		}
		if content, readErr := c.readFrom(path, start); readErr == nil &&
			len(content) >= overlap && bytesEqual(content[:overlap], entry.tail) {
			data := content[overlap:]
			consumed := lastCompleteLineEnd(data)
			applyEventLogBytes(entry.opened, entry.closed, &entry.order, data[:consumed])
			entry.offset += int64(consumed)
			entry.tail = tailBytes(append(append([]byte{}, entry.tail...), data[:consumed]...))
			entry.info = info
			entry.events = eventsFromEventLogFold(entry.opened, entry.closed, entry.order)
			entry.at = now
			c.eventLogs[path] = entry
			return entry.events
		}
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	consumed := lastCompleteLineEnd(content)
	opened := map[string]whoNeedsMeEventLine{}
	closed := map[string]struct{}{}
	order := make([]string, 0)
	applyEventLogBytes(opened, closed, &order, content[:consumed])
	events := eventsFromEventLogFold(opened, closed, order)
	c.eventLogs[path] = eventLogFoldEntry{
		info:   info,
		offset: int64(consumed),
		tail:   tailBytes(content[:consumed]),
		opened: opened,
		closed: closed,
		order:  order,
		events: events,
		at:     now,
	}
	pruneEventLogsLocked(c.eventLogs, now)
	return events
}

// tailBytes keeps at most eventLogOverlapBytes bytes from the end of data.
func tailBytes(data []byte) []byte {
	if len(data) <= eventLogOverlapBytes {
		return append([]byte(nil), data...)
	}
	return append([]byte(nil), data[len(data)-eventLogOverlapBytes:]...)
}

// bytesEqual reports whether two byte slices hold the same bytes.
func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// readFileFrom reads a file's bytes from offset to the end.
func readFileFrom(path string, offset int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

// lastCompleteLineEnd is the index just past the last newline in data, or 0
// when the data carries no complete line yet (a partial tail is left for the
// next read rather than decoded mid-line).
func lastCompleteLineEnd(data []byte) int {
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] == '\n' {
			return i + 1
		}
	}
	return 0
}

// applyEventLogBytes folds complete event-log lines into the (last, order)
// state: the last record per item id wins, and an item id enters order once.
func applyEventLogBytes(
	opened map[string]whoNeedsMeEventLine,
	closed map[string]struct{},
	order *[]string,
	data []byte,
) {
	for _, raw := range strings.Split(string(data), "\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var line whoNeedsMeEventLine
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			continue
		}
		if line.ItemID == "" {
			continue
		}
		if line.Type == "open" {
			if _, seen := opened[line.ItemID]; !seen {
				*order = append(*order, line.ItemID)
			}
			opened[line.ItemID] = line
			// An idle record is answered by any close line (the script's
			// load_events), so a close is never cleared for one. A
			// question/permission gate keeps the LAST record's state, so a
			// re-asked gate (same deterministic item_id) stays open rather than
			// being permanently answered by an earlier close line.
			if line.Kind != "idle" {
				delete(closed, line.ItemID)
			}
			continue
		}
		closed[line.ItemID] = struct{}{}
	}
}

// eventsFromEventLogFold projects the folded state into its items; an item
// whose last record is a close is emitted with State "answered".
func eventsFromEventLogFold(
	opened map[string]whoNeedsMeEventLine,
	closed map[string]struct{},
	order []string,
) []whoNeedsMeEvent {
	out := make([]whoNeedsMeEvent, 0, len(order))
	for _, id := range order {
		line := opened[id]
		if line.Kind != "permission" && line.Kind != "question" && line.Kind != "idle" {
			continue
		}
		ev := eventFromLine(line)
		if _, wasClosed := closed[id]; wasClosed {
			ev.State = "answered"
		}
		out = append(out, ev)
	}
	return out
}

// pruneEventLogsLocked keeps the event-log fold cache bounded the same way.
func pruneEventLogsLocked(entries map[string]eventLogFoldEntry, now time.Time) {
	if len(entries) <= whoNeedsMeCacheMaxEntries {
		return
	}
	for path, entry := range entries {
		if now.Sub(entry.at) >= whoNeedsMeTurnCacheTTL {
			delete(entries, path)
		}
	}
	for len(entries) > whoNeedsMeCacheMaxEntries {
		oldestPath := ""
		var oldest time.Time
		for path, entry := range entries {
			if oldestPath == "" || entry.at.Before(oldest) {
				oldestPath, oldest = path, entry.at
			}
		}
		if oldestPath == "" {
			return
		}
		delete(entries, oldestPath)
	}
}

// pruneFileEventsLocked keeps the per-file fold cache bounded: expired entries
// first, then the oldest entries while the map is over the cap.
func pruneFileEventsLocked(entries map[string]fileEventsCacheEntry, now time.Time) {
	if len(entries) <= whoNeedsMeCacheMaxEntries {
		return
	}
	for path, entry := range entries {
		if now.Sub(entry.at) >= whoNeedsMeTurnCacheTTL {
			delete(entries, path)
		}
	}
	for len(entries) > whoNeedsMeCacheMaxEntries {
		oldestPath := ""
		var oldest time.Time
		for path, entry := range entries {
			if oldestPath == "" || entry.at.Before(oldest) {
				oldestPath, oldest = path, entry.at
			}
		}
		if oldestPath == "" {
			return
		}
		delete(entries, oldestPath)
	}
}

// prunePostedLocked keeps the posted-closer cache bounded the same way.
func prunePostedLocked(posted map[string]postedCacheEntry, now time.Time) {
	if len(posted) <= whoNeedsMeCacheMaxEntries {
		return
	}
	for id, entry := range posted {
		if now.Sub(entry.at) >= whoNeedsMeTurnCacheTTL {
			delete(posted, id)
		}
	}
	for len(posted) > whoNeedsMeCacheMaxEntries {
		oldestID := ""
		var oldest time.Time
		for id, entry := range posted {
			if oldestID == "" || entry.at.Before(oldest) {
				oldestID, oldest = id, entry.at
			}
		}
		if oldestID == "" {
			return
		}
		delete(posted, oldestID)
	}
}

// pruneTurnsLocked keeps the transcript cache bounded: it drops expired entries
// first, then the oldest entries while the map is over the cap.
func pruneTurnsLocked(turns map[string]turnCacheEntry, now time.Time) {
	if len(turns) <= whoNeedsMeCacheMaxEntries {
		return
	}
	for id, entry := range turns {
		if now.Sub(entry.at) >= whoNeedsMeTurnCacheTTL {
			delete(turns, id)
		}
	}
	for len(turns) > whoNeedsMeCacheMaxEntries {
		oldestID := ""
		var oldest time.Time
		for id, entry := range turns {
			if oldestID == "" || entry.at.Before(oldest) {
				oldestID, oldest = id, entry.at
			}
		}
		if oldestID == "" {
			return
		}
		delete(turns, oldestID)
	}
}
