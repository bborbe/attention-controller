// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

const (
	// transcriptPhraseExcerptLimit bounds the text a hit carries, in characters
	// rather than bytes so a multi-byte transcript cannot be cut mid-rune.
	transcriptPhraseExcerptLimit = 400

	// transcriptPhraseReadLimit bounds the bytes one cycle reads from one
	// transcript.
	//
	// ⚠️ The read is capped, not unbounded. The first scan after a start arms
	// every file at its current size, so the appended window is normally small —
	// but a transcript that grew while the watch was down, or one on a host that
	// just woke, arrives as one large read, and an unbounded io.ReadAll against a
	// 112 MiB GOMEMLIMIT is a heap spike this process does not survive. Whatever
	// does not fit stays unread: the offset advances only to the last COMPLETE
	// line, and the next cycle continues from there.
	transcriptPhraseReadLimit = 8 << 20

	// transcriptPhraseLineBufferSize is the confirm walk's read buffer. A line
	// shorter than this is visited in place, with no per-line allocation; a
	// longer one is accumulated in one reusable buffer.
	transcriptPhraseLineBufferSize = 64 * 1024

	// transcriptPhraseAssistantTypeMarker, transcriptPhraseUserTypeMarker,
	// transcriptPhraseToolResultMarker and transcriptPhraseTextBlockMarker are
	// the compact JSON tokens the confirm prefilter tests before decoding a
	// line. Transcripts are written as one compact JSON object per line, so a
	// top-level record type is always spelled without whitespace.
	transcriptPhraseAssistantTypeMarker = `"type":"assistant"`
	transcriptPhraseUserTypeMarker      = `"type":"user"`
	transcriptPhraseToolResultMarker    = `"type":"tool_result"`
	transcriptPhraseTextBlockMarker     = `"type":"text"`
)

// transcriptPhraseHandoverPattern matches the closer line that makes a later
// refusal meaningful: a `👤 You:` line whose own VALUE starts with an operator
// action verb.
//
// ⚠️ The value must START with the verb. A match anywhere in the turn is not
// enough, because a panel that merely *discusses* `you run:` lines — every
// status panel that quotes one — contains the string.
var transcriptPhraseHandoverPattern = regexp.MustCompile(
	`(?m)^\s*👤 You:[ \t]*(?:you run:|approve:)[ \t]*\S`,
)

// transcriptPhraseBareAffirmatives is the set an operator's answer must be to
// count as the bare affirmative a manager can refuse.
var transcriptPhraseBareAffirmatives = map[string]struct{}{
	"y": {}, "yes": {}, "ok": {}, "okay": {}, "yep": {}, "ja": {},
}

// TranscriptPhraseHit is one confirmed occurrence of a watched phrase.
//
// It is a struct rather than a formatted line because the two consumers want
// different things from it: the job needs the session and timestamp to build a
// card payload, and the hits log wants the one line the Python engine printed.
// String() renders that line, so both read the same value.
type TranscriptPhraseHit struct {
	// File is the transcript the occurrence was read from.
	File string
	// Session is the transcript's session id — its file name without `.jsonl`,
	// which is what the Python engine put in the HIT line.
	Session string
	// Timestamp is the record's own timestamp. It falls back to the injected
	// clock only when a record carries none, so a hit is never stamped with the
	// instant it was scanned while claiming to be the instant it happened.
	Timestamp string
	// Excerpt is the matched assistant text, whitespace-normalised and bounded.
	Excerpt string
}

// String renders the hit in the Python engine's line format —
// `HIT <session> <timestamp> :: <excerpt>` — so the hits log, the card payload
// and the log line stay byte-compatible with the job this replaces.
func (h TranscriptPhraseHit) String() string {
	return "HIT " + h.Session + " " + h.Timestamp + " :: " + h.Excerpt
}

// TranscriptPhraseHits is a collection of TranscriptPhraseHit.
type TranscriptPhraseHits []TranscriptPhraseHit

// TranscriptPhraseTailer scans a root of Claude Code transcripts for phrases,
// resuming from the byte offset each file was left at.
//
// It is an interface so a spec can drive the job without a transcript tree, and
// so the engine can be replaced without touching the job that reports its hits.
type TranscriptPhraseTailer interface {
	// Scan consumes every transcript under the tailer's root that grew since
	// the last call and returns the confirmed occurrences. A quiet scan returns
	// an empty slice and no error.
	Scan(ctx context.Context) (TranscriptPhraseHits, error)
}

