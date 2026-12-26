// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

const (
	// ContextCrossingTokens is the absolute token count at which a live session
	// is cued to compact.
	//
	// ⚠️ Absolute tokens, never a percentage: a 200k-window session at 90 % is
	// 180k and must raise nothing, while a 1M-window session at 50 % is 500k and
	// must. A percentage threshold would cue exactly the sessions that need it
	// least.
	ContextCrossingTokens = 500000

	// ContextCrossingInterval is how often the crossing scan runs. The
	// statusline publishes on percentage movement, so a minute is comfortably
	// inside the window in which a crossing is still actionable.
	ContextCrossingInterval = 60 * time.Second
)

// ContextCrossingRecord is one statusline context-state reading.
type ContextCrossingRecord struct {
	// SessionID is the session the reading belongs to.
	SessionID string
	// Name is the session's display name, falling back to the id's first
	// eight characters.
	Name string
	// Tokens is the measured total input tokens.
	Tokens int
}

// ContextCrossingSink starts and cancels the automatic compaction of a
// crossing session.
type ContextCrossingSink interface {
	// Raise starts the automatic compaction for one crossing.
	Raise(ctx context.Context, record ContextCrossingRecord) error
	// Rearm cancels a pending automatic compaction when the crossing ended.
	Rearm(ctx context.Context, sessionID string) error
}

// ContextCrossingJob cues a live session that has crossed the context
// threshold.
//
// It is the in-process replacement for the Python watcher's
// `scan_context_crossings` backstop. A crossing now starts the compact job's
// automatic compaction instead of pushing a `compact:<sid>` operator card.
type ContextCrossingJob interface {
	// Run scans until the context is cancelled.
	Run(ctx context.Context) error

	// ScanOnce runs one pass. It is a seam so a spec can drive a pass
	// deterministically instead of racing a ticker.
	ScanOnce(ctx context.Context) error
}

// NewContextCrossingJob creates the crossing job over the statusline state
// directory.
//
// bookPath is where the crossing book is persisted. It is required for the
// one-card-per-crossing guarantee to survive a process restart: the controller
// restarts on every deploy, and an in-memory book would mint one fresh card per
// live crossing at each restart. An empty path makes the book memory-only,
// which is the test seam.
func NewContextCrossingJob(
	contextDir string,
	sink ContextCrossingSink,
	liveness SessionLivenessChecker,
	threshold int,
	interval time.Duration,
	bookPath string,
) ContextCrossingJob {
	return &contextCrossingJob{
		contextDir: contextDir,
		sink:       sink,
		liveness:   liveness,
		threshold:  threshold,
		interval:   interval,
		book:       newContextCrossingBook(bookPath),
		readings:   map[string]contextCrossingReading{},
	}
}

// contextCrossingReading is one cached decode of a statusline state file,
// keyed by the file's size and modification time so an unchanged file is not
// re-read on every tick.
type contextCrossingReading struct {
	size    int64
	modTime time.Time
	record  ContextCrossingRecord
	ok      bool
}

type contextCrossingJob struct {
	contextDir string
	sink       ContextCrossingSink
	liveness   SessionLivenessChecker
	threshold  int
	interval   time.Duration
	// book remembers which sessions have been cued for their current crossing.
	// It is the guard the card itself cannot be: an `ack` card is closed by its
	// own acknowledgement, so every card-anchored guard sees "never raised" on
	// the next tick.
	book *contextCrossingBook
	// readings caches each state file's decoded reading by (size, mtime): the
	// context dir holds ~6k *.json files (49 MB), and reading all of them every
	// 60 s tick measured 1.44 s in the 2026-12-21 20:58 profile (27.62% of the
	// window). The scan still stats every entry (one bulk directory scan); only
	// a changed file is re-read.
	readings map[string]contextCrossingReading
}

