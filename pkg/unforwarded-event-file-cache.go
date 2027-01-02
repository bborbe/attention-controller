// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
)

// unforwardedEventFileCacheBudget bounds the bytes the parsed event-record cache
// may retain.
//
// ⚠️ The scan reads every producer's `*.events.jsonl` — 4,340 files, 168 MB,
// 150,385 `open` rows — every 900 s, but only the rows inside the 24 h window
// (7,280 at 2026-12-21 17:30, ~6.5 MB of text) can ever produce a finding. The
// cache keeps just those, per file, keyed on the file's `(size, mtime)` stamp
// and the byte offset parsed so far, so an unchanged file costs a stat and a
// grown file parses only the appended lines.
const unforwardedEventFileCacheBudget = 24 << 20

// unforwardedEventRecord is one parsed `open` event row, reduced to the fields
// the scan reads. Decoding into this struct instead of a map[string]any skips
// the map and interface allocations the old per-line decode paid for 7,280 rows
// per scan.
type unforwardedEventRecord struct {
	Type       string             `json:"type"`
	Ts         unforwardedEventTs `json:"ts"`
	ItemID     string             `json:"item_id"`
	Kind       string             `json:"kind"`
	Event      string             `json:"event"`
	SessionID  string             `json:"session_id"`
	Transcript string             `json:"transcript"`
	Detail     string             `json:"detail"`
}

// unforwardedEventTs decodes a `ts` that is either a JSON number or a numeric
// string, matching asFloat's tolerance for the event writer's two shapes.
type unforwardedEventTs float64

// UnmarshalJSON implements json.Unmarshaler.
func (t *unforwardedEventTs) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if len(text) >= 2 && text[0] == '"' {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return err
		}
		*t = unforwardedEventTs(value)
		return nil
	}
	var value float64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*t = unforwardedEventTs(value)
	return nil
}

// parseUnforwardedEventLine parses one event-file line into its `open` record,
// reporting false for a non-open record or an unparseable line.
func parseUnforwardedEventLine(line []byte) (unforwardedEventRecord, bool) {
	if !bytes.Contains(line, []byte(`"open"`)) {
		return unforwardedEventRecord{}, false
	}
	var record unforwardedEventRecord
	if json.Unmarshal(line, &record) != nil {
		return unforwardedEventRecord{}, false
	}
	if record.Type != "open" {
		return unforwardedEventRecord{}, false
	}
	return record, true
}

// readUnforwardedEventTail parses the complete lines of an event file from
// offset on, returning the `open` records, the offset just past the last
// complete line, and whether the read finished. A trailing line without a
// newline is left for the next pass.
func readUnforwardedEventTail(
	ctx context.Context,
	fh *os.File,
	offset int64,
) ([]unforwardedEventRecord, int64, bool) {
	if _, err := fh.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, false
	}
	records := make([]unforwardedEventRecord, 0, 8)
	reader := bufio.NewReader(fh)
	for {
		if err := checkCanceled(ctx); err != nil {
			return records, offset, false
		}
		line, err := reader.ReadBytes('\n')
		if n := len(line); n > 0 && line[n-1] == '\n' {
			if record, ok := parseUnforwardedEventLine(line[:n-1]); ok {
				records = append(records, record)
			}
			offset += int64(n)
		}
		if err != nil {
			if err == io.EOF {
				return records, offset, true
			}
			return records, offset, false
		}
	}
}

// unforwardedEventFileEntry is one event file's cached in-window open records
// and the stamp they were parsed from.
type unforwardedEventFileEntry struct {
	path     string
	size     int64
	modTime  time.Time
	offset   int64
	headHash uint64
	tailHash uint64
	records  []unforwardedEventRecord
	bytes    int
	element  *list.Element
}

// unforwardedEventFileCache keeps each event file's in-window open records
// across scan passes.
type unforwardedEventFileCache struct {
	mu      sync.Mutex
	total   int
	entries map[string]*unforwardedEventFileEntry
	order   *list.List
}