// NewTranscriptPhraseTailer builds the tailer.
//
// ⚠️ The root and the state path are parameters rather than package constants
// so a spec can point the engine at a temp directory, and so the layout the
// Python job used — `~/.claude/projects` and a state file beside the hits log —
// is a caller's decision rather than something baked into the engine.
func NewTranscriptPhraseTailer(
	root string,
	statePath string,
	phrases []string,
	now libtime.CurrentDateTimeGetter,
) TranscriptPhraseTailer {
	phraseBytes := make([][]byte, len(phrases))
	for index, phrase := range phrases {
		phraseBytes[index] = []byte(phrase)
	}
	return &transcriptPhraseTailer{
		root:         root,
		statePath:    statePath,
		phrases:      phrases,
		phraseBytes:  phraseBytes,
		now:          now,
		confirmCache: map[string]transcriptConfirmCacheEntry{},
	}
}

type transcriptPhraseTailer struct {
	root        string
	statePath   string
	phrases     []string
	phraseBytes [][]byte
	now         libtime.CurrentDateTimeGetter

	// confirmMu guards confirmCache. The cache is per-process and survives
	// across scans: an appended window is confirmed by walking only the bytes
	// added since the last confirm, not the whole transcript from zero.
	confirmMu    sync.Mutex
	confirmCache map[string]transcriptConfirmCacheEntry

	// stateMu guards the in-memory copy of the watch state file and the stamp
	// it was read at, so a scan over an unchanged file re-reads no state.
	stateMu    sync.Mutex
	state      *transcriptPhraseWatchState
	stateStamp transcriptWatchStateStamp
}

// transcriptWatchStateStamp identifies the on-disk state file a cached state
// was read from: a rewrite by another process moves it and forces a re-read.
type transcriptWatchStateStamp struct {
	exists bool
	size   int64
	mtime  time.Time
}

// transcriptConfirmCacheEntry is where the last confirm left one transcript:
// the byte offset after the last complete line it walked, and the two-turn
// window as of that offset.
//
// ⚠️ It is valid only while the bytes before offset are unchanged. Transcripts
// are append-only and the stored offsets already rest on that assumption (a
// file shorter than its stored offset is re-read from zero), so an entry is
// discarded whenever the next window starts before its offset.
type transcriptConfirmCacheEntry struct {
	offset   int64
	progress transcriptConfirmProgress
}

// Scan is one pass over every transcript under the root.
//
// ⚠️ A file the state has never seen is ARMED AT ITS CURRENT SIZE, not read
// from zero. Transcripts are append-only, so "new occurrence" means bytes
// appended after arming; reading a pre-existing transcript in full would report
// every occurrence that predates the watch as if it had just happened. The
// Python job drew the same line, and it is what makes a first run quiet.
func (t *transcriptPhraseTailer) Scan(ctx context.Context) (TranscriptPhraseHits, error) {
	state, err := t.loadState(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "load transcript watch state failed")
	}
	targets, err := t.targets(ctx)
	if err != nil {
		return nil, err
	}
	for path, size := range targets {
		if _, found := state.Offsets[path]; found {
			continue
		}
		state.Offsets[path] = size
		state.dirty = true
	}

	// Sorted so a run's order is reproducible: the hit order follows the walk.
	paths := make([]string, 0, len(targets))
	for path := range targets {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	hits := TranscriptPhraseHits{}
	for _, path := range paths {
		fileHits, err := t.scanFile(ctx, path, targets[path], state)
		if err != nil {
			// Logged and skipped: one unreadable transcript costs that file's
			// window and nothing else, and taking the whole sweep down for it
			// would let one permission problem hide every other file's hits.
			glog.Warningf("scan transcript '%s' failed: %v", path, err)
			continue
		}
		hits = append(hits, fileHits...)
	}
	t.pruneConfirmCache(paths)

	// ⚠️ A scan that changed nothing does not rewrite the state file: the file
	// is multi-megabyte on a real transcript tree, and rewriting it every tick
	// re-encoded and re-wrote data that did not change.
	if state.dirty {
		if err := saveTranscriptPhraseWatchState(ctx, t.statePath, state); err != nil {
			// ⚠️ The in-memory state has advanced past what is on disk. Drop the
			// cache so the next scan reloads the persisted state and re-reads the
			// window, rather than serving an advance that was never persisted.
			t.forgetState()
			return nil, errors.Wrap(ctx, err, "save transcript watch state failed")
		}
		state.dirty = false
		t.rememberStateStamp()
	}
	return hits, nil
}

