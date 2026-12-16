// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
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
	// whoNeedsMeTaskCacheTTL bounds a cached task-status lookup and the cached
	// vault listing, both also keyed on the underlying directory/file mtime.
	whoNeedsMeTaskCacheTTL = 30 * time.Second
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

// taskCacheEntry is one cached task-status lookup.
type taskCacheEntry struct {
	path    string
	status  string
	size    int64
	modTime time.Time
	at      time.Time
}

// postedCacheEntry is one cached `<sid>.posted.json` closer lookup.
type postedCacheEntry struct {
	path    string
	size    int64
	modTime time.Time
	closer  string
	at      time.Time
}

// vaultCacheEntry is the cached vault listing under the Obsidian root.
type vaultCacheEntry struct {
	root    string
	rootMod time.Time
	list    []string
	valid   bool
	at      time.Time
}

// whoNeedsMeCaches holds the per-process lookups the who-needs-me read reuses
// across records and requests: the transcript-tail supersession verdict, the
// vault task status, and the vault directory listing.
//
// ⚠️ Every cache is bounded by age (TTL) AND keyed on the underlying file's
// size+mtime, so a changed transcript or task file is re-read immediately
// rather than waiting for the TTL to expire.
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
type eventLogFoldEntry struct {
	info   os.FileInfo
	offset int64
	last   map[string]whoNeedsMeEventLine
	order  []string
	events []whoNeedsMeEvent
	at     time.Time
}

type whoNeedsMeCaches struct {
	mu         sync.Mutex
	turns      map[string]turnCacheEntry
	tasks      map[string]taskCacheEntry
	posted     map[string]postedCacheEntry
	fileEvents map[string]fileEventsCacheEntry
	eventLogs  map[string]eventLogFoldEntry
	vaults     vaultCacheEntry
	readTurn   func(path string) ([]string, bool)
	listVaults func(root string) []string
	readFrom   func(path string, offset int64) ([]byte, error)
	stat       func(path string) (os.FileInfo, error)
}