// newUnforwardedEventFileCache builds an empty cache.
func newUnforwardedEventFileCache() *unforwardedEventFileCache {
	return &unforwardedEventFileCache{
		entries: map[string]*unforwardedEventFileEntry{},
		order:   list.New(),
	}
}

// unforwardedEventFileSnapshot is the cached state of one event file read under
// the lock; the records slice is never mutated by the cache after it is stored.
type unforwardedEventFileSnapshot struct {
	size     int64
	modTime  time.Time
	offset   int64
	headHash uint64
	tailHash uint64
	records  []unforwardedEventRecord
}

// lookup returns the cached snapshot of path and moves it to the front.
func (c *unforwardedEventFileCache) lookup(path string) (unforwardedEventFileSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[path]
	if !ok {
		return unforwardedEventFileSnapshot{}, false
	}
	c.order.MoveToFront(entry.element)
	return unforwardedEventFileSnapshot{
		size:     entry.size,
		modTime:  entry.modTime,
		offset:   entry.offset,
		headHash: entry.headHash,
		tailHash: entry.tailHash,
		records:  entry.records,
	}, true
}

// store retains path's records, replacing any previous entry for it and
// evicting the least recently used entries until the byte budget holds. A
// reading larger than the whole budget is not retained.
func (c *unforwardedEventFileCache) store(
	path string,
	size int64,
	modTime time.Time,
	offset int64,
	headHash, tailHash uint64,
	records []unforwardedEventRecord,
) {
	bytes := unforwardedEventRecordsBytes(records)
	if bytes > unforwardedEventFileCacheBudget {
		c.drop(path)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[path]; ok {
		c.total -= existing.bytes
		delete(c.entries, path)
		c.order.Remove(existing.element)
	}
	for c.total+bytes > unforwardedEventFileCacheBudget && c.order.Len() > 0 {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		entry, ok := oldest.Value.(*unforwardedEventFileEntry)
		if !ok {
			continue
		}
		c.total -= entry.bytes
		delete(c.entries, entry.path)
	}
	element := c.order.PushFront(nil)
	entry := &unforwardedEventFileEntry{
		path:     path,
		size:     size,
		modTime:  modTime,
		offset:   offset,
		headHash: headHash,
		tailHash: tailHash,
		records:  records,
		bytes:    bytes,
		element:  element,
	}
	element.Value = entry
	c.entries[path] = entry
	c.total += bytes
}

// drop removes path's entry, if any.
func (c *unforwardedEventFileCache) drop(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[path]
	if !ok {
		return
	}
	c.total -= entry.bytes
	delete(c.entries, path)
	c.order.Remove(entry.element)
}

// prune drops every entry whose path is not in seen, so a deleted event file
// does not stay cached forever.
func (c *unforwardedEventFileCache) prune(seen map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for path, entry := range c.entries {
		if seen[path] {
			continue
		}
		c.total -= entry.bytes
		delete(c.entries, path)
		c.order.Remove(entry.element)
	}
}

// unforwardedEventRecordsBytes is what one file's cached records cost on the
// heap.
func unforwardedEventRecordsBytes(records []unforwardedEventRecord) int {
	total := 0
	for i := range records {
		record := &records[i]
		total += len(record.ItemID) + len(record.Kind) + len(record.Event) +
			len(record.SessionID) + len(record.Transcript) + len(record.Detail) + 80
	}
	return total
}

// unforwardedEventFileRecords returns path's in-window open records, reading the
// file only when its `(size, mtime)` stamp differs from the cached one. A grown
// file is parsed only from the cached offset, after the cached prefix's
// fingerprint matches; a rewritten or shrunk file is re-read in full. Records
// older than since are dropped: the window's lower bound only moves forward, so
// they can never produce a finding again.
//
// ok is false when the read did not finish; the caller reports the scan error.
func (c *unforwardedEventFileCache) records(
	ctx context.Context,
	path string,
	fh *os.File,
	info os.FileInfo,
	since float64,
) ([]unforwardedEventRecord, bool) {
	prior, found := c.lookup(path)
	if found && prior.size == info.Size() && prior.modTime.Equal(info.ModTime()) {
		return c.reuse(path, prior, since), true
	}
	if found && info.Size() > prior.size && prior.offset > 0 {
		if records, ok := c.appendGrown(ctx, path, fh, info, prior, since); ok {
			return records, true
		}
	}
	return c.readFull(ctx, path, fh, info, since)
}

// reuse serves the cached records of an unchanged file, dropping any that the
// window has left behind.
func (c *unforwardedEventFileCache) reuse(
	path string,
	prior unforwardedEventFileSnapshot,
	since float64,
) []unforwardedEventRecord {
	records := pruneUnforwardedEvents(prior.records, since)
	if len(records) != len(prior.records) {
		c.store(
			path,
			prior.size,
			prior.modTime,
			prior.offset,
			prior.headHash,
			prior.tailHash,
			records,
		)
	}
	return records
}

// appendGrown parses only the lines appended since the cached reading when the
// cached prefix still matches the file. ok is false when the tail read did not
// finish or the prefix changed; the caller then re-reads the file in full.
func (c *unforwardedEventFileCache) appendGrown(
	ctx context.Context,
	path string,
	fh *os.File,
	info os.FileInfo,
	prior unforwardedEventFileSnapshot,
	since float64,
) ([]unforwardedEventRecord, bool) {
	head, tail, ok := fileFingerprint(fh, prior.offset)
	if !ok || head != prior.headHash || tail != prior.tailHash {
		return nil, false
	}
	appended, end, complete := readUnforwardedEventTail(ctx, fh, prior.offset)
	if !complete {
		return nil, false
	}
	records := pruneUnforwardedEvents(appendUnforwardedEvents(prior.records, appended), since)
	after, err := fh.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return records, true
	}
	newHead, newTail, ok := fileFingerprint(fh, end)
	if !ok {
		return records, true
	}
	c.store(path, info.Size(), info.ModTime(), end, newHead, newTail, records)
	return records, true
}