// forgetState drops the cached in-memory state so the next scan reloads it
// from disk, and drops the confirm cache with it: the confirm walk may have
// advanced past the persisted offsets, so the next confirm must rebuild the
// two-turn window from the persisted state and re-report any hit the failed
// save did not persist.
func (t *transcriptPhraseTailer) forgetState() {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	t.state = nil
	t.clearConfirmCache()
}

// clearConfirmCache drops every cached confirm position so the next confirm
// rebuilds the two-turn window from the persisted state.
func (t *transcriptPhraseTailer) clearConfirmCache() {
	t.confirmMu.Lock()
	defer t.confirmMu.Unlock()
	t.confirmCache = map[string]transcriptConfirmCacheEntry{}
}

// loadState returns the watch state, re-reading the state file only when its
// stamp moved since the cached copy was read.
func (t *transcriptPhraseTailer) loadState(
	ctx context.Context,
) (*transcriptPhraseWatchState, error) {
	stamp := t.stateFileStamp()
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	if t.state != nil && t.stateStamp == stamp {
		return t.state, nil
	}
	state, err := loadTranscriptPhraseWatchState(ctx, t.statePath)
	if err != nil {
		return nil, err
	}
	// The state was reloaded from disk (or never loaded): the confirm cache may
	// be ahead of the persisted offsets, so rebuild the confirm walks from the
	// persisted state rather than skipping the bytes it has not accounted for.
	t.clearConfirmCache()
	t.state = state
	t.stateStamp = stamp
	return state, nil
}

// rememberStateStamp records the stamp of the state file just written, so the
// next scan's loadState sees it unchanged.
func (t *transcriptPhraseTailer) rememberStateStamp() {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	t.stateStamp = t.stateFileStamp()
}

// stateFileStamp stats the state file for loadState's cache key.
func (t *transcriptPhraseTailer) stateFileStamp() transcriptWatchStateStamp {
	info, err := os.Stat(t.statePath)
	if err != nil {
		return transcriptWatchStateStamp{}
	}
	return transcriptWatchStateStamp{
		exists: true,
		size:   info.Size(),
		mtime:  info.ModTime(),
	}
}

// targets returns the transcripts to watch and their sizes: one level of
// session directory, one level of file.
//
// ⚠️ `*/*.jsonl` deliberately excludes `<session>/subagents/*.jsonl`, whose
// records echo their parent's reads and would report every occurrence twice.
//
// ⚠️ The sizes come from one bulk directory scan per session directory
// (`scanDirEntries`, getattrlistbulk on darwin) instead of a glob plus one stat
// per file: the live tree held 4,948 transcripts on 2026-12-25, and the
// per-file stats measured 1.23 s of a 400 s v0.181.3 profile (7.07 % of
// samples). A directory that cannot be read is logged and skipped — the
// fail-soft direction the glob took. A symlinked transcript falls back to one
// stat, because the bulk scan reports the LINK's length, not the target's.
func (t *transcriptPhraseTailer) targets(ctx context.Context) (map[string]int64, error) {
	dirs, err := os.ReadDir(t.root)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]int64{}, nil
		}
		return nil, errors.Wrapf(ctx, err, "read transcript root '%s' failed", t.root)
	}
	sizes := map[string]int64{}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t.addSessionDirTranscriptSizes(ctx, dir, sizes)
	}
	return sizes, nil
}

// addSessionDirTranscriptSizes adds one root child's transcripts to sizes when
// the child is a session directory. A symbolic link is followed once: a
// symlinked session directory is a session directory, a link to a file is not.
// os.ReadDir reports a symlink as neither IsDir nor a plain file.
func (t *transcriptPhraseTailer) addSessionDirTranscriptSizes(
	ctx context.Context,
	dir os.DirEntry,
	sizes map[string]int64,
) {
	dirPath := filepath.Join(t.root, dir.Name())
	if !dir.IsDir() {
		if dir.Type()&os.ModeSymlink == 0 {
			return
		}
		info, err := os.Stat(dirPath)
		if err != nil || !info.IsDir() {
			return
		}
	}
	t.addDirTranscriptSizes(ctx, dirPath, sizes)
}

