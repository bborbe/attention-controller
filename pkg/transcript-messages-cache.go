// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"container/list"
	"context"
	"os"
	"sync"
	"time"
)

// transcriptMessagesCacheBudget is the total bytes the cache may retain.
//
// ⚠️ It bounds BYTES rather than entries, for the reason the history page cache
// records: a row count says nothing about how much text those rows hold. A
// transcript's assistant messages are the decoded form here — one string per
// message — so the budget is measured on the text it keeps.
//
// ⚠️ 22 MB — a fraction of GOMEMLIMIT, not a flat value chosen for comfort. The
// live `GOMEMLIMIT` is **128 MiB** (read from the running process's own
// environment, 2026-12-12), and this is **≈ 17 %** of it. The ratio is the whole
// point: the completed precedent — the history page cache — reached a GC share
// under 20 % at 64 MiB against a 384 MiB limit, also ≈ 17 %. A budget that
// ignores the limit is what let that cache outgrow its own ceiling once already,
// and the transcript cache sits in the same live set the collector is measuring.
//
// ⚠️ It still bounds BYTES rather than entries: a row count says nothing about
// how much text those rows hold. A transcript's assistant messages are the
// decoded form here — one string per message — so the budget is measured on the
// text it keeps. The cautionary case is the sweep gate's fold cache, which
// retained 214 MB and pinned `heap_inuse` above `next_gc`; this cache holds one
// entry per transcript and the unforwarded-closers window is 900 s, so only
// transcripts with activity in that window are ever read. It is a `var` only so
// a spec can lower it — the bound is the cache's whole contract, and a spec that
// had to build 22 MB to exercise it would not run.
var transcriptMessagesCacheBudget = 22 << 20

// transcriptMessagesEntryOverhead is what one cached message costs beyond its
// text: the struct's two fields and its place in the backing array.
const transcriptMessagesEntryOverhead = 24

// transcriptMessagesReader is the read the cache retains. It is a `var` so a spec
// can substitute a failing or partial read and pin that neither is cached — the
// production value is the real parser, and the cache stores nothing it did not
// report as complete.
var transcriptMessagesReader = readAssistantMessagesFrom

// transcriptMessagesKey identifies one reading of one transcript file.
//
// ⚠️ The stamp IS the invalidation rule, not a heuristic. A transcript is
// append-only, so a file whose size and mtime are unchanged cannot have gained
// or lost a line: serving the cached messages for it is exactly what a re-read
// would return. A file that grew is a different key, misses, and is re-read —
// which is what the scan depends on, since the assistant message it looks for
// is usually in the newest lines.
type transcriptMessagesKey struct {
	path    string
	size    int64
	modTime time.Time
}

// transcriptMessagesEntry is one cached transcript reading.
type transcriptMessagesEntry struct {
	key      transcriptMessagesKey
	messages []unforwardedTranscriptMessage
	bytes    int
	element  *list.Element
}

// transcriptMessagesCache serves a transcript's assistant messages across scan
// passes instead of re-reading the file on every one.
//
// ⚠️ It exists because `readAssistantMessages` re-scanned whole transcripts on
// every pass, and the comment it replaces said the quiet part out loud: "A
// transcript is JSONL and grows after the fact, so it is read once per scan
// rather than cached across cycles." The unforwarded-closers scan runs every
// 900 s, so a transcript that has not changed between two passes was re-parsed
// in full to answer a question whose answer had not changed.
//
// ⚠️ **The cached slice is shared, never copied.** Every caller reads it with
// `sort.Search` and returns a string; none appends or re-sorts. Copying on every
// hit would restore the allocation this exists to remove.
//
// ⚠️ **A stale entry for the same path is dropped on store.** A transcript that
// grew leaves its old stamp behind; keeping it would let the cache hold two
// generations of one file and evict a different file's live entry instead.
type transcriptMessagesCache struct {
	mu      sync.Mutex
	total   int
	entries map[transcriptMessagesKey]*transcriptMessagesEntry
	order   *list.List
}

// newTranscriptMessagesCache builds an empty cache.
func newTranscriptMessagesCache() *transcriptMessagesCache {
	return &transcriptMessagesCache{
		entries: make(map[transcriptMessagesKey]*transcriptMessagesEntry),
		order:   list.New(),
	}
}

// Messages returns a transcript's assistant messages, reading the file only when
// its `(size, mtime)` stamp differs from the one already cached.
//
// ⚠️ **Only a successful, complete read may populate the cache.** A read that
// fails to open, errors partway, is canceled, or finds the file changed under it
// returns its messages (usually none) and stores NOTHING, so the next pass
// retries. Caching a failed read would freeze a transient I/O error into a
// permanent empty answer — and an empty answer is exactly what this job reads as
// "nothing was lost", which is the one failure it exists to prevent.
func (c *transcriptMessagesCache) Messages(
	ctx context.Context,
	path string,
) []unforwardedTranscriptMessage {
	fh, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer fh.Close()
	info, err := fh.Stat()
	if err != nil {
		return nil
	}
	if err := checkCanceled(ctx); err != nil {
		return nil
	}
	key := transcriptMessagesKey{path: path, size: info.Size(), modTime: info.ModTime()}
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		c.order.MoveToFront(entry.element)
		messages := entry.messages
		c.mu.Unlock()
		return messages
	}
	c.mu.Unlock()
	messages, complete := transcriptMessagesReader(ctx, fh)
	if !complete {
		return messages
	}
	// The handle's own stat is the completeness test: a file that grew or shrank
	// while it was being read did not produce the reading this key names.
	after, err := fh.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return messages
	}
	c.store(ctx, key, messages)
	return messages
}

// store retains one reading, evicting the least recently used entries until it
// fits the budget. A reading larger than the whole budget is served but never
// retained: keeping it would evict everything else to hold one file.
func (c *transcriptMessagesCache) store(
	ctx context.Context,
	key transcriptMessagesKey,
	messages []unforwardedTranscriptMessage,
) {
	bytes := transcriptMessagesBytes(messages)
	if bytes > transcriptMessagesCacheBudget {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[key]; ok {
		c.order.MoveToFront(existing.element)
		return
	}
	c.dropOlderGenerations(ctx, key.path)
	for c.total+bytes > transcriptMessagesCacheBudget {
		if err := checkCanceled(ctx); err != nil {
			return
		}
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		entry, ok := oldest.Value.(*transcriptMessagesEntry)
		if !ok {
			c.order.Remove(oldest)
			continue
		}
		c.remove(entry)
	}
	element := c.order.PushFront(nil)
	entry := &transcriptMessagesEntry{key: key, messages: messages, bytes: bytes, element: element}
	element.Value = entry
	c.entries[key] = entry
	c.total += bytes
}

// dropOlderGenerations removes every cached reading of `path` whose stamp is not
// the one being stored. A grown transcript supersedes its own earlier reading.
func (c *transcriptMessagesCache) dropOlderGenerations(ctx context.Context, path string) {
	for key, entry := range c.entries {
		if checkCanceled(ctx) != nil {
			return
		}
		if key.path == path {
			c.remove(entry)
		}
	}
}

// remove drops one entry from both the map and the recency list.
func (c *transcriptMessagesCache) remove(entry *transcriptMessagesEntry) {
	delete(c.entries, entry.key)
	c.order.Remove(entry.element)
	c.total -= entry.bytes
}

// transcriptMessagesBytes is what one reading costs on the heap.
func transcriptMessagesBytes(messages []unforwardedTranscriptMessage) int {
	total := 0
	for _, message := range messages {
		total += len(message.Text) + transcriptMessagesEntryOverhead
	}
	return total
}