// readFull parses the whole file from the start and stores the result when the
// file did not change during the read.
func (c *unforwardedEventFileCache) readFull(
	ctx context.Context,
	path string,
	fh *os.File,
	info os.FileInfo,
	since float64,
) ([]unforwardedEventRecord, bool) {
	records, end, complete := readUnforwardedEventTail(ctx, fh, 0)
	if !complete {
		return nil, false
	}
	records = pruneUnforwardedEvents(records, since)
	after, err := fh.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return records, true
	}
	head, tail, ok := fileFingerprint(fh, end)
	if !ok {
		head, tail = 0, 0
	}
	c.store(path, info.Size(), info.ModTime(), end, head, tail, records)
	return records, true
}

// appendUnforwardedEvents returns a new slice with tail appended; the prior
// slice is never mutated.
func appendUnforwardedEvents(
	prior []unforwardedEventRecord,
	tail []unforwardedEventRecord,
) []unforwardedEventRecord {
	if len(tail) == 0 {
		return prior
	}
	out := make([]unforwardedEventRecord, 0, len(prior)+len(tail))
	out = append(out, prior...)
	out = append(out, tail...)
	return out
}

// pruneUnforwardedEvents drops records whose ts is older than since, returning
// the original slice when nothing is dropped.
func pruneUnforwardedEvents(
	records []unforwardedEventRecord,
	since float64,
) []unforwardedEventRecord {
	kept := make([]unforwardedEventRecord, 0, len(records))
	for i := range records {
		if float64(records[i].Ts) < since {
			continue
		}
		kept = append(kept, records[i])
	}
	if len(kept) == len(records) {
		return records
	}
	return kept
}

// scanError wraps a failed event-file read.
func scanError(ctx context.Context, path string, err error) error {
	return errors.Wrapf(ctx, err, "read attention events %s", path)
}