// addDirTranscriptSizes adds dir's direct *.jsonl files and their sizes to
// sizes from one bulk directory scan. An unreadable directory is logged and
// skipped — the fail-soft direction the glob took. A symlinked transcript is
// stat-ed through: the bulk scan's size for a link is the link's own length
// (lstat), which would arm the transcript at the link length and then skip it
// forever (size <= offset).
func (t *transcriptPhraseTailer) addDirTranscriptSizes(
	ctx context.Context,
	dirPath string,
	sizes map[string]int64,
) {
	entries, err := scanDirEntries(ctx, dirPath)
	if err != nil {
		if !os.IsNotExist(err) {
			glog.Warningf("scan transcript dir '%s' failed: %v", dirPath, err)
		}
		return
	}
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".jsonl") {
			continue
		}
		path := filepath.Join(dirPath, entry.Name)
		if entry.sizeKnown && !entry.Symlink {
			sizes[path] = entry.Size
			continue
		}
		sizes[path] = transcriptSize(path)
	}
}

// scanFile consumes one transcript from its stored offset and returns the
// occurrences confirmed in the appended bytes. size is the transcript's size
// from the bulk directory scan targets took.
func (t *transcriptPhraseTailer) scanFile(
	ctx context.Context,
	path string,
	size int64,
	state *transcriptPhraseWatchState,
) (TranscriptPhraseHits, error) {
	start := state.Offsets[path]
	if size <= start {
		return nil, nil
	}
	raw, effectiveStart, err := readTranscriptFrom(ctx, path, start)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read transcript '%s' failed", path)
	}
	// A trailing partial line is dropped and picked up complete next cycle:
	// consuming half a JSON record would decode as malformed and lose the line.
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		if cut := bytes.LastIndexByte(raw, '\n'); cut >= 0 {
			raw = raw[:cut+1]
		} else {
			raw = nil
		}
	}
	state.Offsets[path] = effectiveStart + int64(len(raw))
	state.dirty = true
	if !t.containsPhrase(raw) {
		return nil, nil
	}
	hits, err := t.confirm(ctx, path, effectiveStart, state)
	if err != nil {
		// ⚠️ The offset goes BACK on a failed confirm. The scan above advanced it
		// before the confirm could fail, and a saved advance past an occurrence
		// that was never reported loses it for good — the offsets are the only
		// record of what has been consumed, so a failure has to leave them where
		// the unread bytes still are. `effectiveStart` rather than `start`: a
		// rotated file restarted the read at zero, and restoring a stale offset
		// above the file's size would skip that file for good.
		state.Offsets[path] = effectiveStart
		state.dirty = true
		return nil, err
	}
	return hits, nil
}

// confirm walks the transcript and returns the occurrences that carry all four
// discriminators, newest last.
//
// ⚠️ `minOffset` is load-bearing. The scan above only decides whether to look;
// this function then walks the file, so without the bound it would also
// re-report every occurrence that predates this run — the false positive the
// Python engine measured on its first armed run, from a session that merely
// quoted the phrase.
//
// The walk resumes from the offset and two-turn window the previous confirm
// left for this transcript, so an appended window costs only the bytes added
// since then. The first confirm for a transcript, and any confirm after the
// file shrank (or after a scan that restarted at zero), still walks from byte
// zero to rebuild the window.
//
// The four discriminators, all required:
//
//  1. the phrase sits in an assistant `text` block, never in a `tool_result` —
//     a session that READS a file quoting the phrase would otherwise hit;
//  2. the turn's PRECEDING assistant turn emitted a handover line;
//  3. the operator's turn between them is a bare affirmative;
//  4. that operator turn is the operator's own words, never a tool payload.
func (t *transcriptPhraseTailer) confirm(
	ctx context.Context,
	path string,
	minOffset int64,
	state *transcriptPhraseWatchState,
) (TranscriptPhraseHits, error) {
	session := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	startOffset, progress := t.confirmStart(path, minOffset)
	lastComplete := startOffset
	hits := TranscriptPhraseHits{}
	err := forEachTranscriptLine(ctx, path, startOffset, func(start int64, raw []byte) {
		// Only a line that can carry a watched phrase or change the two-turn
		// window is decoded: the bulk of a transcript is hook and API-request
		// records and tool-result payloads that no discriminator reads.
		if t.confirmLineNeedsDecode(raw) {
			if record, ok := decodeTranscriptRecord(raw); ok {
				hits = append(
					hits,
					t.confirmRecord(path, session, start, minOffset, record, progress, state)...,
				)
			}
		}
		// A trailing partial line is left for the next confirm: the cached
		// offset stops at the last complete line so the completed line is
		// walked whole rather than from its middle.
		if len(raw) > 0 && raw[len(raw)-1] == '\n' {
			lastComplete = start + int64(len(raw))
		}
	})
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "confirm transcript '%s' failed", path)
	}
	t.storeConfirmProgress(path, lastComplete, *progress)
	return hits, nil
}

