// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"io"
	"os"
	"sort"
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

// transcriptMessagesTailReader parses the complete lines appended to a transcript
// from offset on, returning the messages, the offset just past the last complete
// line, and whether the read finished. A trailing line without a newline is left
// for the next pass — the writer may still be appending to it — so its offset is
// not advanced past it. It is a `var` so a spec can pin the tail path.
var transcriptMessagesTailReader = readAssistantMessagesTail

// readAssistantMessagesTail parses the complete lines of a transcript from
// offset on, returning the messages, the offset just past the last complete
// line, and whether the read finished. A trailing line without a newline is left
// for the next pass — the writer may still be appending to it — so its offset is
// not advanced past it.
func readAssistantMessagesTail(
	ctx context.Context,
	fh *os.File,
	offset int64,
) ([]unforwardedTranscriptMessage, int64, bool) {
	if _, err := fh.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, false
	}
	messages := make([]unforwardedTranscriptMessage, 0, 8)
	reader := bufio.NewReader(fh)
	for {
		if err := checkCanceled(ctx); err != nil {
			return messages, offset, false
		}
		line, err := reader.ReadBytes('\n')
		if n := len(line); n > 0 && line[n-1] == '\n' {
			if msg, ok := parseAssistantMessageLine(line[:n-1]); ok {
				messages = append(messages, msg)
			}
			offset += int64(n)
		}
		if err != nil {
			if err == io.EOF {
				return messages, offset, true
			}
			return messages, offset, false
		}
	}
}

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

// transcriptAsk is one assistant message reduced to what the unforwarded-closers
// scan reads from it: its timestamp and the waiting ask its text owns (empty for
// every message that is not a waiting closer).
//
// ⚠️ The cache stores this rather than the message text on purpose. In the
// 2026-12-21 15:24 profile the 22 MB message-text cache could not hold the
// working set — 341 transcripts modified in the last hour total ~6.5 GB, avg
// ~19 MB — so every entry was evicted before the next 900 s scan and each pass
// re-parsed every transcript in full (UnforwardedClosersJob.Run 4.41 s = 43.45%
// of the 60 s profile). The scan only ever asks for waitingAsk(message), so an
// entry of (At, ask) is a few dozen bytes per message instead of the whole text.
type transcriptAsk struct {
	At  float64
	Ask string
}

// transcriptMessagesEntry is one cached transcript reading.
type transcriptMessagesEntry struct {
	key  transcriptMessagesKey
	asks []transcriptAsk
	// offset is the byte position just past the last complete line parsed, so a
	// grown transcript is parsed only from here on.
	offset int64
	// headHash and tailHash fingerprint the bytes before offset: the first
	// fileFingerprintPrefixSample bytes and the fileFingerprintTailSample bytes ending at
	// offset. A grown file whose fingerprint no longer matches was rewritten, not
	// appended to, and is re-read in full.
	headHash uint64
	tailHash uint64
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

// FinalAsk returns the waiting ask of the last assistant message of the
// transcript at or before at+1 (epoch seconds), or "" when none. It reads the
// file only when its `(size, mtime)` stamp differs from the one already cached.
//
// ⚠️ **Only a successful, complete read may populate the cache.** A read that
// fails to open, errors partway, is canceled, or finds the file changed under it
// returns its answer (usually "") and stores NOTHING, so the next pass retries.
// Caching a failed read would freeze a transient I/O error into a permanent
// empty answer — and an empty answer is exactly what this job reads as "nothing
// was lost", which is the one failure it exists to prevent.
func (c *transcriptMessagesCache) FinalAsk(
	ctx context.Context,
	path string,
	at float64,
) string {
	asks := c.asksFor(ctx, path)
	index := sort.Search(len(asks), func(i int) bool { return asks[i].At > at+1 })
	if index == 0 {
		return ""
	}
	return asks[index-1].Ask
}

// asksFor returns the cached (At, ask) readings of path, reading the file only
// when its `(size, mtime)` stamp differs from the one already cached.
func (c *transcriptMessagesCache) asksFor(
	ctx context.Context,
	path string,
) []transcriptAsk {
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
		asks := entry.asks
		c.mu.Unlock()
		return asks
	}
	prior := c.latestForPathLocked(path)
	c.mu.Unlock()
	if prior != nil && info.Size() > prior.key.size {
		if asks, ok := c.appendGrown(ctx, fh, info, key, prior); ok {
			return asks
		}
	}
	messages, complete := transcriptMessagesReader(ctx, fh)
	if !complete {
		return asksFromMessages(messages)
	}
	// The handle's own stat is the completeness test: a file that grew or shrank
	// while it was being read did not produce the reading this key names.
	after, err := fh.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return asksFromMessages(messages)
	}
	offset := completeLineOffset(fh, info.Size())
	head, tail, ok := fileFingerprint(fh, offset)
	if !ok {
		head, tail = 0, 0
	}
	asks := asksFromMessages(messages)
	c.store(ctx, key, asks, offset, head, tail)
	return asks
}