// Run scans until the context is cancelled.
func (j *contextCrossingJob) Run(ctx context.Context) error {
	if j.interval <= 0 {
		return errors.Errorf(ctx, "context crossing interval must be positive")
	}
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("context crossing stopped")
			return nil
		case <-ticker.C:
			if err := j.ScanOnce(ctx); err != nil {
				glog.Warningf("job=attention-watcher action=crossing_error error=%v", err)
			}
		}
	}
}

// ScanOnce cues every live session that has crossed the threshold, once per
// crossing.
//
// ⚠️ The book is what makes "once" true, and the ordering below is the whole
// rule:
//
//   - a sub-threshold reading ENDS the crossing and re-arms the session;
//   - a reading that could not be decoded (a zero, a missing field) is not a
//     measurement and changes nothing — re-arming on it would mint a second
//     card for a crossing that never ended;
//   - a session that is not live is SKIPPED and keeps its entry — liveness is
//     not a crossing boundary, and clearing on it re-mints at an unchanged
//     token count;
//   - a live session at or above the threshold is raised only when the book
//     does not already hold it.
func (j *contextCrossingJob) ScanOnce(ctx context.Context) error {
	if j.contextDir == "" || j.threshold <= 0 {
		return nil
	}
	if !j.book.loaded {
		if err := j.book.load(ctx); err != nil {
			return errors.Wrap(ctx, err, "load crossing book failed")
		}
	}
	entries, err := contextStateEntries(ctx, j.contextDir)
	if err != nil {
		return errors.Wrap(ctx, err, "list context state failed")
	}
	raised := 0
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil
		}
		seen[entry.Name] = struct{}{}
		record, ok := j.reading(ctx, entry)
		if !ok {
			continue
		}
		didRaise, err := j.scanRecord(ctx, record)
		if err != nil {
			return err
		}
		if didRaise {
			raised++
		}
	}
	// Drop cached readings for files that vanished, so the map cannot grow with
	// every session ever seen.
	for name := range j.readings {
		if _, ok := seen[name]; !ok {
			delete(j.readings, name)
		}
	}
	if raised > 0 {
		glog.Infof(
			"job=attention-watcher action=crossing files=%d raised=%d",
			len(entries),
			raised,
		)
	}
	return nil
}

// reading returns the decoded reading for one state file, re-reading it only
// when its size or modification time changed since the previous tick. A file
// that fails to decode is cached too, so an unchanged invalid file is not
// re-read on every tick either.
func (j *contextCrossingJob) reading(
	ctx context.Context,
	entry dirScanEntry,
) (ContextCrossingRecord, bool) {
	if cached, ok := j.readings[entry.Name]; ok &&
		cached.size == entry.Size && cached.modTime.Equal(entry.ModTime) {
		return cached.record, cached.ok
	}
	record, ok := readContextCrossing(ctx, j.contextDir, entry.Name)
	j.readings[entry.Name] = contextCrossingReading{
		size:    entry.Size,
		modTime: entry.ModTime,
		record:  record,
		ok:      ok,
	}
	return record, ok
}