// confirmStart returns the offset and two-turn window a confirm resumes from:
// the cached position when the transcript still holds at least that many bytes,
// otherwise the start of the file with an empty window.
//
// ⚠️ A cached offset AHEAD of the scan window's start (minOffset) is NOT a
// reason to restart: the scan reads the appended window and the confirm then
// walks the file to EOF, so a transcript that grew between those two reads
// leaves the confirm ahead of the next scan's start offset. Restarting from zero
// there re-walked the whole file on every confirm — a 1 GB transcript cost about
// a second per cycle. Transcripts are append-only, so the cached window stays
// valid unless the file shrank below the cached offset (or the scan itself
// restarted at zero, which is how a truncation surfaces).
func (t *transcriptPhraseTailer) confirmStart(
	path string,
	minOffset int64,
) (int64, *transcriptConfirmProgress) {
	progress := &transcriptConfirmProgress{}
	t.confirmMu.Lock()
	entry, found := t.confirmCache[path]
	t.confirmMu.Unlock()
	if !found || entry.offset <= 0 {
		return 0, progress
	}
	if minOffset == 0 || transcriptSize(path) < entry.offset {
		return 0, progress
	}
	resumed := entry.progress
	return entry.offset, &resumed
}

// storeConfirmProgress records where this confirm stopped walking.
func (t *transcriptPhraseTailer) storeConfirmProgress(
	path string,
	offset int64,
	progress transcriptConfirmProgress,
) {
	t.confirmMu.Lock()
	defer t.confirmMu.Unlock()
	if t.confirmCache == nil {
		t.confirmCache = map[string]transcriptConfirmCacheEntry{}
	}
	t.confirmCache[path] = transcriptConfirmCacheEntry{offset: offset, progress: progress}
}

// pruneConfirmCache drops entries for transcripts that are no longer targets,
// so a deleted session does not stay in the map for the process's lifetime.
func (t *transcriptPhraseTailer) pruneConfirmCache(targets []string) {
	t.confirmMu.Lock()
	defer t.confirmMu.Unlock()
	if len(t.confirmCache) == 0 {
		return
	}
	live := make(map[string]struct{}, len(targets))
	for _, path := range targets {
		live[path] = struct{}{}
	}
	for path := range t.confirmCache {
		if _, ok := live[path]; !ok {
			delete(t.confirmCache, path)
		}
	}
}

// transcriptConfirmProgress is the two-turn window the discriminators need: did
// the preceding assistant turn emit a handover, and was that handover answered
// with a bare affirmative.
type transcriptConfirmProgress struct {
	previousHandover bool
	pending          bool
}

// confirmRecord advances the window by one record and returns the occurrences
// that record confirms.
//
// The operator branch returns without touching previousHandover, exactly as the
// Python engine's `continue` does: the window is "the assistant turn before the
// operator's answer", and a user turn is the middle of it, not the end.
func (t *transcriptPhraseTailer) confirmRecord(
	path string,
	session string,
	start int64,
	minOffset int64,
	record transcriptRecord,
	progress *transcriptConfirmProgress,
	state *transcriptPhraseWatchState,
) TranscriptPhraseHits {
	if said, isOperator := transcriptOperatorText(record); isOperator {
		progress.pending = progress.previousHandover && transcriptIsBareAffirmative(said)
		return nil
	}
	blocks := transcriptAssistantTexts(record)
	if len(blocks) == 0 {
		return nil
	}
	hits := TranscriptPhraseHits{}
	if progress.pending {
		hits = t.matchingHits(
			path,
			session,
			transcriptHitTimestamp(record, t.now),
			start,
			minOffset,
			blocks,
			state,
		)
	}
	progress.previousHandover = transcriptEmitsHandover(blocks)
	return hits
}