// appendGrown parses only the bytes added since the cached reading of the same
// transcript and merges them with it, so a growing transcript is not re-parsed
// in full on every scan pass. ok is false when the tail read did not finish or
// the cached prefix no longer matches the file; the caller then falls back to a
// full read. Only a successful tail read whose after-stat still names the key is
// stored.
func (c *transcriptMessagesCache) appendGrown(
	ctx context.Context,
	fh *os.File,
	info os.FileInfo,
	key transcriptMessagesKey,
	prior *transcriptMessagesEntry,
) ([]transcriptAsk, bool) {
	head, tail, ok := fileFingerprint(fh, prior.offset)
	if !ok || head != prior.headHash || tail != prior.tailHash {
		return nil, false
	}
	appended, end, complete := transcriptMessagesTailReader(ctx, fh, prior.offset)
	if !complete {
		return nil, false
	}
	asks := mergeTranscriptAsks(prior.asks, asksFromMessages(appended))
	after, err := fh.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return asks, true
	}
	newHead, newTail, ok := fileFingerprint(fh, end)
	if !ok {
		return asks, true
	}
	c.store(ctx, key, asks, end, newHead, newTail)
	return asks, true
}

// asksFromMessages reduces parsed messages to the (At, ask) pairs the scan
// reads, keeping message order (the caller sorts by At).
func asksFromMessages(messages []unforwardedTranscriptMessage) []transcriptAsk {
	if len(messages) == 0 {
		return nil
	}
	asks := make([]transcriptAsk, len(messages))
	for i, message := range messages {
		asks[i] = transcriptAsk{At: message.At, Ask: waitingAsk(message.Text)}
	}
	return asks
}

// fileFingerprintPrefixSample and fileFingerprintTailSample size the two windows the
// fingerprint hashes.
const (
	fileFingerprintPrefixSample = 4096
	fileFingerprintTailSample   = 64
)

// fileFingerprint hashes the first fileFingerprintPrefixSample bytes of the
// file and the fileFingerprintTailSample bytes ending at offset. A rewritten file
// changes at least one of them; an appended file changes neither.
func fileFingerprint(fh *os.File, offset int64) (uint64, uint64, bool) {
	if offset <= 0 {
		return 0, 0, true
	}
	headLen := offset
	if headLen > fileFingerprintPrefixSample {
		headLen = fileFingerprintPrefixSample
	}
	headBuf := make([]byte, headLen)
	if _, err := fh.ReadAt(headBuf, 0); err != nil {
		return 0, 0, false
	}
	tailLen := offset
	if tailLen > fileFingerprintTailSample {
		tailLen = fileFingerprintTailSample
	}
	tailBuf := make([]byte, tailLen)
	if _, err := fh.ReadAt(tailBuf, offset-tailLen); err != nil {
		return 0, 0, false
	}
	return hashFileBytes(headBuf), hashFileBytes(tailBuf), true
}

// hashFileBytes is FNV-1a over b.
func hashFileBytes(b []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, c := range b {
		h ^= uint64(c)
		h *= prime64
	}
	return h
}

// latestForPathLocked returns the cached reading of path, whatever its stamp.
// The caller holds c.mu.
func (c *transcriptMessagesCache) latestForPathLocked(
	path string,
) *transcriptMessagesEntry {
	for key, entry := range c.entries {
		if key.path == path {
			return entry
		}
	}
	return nil
}

// mergeTranscriptAsks merges the appended (At, ask) pairs into the cached ones,
// keeping the result sorted by timestamp. The cached slice is never mutated:
// callers may still hold it.
func mergeTranscriptAsks(
	prior []transcriptAsk,
	tail []transcriptAsk,
) []transcriptAsk {
	if len(tail) == 0 {
		return prior
	}
	sort.SliceStable(tail, func(i, j int) bool { return tail[i].At < tail[j].At })
	if len(prior) == 0 {
		return tail
	}
	out := make([]transcriptAsk, 0, len(prior)+len(tail))
	i, j := 0, 0
	for i < len(prior) && j < len(tail) {
		if prior[i].At <= tail[j].At {
			out = append(out, prior[i])
			i++
		} else {
			out = append(out, tail[j])
			j++
		}
	}
	out = append(out, prior[i:]...)
	out = append(out, tail[j:]...)
	return out
}

// completeLineOffset returns the byte position just past the last complete line
// (one ending in a newline). A trailing line without a newline is left out, so
// the next read parses it once it is complete instead of parsing half of it.
func completeLineOffset(fh *os.File, size int64) int64 {
	if size == 0 {
		return 0
	}
	last := make([]byte, 1)
	if _, err := fh.ReadAt(last, size-1); err != nil {
		return 0
	}
	if last[0] == '\n' {
		return size
	}
	const chunk = 64 << 10
	end := size
	for end > 0 {
		start := end - chunk
		if start < 0 {
			start = 0
		}
		buf := make([]byte, end-start)
		if _, err := fh.ReadAt(buf, start); err != nil {
			return 0
		}
		if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
			return start + int64(i) + 1
		}
		end = start
	}
	return 0
}

// store retains one reading, evicting the least recently used entries until it
// fits the budget. A reading larger than the whole budget is served but never
// retained: keeping it would evict everything else to hold one file.
func (c *transcriptMessagesCache) store(
	ctx context.Context,
	key transcriptMessagesKey,
	asks []transcriptAsk,
	offset int64,
	headHash, tailHash uint64,
) {
	bytes := transcriptMessagesBytes(asks)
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
	entry := &transcriptMessagesEntry{
		key:      key,
		asks:     asks,
		offset:   offset,
		headHash: headHash,
		tailHash: tailHash,
		bytes:    bytes,
		element:  element,
	}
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
func transcriptMessagesBytes(asks []transcriptAsk) int {
	total := 0
	for _, ask := range asks {
		total += len(ask.Ask) + transcriptMessagesEntryOverhead
	}
	return total
}