// scanRecord applies the crossing rule to one decoded reading, reporting whether
// it raised a card.
//
// ⚠️ EXACTLY ONE branch re-arms the book: a real sub-threshold reading. A
// session that is merely not live is skipped and its entry KEPT, because
// liveness is not a crossing boundary and treating it as one re-mints.
// Measured 2026-11-20 on the live store, the first 24 h after v0.103.3: session
// `e9cdf8e6` sat at an unchanged 602 170 tokens and raised SIX cards
// (23:42, 00:36, 01:38, 02:19, 06:08, 14:02) — the state file never dropped
// below the threshold, so every re-arm came from a liveness blip on a dead
// session. The book entry survives a blip; only a measured drop ends a crossing.
func (j *contextCrossingJob) scanRecord(
	ctx context.Context,
	record ContextCrossingRecord,
) (bool, error) {
	// The crossing ended: the next one raises a fresh card.
	if record.Tokens < j.threshold {
		return false, j.rearm(ctx, record.SessionID)
	}
	// ⚠️ The file proves nothing about liveness. An idle session stops writing
	// and its last value stays on disk indefinitely — measured 2026-09-25, 83
	// files sat at or above the threshold while only 2 of their sessions were
	// alive. Pushing on file presence alone would raise 81 cards for sessions
	// that cannot be compacted at all.
	//
	// ⚠️ It returns WITHOUT clearing the book. Clearing here was the defect the
	// post-deploy measurement found: a dead session whose registry row flickers
	// back gets a fresh card on every flicker, at an unchanged token count.
	if !j.liveness.IsLive(ctx, record.SessionID) {
		return false, nil
	}
	if j.book.raised(record.SessionID) {
		return false, nil
	}
	if err := j.sink.Raise(ctx, record); err != nil {
		return false, errors.Wrapf(ctx, err, "raise %s failed", record.SessionID)
	}
	// ⚠️ Marked only AFTER the raise succeeded: a failed push must be retried on
	// the next tick, not suppressed by a book that says the session was already
	// cued.
	if err := j.book.mark(ctx, record); err != nil {
		return false, errors.Wrapf(ctx, err, "record crossing for %s failed", record.SessionID)
	}
	glog.V(2).Infof(
		"job=attention-watcher action=crossing session=%s tokens=%d",
		record.SessionID,
		record.Tokens,
	)
	return true, nil
}

// rearm clears the session's book entry so its next crossing starts a fresh
// compaction, and cancels any pending automatic compaction for this crossing.
func (j *contextCrossingJob) rearm(ctx context.Context, sessionID string) error {
	if err := j.sink.Rearm(ctx, sessionID); err != nil {
		return errors.Wrapf(ctx, err, "cancel compaction for %s failed", sessionID)
	}
	if err := j.book.clear(ctx, sessionID); err != nil {
		return errors.Wrapf(ctx, err, "re-arm %s failed", sessionID)
	}
	return nil
}

// readContextCrossing decodes one statusline state file.
//
// A ZERO IS NOT A MEASUREMENT: the statusline publishes the harness's own
// `total_input_tokens`, so a zero means "nothing measured yet", not "a context
// of no tokens". Every zero observed in the fleet was followed by a high value,
// never by a low one, so reading a zero as a drop would close a crossing that
// never changed and the next push would land as a second row.
func readContextCrossing(
	ctx context.Context,
	dir string,
	name string,
) (ContextCrossingRecord, bool) {
	content, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ContextCrossingRecord{}, false
	}
	var raw struct {
		SessionID        string   `json:"session_id"`
		SessionName      string   `json:"session_name"`
		TotalInputTokens *float64 `json:"total_input_tokens"`
	}
	if err := json.Unmarshal(content, &raw); err != nil {
		return ContextCrossingRecord{}, false
	}
	if raw.SessionID == "" || raw.TotalInputTokens == nil {
		return ContextCrossingRecord{}, false
	}
	if *raw.TotalInputTokens <= 0 {
		return ContextCrossingRecord{}, false
	}
	name2 := raw.SessionName
	if name2 == "" {
		name2 = shortSessionID(raw.SessionID)
	}
	_ = ctx
	return ContextCrossingRecord{
		SessionID: raw.SessionID,
		Name:      name2,
		Tokens:    int(*raw.TotalInputTokens),
	}, true
}

// contextStateEntries lists the statusline state files beneath dir with their
// size and modification time in one bulk directory scan, so the unchanged-file
// cache can skip a file without opening it.
func contextStateEntries(ctx context.Context, dir string) ([]dirScanEntry, error) {
	entries, err := scanDirEntries(ctx, dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]dirScanEntry, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".json") {
			continue
		}
		out = append(out, entry)
	}
	return out, nil
}

// shortSessionID returns the first eight characters of a session id.
func shortSessionID(sessionID string) string {
	if len(sessionID) <= 8 {
		return sessionID
	}
	return sessionID[:8]
}

// Compile-time guard: the job must satisfy its own interface.
var _ ContextCrossingJob = (*contextCrossingJob)(nil)