// matchingHits returns the hits among one turn's text blocks, skipping the ones
// that predate the resume point or were already reported.
func (t *transcriptPhraseTailer) matchingHits(
	path string,
	session string,
	timestamp string,
	start int64,
	minOffset int64,
	blocks []string,
	state *transcriptPhraseWatchState,
) TranscriptPhraseHits {
	if start < minOffset {
		return nil
	}
	key := [2]string{path, timestamp}
	hits := TranscriptPhraseHits{}
	for _, text := range blocks {
		if !transcriptTextContainsPhrase(text, t.phrases) {
			continue
		}
		// One hit per turn: two matching blocks in one turn are one occurrence,
		// which is the Python engine's behaviour — it keys the emitted set on the
		// turn's timestamp, so the second block is dropped there too.
		if _, emitted := state.Emitted[key]; emitted {
			continue
		}
		state.Emitted[key] = struct{}{}
		state.dirty = true
		hits = append(hits, TranscriptPhraseHit{
			File:      path,
			Session:   session,
			Timestamp: timestamp,
			Excerpt:   transcriptExcerpt(text),
		})
	}
	return hits
}

// forEachTranscriptLine visits every line of a transcript starting at offset
// with its absolute byte offset.
//
// ⚠️ The reader's buffer is reused across lines: a line that fits in it is
// visited in place and costs no allocation, and only a line longer than the
// buffer is accumulated in one buffer that is reused for the next long line.
// The callback must not retain raw beyond the call — the next read overwrites
// it.
func forEachTranscriptLine(
	ctx context.Context,
	path string,
	offset int64,
	visit func(start int64, raw []byte),
) error {
	file, err := os.Open(path)
	if err != nil {
		return errors.Wrapf(ctx, err, "open transcript '%s' failed", path)
	}
	defer file.Close()
	if offset > 0 {
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return errors.Wrapf(ctx, err, "seek transcript '%s' failed", path)
		}
	}
	reader := bufio.NewReaderSize(file, transcriptPhraseLineBufferSize)
	position := offset
	var pending []byte
	for {
		raw, readErr := reader.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			// A line longer than the reader's buffer: accumulate its fragments
			// until the newline (or EOF) arrives.
			pending = append(pending, raw...)
			continue
		}
		if len(pending) > 0 {
			pending = append(pending, raw...)
			raw = pending
		}
		if len(raw) > 0 {
			visit(position, raw)
			position += int64(len(raw))
		}
		if len(pending) > 0 {
			pending = pending[:0]
		}
		if readErr == nil {
			continue
		}
		if readErr == io.EOF {
			return nil
		}
		return errors.Wrapf(ctx, readErr, "read transcript '%s' failed", path)
	}
}

// transcriptEmitsHandover reports whether any text block carries a handover
// line.
func transcriptEmitsHandover(blocks []string) bool {
	for _, text := range blocks {
		if transcriptPhraseHandoverPattern.MatchString(text) {
			return true
		}
	}
	return false
}

// transcriptRecord is the part of a transcript line this engine reads.
type transcriptRecord struct {
	Type      string             `json:"type"`
	Timestamp string             `json:"timestamp"`
	Message   *transcriptMessage `json:"message"`
}

type transcriptMessage struct {
	Content json.RawMessage `json:"content"`
}

type transcriptBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// decodeTranscriptRecord parses one transcript line, reporting false for a line
// that is blank or not a JSON object.
func decodeTranscriptRecord(raw []byte) (transcriptRecord, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return transcriptRecord{}, false
	}
	var record transcriptRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return transcriptRecord{}, false
	}
	return record, true
}