// newWhoNeedsMeCaches creates the reader's caches over the real file system.
func newWhoNeedsMeCaches() *whoNeedsMeCaches {
	return &whoNeedsMeCaches{
		turns:      map[string]turnCacheEntry{},
		tasks:      map[string]taskCacheEntry{},
		posted:     map[string]postedCacheEntry{},
		fileEvents: map[string]fileEventsCacheEntry{},
		eventLogs:  map[string]eventLogFoldEntry{},
		readTurn:   readCloserTurnTail,
		readFrom:   readFileFrom,
		listVaults: func(root string) []string {
			return globFiles(root, "*")
		},
		stat: os.Stat,
	}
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

// taskStatusCached reads the `status:` of the vault task a closer links to,
// reusing the vault listing and a per-link cached status while the task file's
// size and mtime are unchanged.
func (c *whoNeedsMeCaches) taskStatusCached(text string, now time.Time) string {
	rel, ok := taskLinkRel(text)
	if !ok {
		return ""
	}
	if status, hit := c.cachedTask(rel, now); hit {
		return status
	}
	for _, vault := range c.vaultList(now) {
		info, err := c.stat(vault)
		if err != nil || !info.IsDir() {
			continue
		}
		path := filepath.Join(vault, rel+".md")
		// Stat BEFORE reading so the cached identity is the one the read saw; a
		// write between read and stat must not cache the old status under the
		// new identity.
		fileInfo, statErr := c.stat(path)
		status, found := readTaskStatus(path)
		if !found {
			continue
		}
		if statErr == nil {
			c.storeTask(rel, path, status, fileInfo, now)
		}
		return status
	}
	return ""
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

// cachedTask returns the cached status when the task file is unchanged and the
// entry is younger than the TTL.
func (c *whoNeedsMeCaches) cachedTask(rel string, now time.Time) (string, bool) {
	c.mu.Lock()
	entry, ok := c.tasks[rel]
	c.mu.Unlock()
	if !ok || now.Sub(entry.at) >= whoNeedsMeTaskCacheTTL {
		return "", false
	}
	info, err := c.stat(entry.path)
	if err != nil || info.Size() != entry.size || !info.ModTime().Equal(entry.modTime) {
		return "", false
	}
	return entry.status, true
}

// storeTask records one resolved task status keyed on the file identity taken
// before the read.
func (c *whoNeedsMeCaches) storeTask(
	rel, path, status string,
	info os.FileInfo,
	now time.Time,
) {
	c.mu.Lock()
	c.tasks[rel] = taskCacheEntry{
		path:    path,
		status:  status,
		size:    info.Size(),
		modTime: info.ModTime(),
		at:      now,
	}
	pruneTasksLocked(c.tasks, now)
	c.mu.Unlock()
}

// vaultList returns the directories under the Obsidian root, listing the root
// at most once per TTL while its own mtime is unchanged.
func (c *whoNeedsMeCaches) vaultList(now time.Time) []string {
	root := obsidianRoot()
	if root == "" {
		return nil
	}
	info, statErr := c.stat(root)
	c.mu.Lock()
	entry := c.vaults
	c.mu.Unlock()
	if entry.valid && entry.root == root && now.Sub(entry.at) < whoNeedsMeTaskCacheTTL &&
		statErr == nil && entry.rootMod.Equal(info.ModTime()) {
		return entry.list
	}
	var rootMod time.Time
	if statErr == nil {
		rootMod = info.ModTime()
	}
	list := c.listVaults(root)
	c.mu.Lock()
	c.vaults = vaultCacheEntry{root: root, rootMod: rootMod, list: list, valid: true, at: now}
	c.mu.Unlock()
	return list
}

// postedCloserCached returns the closer this session already posted a card for,
// or "" when there is none within the TTL. It reads `<sid>.posted.json` at most
// once per session while its size and mtime are unchanged and the entry is
// younger than the TTL. It fails open.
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
	c.mu.Lock()
	entry, ok := c.posted[sessionID]
	c.mu.Unlock()
	if ok && entry.path == path && entry.size == info.Size() &&
		entry.modTime.Equal(info.ModTime()) && now.Sub(entry.at) < whoNeedsMeTurnCacheTTL {
		return entry.closer
	}
	content, err := os.ReadFile(path)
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
	nowSeconds := float64(now.Unix())
	if !isFinite(rec.TS) || rec.TS > nowSeconds+60 ||
		nowSeconds-rec.TS > postedCloserTTL.Seconds() {
		return ""
	}
	closer := normalizeCloserText(rec.Closer)
	c.mu.Lock()
	c.posted[sessionID] = postedCacheEntry{
		path:    path,
		size:    info.Size(),
		modTime: info.ModTime(),
		closer:  closer,
		at:      now,
	}
	prunePostedLocked(c.posted, now)
	c.mu.Unlock()
	return closer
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
	// The fold state (last map, order slice) is shared with the cached entry, so
	// the whole read-fold-store runs under the lock: a concurrent request must
	// not mutate the same map or append to the same order slice.
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.eventLogs[path]
	if ok && entry.info != nil && entry.info.Size() == info.Size() &&
		entry.info.ModTime().Equal(info.ModTime()) && os.SameFile(entry.info, info) {
		return entry.events
	}
	// Incremental append only when it is the SAME file (SameFile) that only grew;
	// a replaced file (different inode, even when larger) falls through to a
	// full fold.
	if ok && entry.last != nil && os.SameFile(entry.info, info) && info.Size() >= entry.offset {
		if content, readErr := c.readFrom(path, entry.offset); readErr == nil {
			consumed := lastCompleteLineEnd(content)
			applyEventLogBytes(entry.last, &entry.order, content[:consumed])
			entry.offset += int64(consumed)
			entry.info = info
			entry.events = eventsFromEventLogFold(entry.last, entry.order)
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
	last := map[string]whoNeedsMeEventLine{}
	order := make([]string, 0)
	applyEventLogBytes(last, &order, content[:consumed])
	events := eventsFromEventLogFold(last, order)
	c.eventLogs[path] = eventLogFoldEntry{
		info:   info,
		offset: int64(consumed),
		last:   last,
		order:  order,
		events: events,
		at:     now,
	}
	pruneEventLogsLocked(c.eventLogs, now)
	return events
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
func applyEventLogBytes(last map[string]whoNeedsMeEventLine, order *[]string, data []byte) {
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
		if _, seen := last[line.ItemID]; !seen {
			*order = append(*order, line.ItemID)
		}
		last[line.ItemID] = line
	}
}

// eventsFromEventLogFold projects the folded state into its open items.
func eventsFromEventLogFold(
	last map[string]whoNeedsMeEventLine,
	order []string,
) []whoNeedsMeEvent {
	out := make([]whoNeedsMeEvent, 0, len(order))
	for _, id := range order {
		line := last[id]
		if line.Type != "open" {
			continue
		}
		if line.Kind != "permission" && line.Kind != "question" && line.Kind != "idle" {
			continue
		}
		out = append(out, eventFromLine(line))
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

// pruneTasksLocked keeps the task-status cache bounded the same way.
func pruneTasksLocked(tasks map[string]taskCacheEntry, now time.Time) {
	if len(tasks) <= whoNeedsMeCacheMaxEntries {
		return
	}
	for rel, entry := range tasks {
		if now.Sub(entry.at) >= whoNeedsMeTaskCacheTTL {
			delete(tasks, rel)
		}
	}
	for len(tasks) > whoNeedsMeCacheMaxEntries {
		oldestRel := ""
		var oldest time.Time
		for rel, entry := range tasks {
			if oldestRel == "" || entry.at.Before(oldest) {
				oldestRel, oldest = rel, entry.at
			}
		}
		if oldestRel == "" {
			return
		}
		delete(tasks, oldestRel)
	}
}