// transcriptAssistantTexts returns the text of each assistant `text` block.
// A `tool_use` block and every non-assistant record yield nothing, which is the
// first discriminator: a `tool_result` payload is not the manager speaking.
func transcriptAssistantTexts(record transcriptRecord) []string {
	if record.Type != "assistant" || record.Message == nil {
		return nil
	}
	blocks, ok := transcriptBlocks(record.Message.Content)
	if !ok {
		return nil
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return texts
}

// transcriptOperatorText returns the operator's own words in a user turn, and
// reports false for a turn whose content is a tool payload rather than text.
func transcriptOperatorText(record transcriptRecord) (string, bool) {
	if record.Type != "user" || record.Message == nil {
		return "", false
	}
	var text string
	if err := json.Unmarshal(record.Message.Content, &text); err == nil {
		return text, true
	}
	blocks, ok := transcriptBlocks(record.Message.Content)
	if !ok {
		return "", false
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	if len(texts) == 0 {
		return "", false
	}
	return strings.Join(texts, " "), true
}

// transcriptBlocks decodes a message's content list, reporting false when the
// content is a bare string rather than blocks.
func transcriptBlocks(raw json.RawMessage) ([]transcriptBlock, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var blocks []transcriptBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, false
	}
	return blocks, true
}

// transcriptIsBareAffirmative reports whether an operator turn is the bare
// affirmative a manager refuses.
func transcriptIsBareAffirmative(text string) bool {
	if text == "" {
		return false
	}
	normalised := strings.TrimRight(strings.ToLower(strings.TrimSpace(text)), ".!")
	_, found := transcriptPhraseBareAffirmatives[normalised]
	return found
}

// transcriptContainsPhrase reports whether any line of raw carries a phrase.
func (t *transcriptPhraseTailer) containsPhrase(raw []byte) bool {
	for _, phrase := range t.phraseBytes {
		if bytes.Contains(raw, phrase) {
			return true
		}
	}
	return false
}

// confirmLineNeedsDecode reports whether raw can carry a watched phrase or
// change the two-turn window confirm tracks, so the walk decodes only the
// lines that can matter.
//
// An assistant record is decoded only when it carries a `"type":"text"` block:
// transcriptAssistantTexts returns nothing for a record without one, so
// confirmRecord leaves the handover flag untouched and reports no hit — a
// tool_use-only assistant line (the bulk of a busy transcript) can change
// nothing. A user record is skipped when it is a tool_result payload, because
// transcriptOperatorText yields no operator text for one and neither branch of
// confirmRecord touches the window. Every other record type — hook records,
// API-request blobs, attachments — decodes to neither an assistant nor a user
// turn, so it is skipped unless it carries a phrase.
func (t *transcriptPhraseTailer) confirmLineNeedsDecode(raw []byte) bool {
	if t.containsPhrase(raw) {
		return true
	}
	hasTextBlock := bytes.Contains(raw, []byte(transcriptPhraseTextBlockMarker))
	if bytes.Contains(raw, []byte(transcriptPhraseAssistantTypeMarker)) {
		return hasTextBlock
	}
	if !bytes.Contains(raw, []byte(transcriptPhraseUserTypeMarker)) {
		return false
	}
	return !bytes.Contains(raw, []byte(transcriptPhraseToolResultMarker)) || hasTextBlock
}

// transcriptTextContainsPhrase reports whether text carries any phrase.
func transcriptTextContainsPhrase(text string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// transcriptHitTimestamp returns the record's own timestamp, or the injected
// clock's instant when the record carries none.
func transcriptHitTimestamp(
	record transcriptRecord,
	now libtime.CurrentDateTimeGetter,
) string {
	if record.Timestamp != "" {
		return record.Timestamp
	}
	return now.Now().Time().UTC().Format(time.RFC3339)
}

// transcriptExcerpt normalises the matched text to one line and bounds it.
func transcriptExcerpt(text string) string {
	normalised := strings.Join(strings.Fields(text), " ")
	runes := []rune(normalised)
	if len(runes) <= transcriptPhraseExcerptLimit {
		return normalised
	}
	return string(runes[:transcriptPhraseExcerptLimit])
}

// transcriptStat is the per-file stat seam so a spec can prove the scan reads
// its sizes from the bulk directory scan rather than one stat per transcript.
var transcriptStat = os.Stat

// transcriptSize returns a transcript's size, or 0 when it cannot be read —
// which arms it at the start rather than skipping it for good.
func transcriptSize(path string) int64 {
	info, err := transcriptStat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// readTranscriptFrom reads a transcript from offset up to EOF or
// transcriptPhraseReadLimit bytes, whichever comes first, and returns the
// effective start it read from.
//
// ⚠️ A file SHORTER than the stored offset was rotated or truncated. Seeking to
// a stale offset would read nothing and leave the offset above the size, so the
// `size <= offset` guard would skip that file forever — a silently frozen
// watch. Restarting at zero costs one re-read and the emitted set keeps the
// replay from re-reporting.
func readTranscriptFrom(
	ctx context.Context,
	path string,
	offset int64,
) ([]byte, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, offset, errors.Wrapf(ctx, err, "open transcript '%s' failed", path)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, offset, errors.Wrapf(ctx, err, "stat transcript '%s' failed", path)
	}
	if info.Size() < offset {
		offset = 0
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, errors.Wrapf(ctx, err, "seek transcript '%s' failed", path)
	}
	// ⚠️ A capped read, not io.ReadAll of the whole appended window. The caller
	// drops the trailing partial line, so the offset it advances by always lands on
	// a line boundary and the rest of the window is read next cycle.
	raw, err := io.ReadAll(io.LimitReader(file, transcriptPhraseReadLimit))
	if err != nil {
		return nil, offset, errors.Wrapf(ctx, err, "read transcript '%s' failed", path)
	}
	return raw, offset, nil
}

// transcriptPhraseWatchState is the resume state: the byte offset each
// transcript was left at, and the occurrences already reported.
//
// ⚠️ The emitted set must persist across runs, not merely within one: confirm
// re-reads the whole file whenever a candidate appears, so without it a later
// candidate would re-report every earlier occurrence alongside it.
type transcriptPhraseWatchState struct {
	Offsets map[string]int64
	Emitted map[[2]string]struct{}
	// dirty is set whenever a scan changes Offsets or Emitted, so a scan that
	// changed nothing does not rewrite the (multi-megabyte) state file.
	dirty bool
}

// transcriptPhraseWatchStateWire is the on-disk shape, byte-compatible with the
// file the Python engine wrote so an existing state file resumes rather than
// re-baselines.
type transcriptPhraseWatchStateWire struct {
	Offsets map[string]int64 `json:"offsets"`
	Emitted [][2]string      `json:"emitted"`
}

// transcriptWatchStateReadFile and transcriptWatchStateWriteFile are test seams
// so a spec can count state-file reads and writes.
var (
	transcriptWatchStateReadFile  = os.ReadFile
	transcriptWatchStateWriteFile = os.WriteFile
)

// loadTranscriptPhraseWatchState reads the state file, treating a missing or
// unparseable one as empty.
func loadTranscriptPhraseWatchState(
	ctx context.Context,
	path string,
) (*transcriptPhraseWatchState, error) {
	state := &transcriptPhraseWatchState{
		Offsets: map[string]int64{},
		Emitted: map[[2]string]struct{}{},
	}
	raw, err := transcriptWatchStateReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return state, nil
		}
		return nil, errors.Wrapf(ctx, err, "read state '%s' failed", path)
	}
	var wire transcriptPhraseWatchStateWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		// A torn state file re-baselines rather than stopping the watch: the
		// offsets are a resume aid, and losing them costs the window since the
		// last good save rather than reporting old history.
		glog.Warningf("reset unparseable transcript watch state '%s': %v", path, err)
		return state, nil
	}
	for path, offset := range wire.Offsets {
		state.Offsets[path] = offset
	}
	for _, key := range wire.Emitted {
		state.Emitted[key] = struct{}{}
	}
	return state, nil
}

// saveTranscriptPhraseWatchState writes the state atomically — a torn file would
// re-baseline and lose a window.
func saveTranscriptPhraseWatchState(
	ctx context.Context,
	path string,
	state *transcriptPhraseWatchState,
) error {
	wire := transcriptPhraseWatchStateWire{
		Offsets: make(map[string]int64, len(state.Offsets)),
		Emitted: make([][2]string, 0, len(state.Emitted)),
	}
	for file, offset := range state.Offsets {
		wire.Offsets[file] = offset
	}
	for key := range state.Emitted {
		wire.Emitted = append(wire.Emitted, key)
	}
	sort.Slice(wire.Emitted, func(i, j int) bool {
		if wire.Emitted[i][0] != wire.Emitted[j][0] {
			return wire.Emitted[i][0] < wire.Emitted[j][0]
		}
		return wire.Emitted[i][1] < wire.Emitted[j][1]
	})
	encoded, err := json.MarshalIndent(wire, "", " ")
	if err != nil {
		return errors.Wrapf(ctx, err, "encode state failed")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return errors.Wrapf(ctx, err, "create state dir for '%s' failed", path)
	}
	temporary := path + ".tmp"
	if err := transcriptWatchStateWriteFile(temporary, encoded, 0o600); err != nil {
		return errors.Wrapf(ctx, err, "write state '%s' failed", temporary)
	}
	if err := os.Rename(temporary, path); err != nil {
		return errors.Wrapf(ctx, err, "replace state '%s' failed", path)
	}
	return nil
}
