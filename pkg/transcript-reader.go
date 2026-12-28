// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// transcriptReaderTailBytes is the tail a delivery check reads when it has no
// byte offset to start from. The submit check normally scans from the offset
// recorded at typing time (see Offset), so this is the fallback for a marker
// written before that offset existed — NOT the working window.
//
// ⚠️ Measured 2026-10-18: the Fleet Manager's transcript was 675 MB, so a fixed
// tail would have read the wrong hour and reported every delivery as missing.
const transcriptReaderTailBytes = 262144

// transcriptReaderScanMaxBytes caps how much one delivery check reads, so a
// marker whose offset went stale (compaction rewrites the transcript) cannot
// turn a retry into a multi-hundred-megabyte read on the one path that must
// stay responsive.
const transcriptReaderScanMaxBytes = 16777216

// transcriptReaderBackupBytes is how far BEFORE a recorded offset the scan
// starts, so a record split across the mark is read whole rather than discarded
// as a partial.
const transcriptReaderBackupBytes = 4096

// transcriptReaderTurnEndTailBytes is how much of the transcript tail the
// turn-end check reads. Transcripts reach hundreds of MB; the turn-end records
// are a few hundred bytes and always last, so the tail is enough.
const transcriptReaderTurnEndTailBytes = 64 * 1024

// transcriptNegativeCacheMaxLines bounds the absent-line proofs kept for ONE
// transcript path. The hot path carries one card per pane, so the working set
// is a handful; the cap only stops a long-lived path accumulating every line it
// was ever asked about.
const transcriptNegativeCacheMaxLines = 64

// transcriptTurnEndSubtypes are the records the harness appends when a turn
// ENDS. A permission gate holds its turn open, so a turn-end as the session's
// last record proves every gate that turn raised is already closed.
var transcriptTurnEndSubtypes = map[string]struct{}{
	"stop_hook_summary": {},
	"turn_duration":     {},
}

// TranscriptReader reads the delivery-side facts out of a session's Claude
// transcript: whether a typed line actually arrived, and whether the session
// has moved past the gate.
//
// ⚠️ It exists because the COMPOSER cannot answer "did the answer land?", and
// asking it was a measured redelivery defect: it reads `empty` both for a turn
// that started and for a text the TUI swallowed without submitting, and it
// reads `busy` for a whole turn whenever the last drawn glyph line is the
// echoed message. The transcript is the only record of what the session
// actually received, so it is the only honest submit proof.
//
// It is an interface so a spec can drive the carrier against a fake transcript
// rather than a live ~/.claude tree.
type TranscriptReader interface {
	// Path returns the session's transcript path, or "" when none exists. It
	// never fails: an absent transcript is a fact, not an error.
	Path(sessionID string) string

	// Paths returns the newest transcript path for every session under the root,
	// keyed by session id, built from ONE pass over the project directories.
	//
	// ⚠️ Callers that need a path for MANY sessions must use this rather than
	// Path per session. Path globs the whole project tree, so calling it once per
	// registry session is O(sessions × files): the who-needs-me feed did exactly
	// that and measured 60 % of the process's CPU in filepath.Glob / os.readdir,
	// stretching a single read to 8–19 s and saturating the process (2026-11-19).
	// This builds the same answer from a single scan. It never fails: an
	// unreadable tree yields an empty map.
	// ⚠️ The returned map is READ-ONLY and shared with the cache: mutating it
	// corrupts every later call. It is returned by reference on purpose — a
	// defensive copy of ~5 300 entries would restore the allocation the cache
	// exists to remove.
	Paths() map[string]string

	// Offset returns the transcript's current byte length and whether it is
	// known. Taken immediately BEFORE an answer is typed, so everything the
	// delivery writes lands after it — which is what makes the submit check
	// cheap on a long-lived session.
	Offset(sessionID string) (int64, bool)

	// HoldsLine reports whether the transcript already carries line as a
	// delivered message at or after since. A nil since falls back to the narrow
	// tail window; a non-nil zero asks for the WIDE tail (the last
	// transcriptReaderScanMaxBytes), which a fresh-entry delivery guard uses to
	// find a copy that landed before a restart. It never fails: an unreadable
	// transcript reports false, which is the conservative direction — the caller
	// then treats the delivery as not yet proven and does not drop the answer.
	HoldsLine(sessionID string, line string, since *int64) bool

	// TurnEnded reports whether the session's last timestamped record is a
	// turn-end. It never fails: a missing or unreadable transcript reports
	// false, keeping the caller's "no live process" refusal.
	TurnEnded(sessionID string) bool

	// AtPrompt reports whether the session's transcript proves it is sitting
	// at its prompt: the last turn-boundary record is a `turn_duration` with
	// no user or assistant record after it. Bookkeeping records the harness
	// appends after a turn ends (`away_summary`, `pr-link`, attachments, …)
	// are skipped, and a `stop_hook_summary` is skipped because a Stop hook
	// that continues a turn writes one mid-turn.
	//
	// ⚠️ It never fails: a missing or unreadable transcript, or a tail with no
	// turn-boundary record, reports false — the conservative direction, so a
	// caller may only treat a session as safe to type into when this is true.
	AtPrompt(sessionID string) bool

	// ModifiedAt returns when the transcript was last written, and whether it
	// could be read. It never fails: an absent or unreadable transcript reports
	// false.
	//
	// ⚠️ It is the compact trio's only honest "is a turn running?" probe. The
	// registry cannot answer it — it reads `busy` for a running turn AND for a
	// session merely holding a background shell, so a shell-holder could never be
	// compacted. A running turn writes the transcript continuously while a
	// background shell writes nothing at all (measured 2026-10-18: three
	// shell-holding sessions kept their mtime frozen over 60 s while every
	// genuinely mid-turn session advanced).
	ModifiedAt(sessionID string) (time.Time, bool)

	// CompactionBoundaries returns how many `compact_boundary` records the
	// transcript holds, and whether it could be read. It never fails: an
	// unreadable transcript reports false, and the caller then withholds rather
	// than guessing.
	//
	// ⚠️ Every real compaction appends one, so a COUNT is a signal rather than a
	// timer: the composer clears the instant `/compact` submits while the
	// compaction is still running, so an emptiness-only gate would fire
	// `post-compact` into the middle of it and lose exactly what the sequence
	// exists to preserve.
	CompactionBoundaries(sessionID string) (int, bool)

	// LastAssistantText returns the text of the LAST assistant text block in the
	// transcript tail, and whether one was found. ok is false when the tail holds
	// no assistant text at all — which is NOT the same as "the last block carries
	// no closer": a failed read must not be representable as an empty result.
	LastAssistantText(sessionID string) (string, bool)

	// PendingToolCall returns the name of the last tool_use that has no matching
	// tool_result, and whether one is pending. It reports the CALL NAME only; it
	// does not claim the session is parked — the caller supplies that from the
	// transcript's mtime.
	PendingToolCall(sessionID string) (string, bool)

	// PendingToolInput returns the name AND input of the last tool_use with no
	// matching tool_result, read from an ALREADY-RESOLVED path, and whether one
	// is pending.
	//
	// ⚠️ It is deliberately NOT part of GateEvidence. A tool_use input can be
	// large (a Write carries the whole file), and GateEvidence runs for every
	// tracked session on every pass; decoding inputs there would put that copy
	// on the hot path. This read runs only for a session parked on an ack-class
	// gate, which is rare.
	PendingToolInput(path string) (PendingToolInput, bool)

	// GateEvidence returns the per-transcript facts the manager wake gate needs,
	// read from an ALREADY-RESOLVED path.
	//
	// ⚠️ A caller holding a path from Paths() MUST use this rather than the
	// sessionID methods above. Each of those resolves its own path by globbing the
	// whole project tree, and the gate needs four of them per session, so the
	// sessionID form costs four whole-tree walks per session on every pass — the
	// same O(sessions × files) shape Paths() exists to remove. Measured
	// 2026-11-26 on the live daemon: 63.3 % of process CPU in filepath.Glob from
	// this caller alone, at a 10 s tick. This answers all four facts from ONE tail
	// read plus one stat.
	GateEvidence(path string) TranscriptGateEvidence
}

// TranscriptGateEvidence is the per-transcript evidence the manager wake gate
// reads: the closer text, the pending tool call, the mtime, and the two tails.
//
// ⚠️ Every field comes from ONE tail read plus one stat. Before this type the
// gate read the same tail three times and globbed the tree four times per
// session; the tail is identical for all four questions, so the repetition was
// pure cost.
type TranscriptGateEvidence struct {
	LastAssistantText  string
	AssistantTextKnown bool
	PendingToolCall    string
	PendingToolKnown   bool
	ModifiedAt         time.Time
	ModifiedAtKnown    bool
	CloserTail         []byte
	// StuckReason is the gate's stuck verdict, DERIVED here so the evidence
	// cache can hold facts instead of tail bytes. ⚠️ Caching the bytes would
	// reintroduce the 367 MB live heap the byte cache measured before v0.129.
	StuckReason string
	// ChannelFacts is the closed-channel read of the WIDE tail, cached as facts
	// rather than bytes so the wake job's live heap does not grow with the
	// transcripts it watches.
	ChannelFacts managerChannelAbortFacts
}

// NewTranscriptReader creates the reader the delivery carrier uses.
//
// ⚠️ The root is a parameter rather than a package constant so a spec can point
// the reader at a temp directory, and so the layout the Python watcher used —
// `~/.claude/projects/*/<session>.jsonl` — is a caller's decision rather than
// something baked into the reader.
func NewTranscriptReader(root string) TranscriptReader {
	return &transcriptReader{
		root:       root,
		readWindow: readTranscriptWindow,
		readDelta:  readTailDelta,
		globPaths:  filepath.Glob,
	}
}

// transcriptStatTTL bounds how stale a cached os.Stat result may be when the
// reader was built with a clock (NewTranscriptReaderWithStatCache). The wake
// pass calls GateEvidence for every tracked session on every pass, and the
// Stat alone measured 0.34 s (3.7 % of samples) in the after6 profile
// (2026-12-17, 44 passes); at the 2026-12-21 pass cadence (one pass per 10 s
// tick) a 120 s reuse means each tracked transcript is stat-ed once per twelve
// passes (statTranscript 0.06 s per 30 s at a 30 s TTL).
const transcriptStatTTL = 120 * time.Second

// transcriptStatCacheMax bounds the stat cache. A path is a session transcript,
// so the working set is small, but the cache must not grow with every path the
// process ever sees; reaching the bound clears it and the next call re-stats.
const transcriptStatCacheMax = 1024

// transcriptStatCacheEntry is one cached os.Stat result and the clock reading
// it was taken at.
type transcriptStatCacheEntry struct {
	info os.FileInfo
	err  error
	at   libtime.DateTime
}

// NewTranscriptReaderWithStatCache is NewTranscriptReader with a short-lived
// os.Stat cache keyed on the injected clock. The wake job's transcript source
// and the who-needs-me reader use it; every other caller keeps the
// stat-every-call reader.
func NewTranscriptReaderWithStatCache(
	root string,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
) TranscriptReader {
	return &transcriptReader{
		root:       root,
		readWindow: readTranscriptWindow,
		readDelta:  readTailDelta,
		globPaths:  filepath.Glob,
		statClock:  currentDateTimeGetter,
	}
}

// statTranscript is os.Stat with the optional stat cache. With no clock
// injected it is a plain os.Stat; with one, a result younger than
// transcriptStatTTL is reused, and an error is cached the same way so a missing
// file is not re-stat'ed per pass.
func (r *transcriptReader) statTranscript(path string) (os.FileInfo, error) {
	if r.statClock == nil {
		return os.Stat(path)
	}
	now := r.statClock.Now()
	r.statMu.Lock()
	if entry, ok := r.statCache[path]; ok {
		age := now.Sub(entry.at)
		if age >= 0 && age < libtime.Duration(transcriptStatTTL) {
			r.statMu.Unlock()
			return entry.info, entry.err
		}
	}
	r.statMu.Unlock()
	info, err := os.Stat(path)
	r.statMu.Lock()
	if r.statCache == nil {
		r.statCache = map[string]transcriptStatCacheEntry{}
	}
	if len(r.statCache) >= transcriptStatCacheMax {
		r.statCache = map[string]transcriptStatCacheEntry{}
	}
	r.statCache[path] = transcriptStatCacheEntry{info: info, err: err, at: now}
	r.statMu.Unlock()
	return info, err
}

type transcriptReader struct {
	root string

	// readWindow is a seam for the specs: they swap in a counting reader to
	// prove an unchanged transcript is scanned once across N calls. Production
	// always uses readTranscriptWindow.
	readWindow func(path string, since *int64) ([]byte, bool)

	// readDelta is the seam for the channel-facts delta read: a spec swaps in a
	// counting reader to prove a grown transcript costs only its appended bytes
	// rather than its whole window. Production always uses readTailDelta.
	readDelta func(path string, from int64, to int64) ([]byte, bool)

	// globPaths is the seam for the Paths whole-tree glob: a spec wraps it to
	// count project-folder listings and prove repeated Path/ModifiedAt calls do
	// not re-glob. Production always uses filepath.Glob.
	globPaths func(pattern string) ([]string, error)

	mu    sync.Mutex
	cache map[string]*transcriptAbsence
	// boundaries caches one count per transcript path, keyed on (size, mtime).
	// ⚠️ The trio polls its gate every 2 s for up to 600 s while `/compact`
	// runs, and a transcript measured at 675 MB would otherwise be re-read
	// hundreds of times. An append changes both size and mtime, so a stale count
	// can never mask the boundary the gate is waiting for.
	boundaries map[string]transcriptBoundaryCount
	// channelAborts caches the manager gate's closed-channel facts per transcript
	// path, keyed on the file state they were scanned from.
	//
	// ⚠️ Facts, not bytes. The byte cache that sat here until v0.129 retained up to
	// 8 MiB per session and measured 367 MB of live heap on v0.129.3 — nearly
	// three times the daemon's 128 MiB GOMEMLIMIT, which kept the collector running
	// flat out at about 78 % of CPU. The facts are the anchor plus the abort
	// stamps, a few dozen bytes per abort, so the cache no longer competes with the
	// live heap. An append changes size and mtime, so stale facts can never hide a
	// new record.
	channelAborts map[string]transcriptChannelAborts
	// gateEvidence caches one session's gate facts, keyed on (size, mtime).
	gateEvidence map[string]transcriptGateEvidenceCache

	// statClock is the injected clock of the optional os.Stat cache; nil means
	// no cache (every GateEvidence call stats the file).
	statClock libtime.CurrentDateTimeGetter
	statMu    sync.Mutex
	statCache map[string]transcriptStatCacheEntry

	// pathsMu guards the Paths cache below. It is deliberately SEPARATE from mu:
	// a cache-miss glob holds it for the length of a whole-tree walk, and the
	// tail readers behind mu are on the trio's 2 s hot path.
	pathsMu sync.Mutex
	// pathsStamp is the project-directory snapshot the cached path set was built
	// from, and pathsSet is that set. Both are zero until the first successful
	// walk, so a failed walk is never served.
	//
	// ⚠️ The key is the DIRECTORY set, not the root's mtime. A new session in an
	// existing project directory creates an entry inside that directory, which
	// moves the directory's mtime and leaves the root's untouched — measured
	// 2026-12-12: root 16:59:51 against a newest project directory of 20:21:09.
	// A root-mtime key would silently drop every session started in a project
	// that already exists, which is the common case.
	pathsStamp []projectDirStamp
	pathsSet   map[string]string
	// pathsCandidates holds every transcript path per session from the same walk
	// that built pathsSet. Path re-ranks them on fresh mtimes when a session has
	// more than one transcript: a file modified in place moves no project
	// directory's mtime, so the cached winner alone would go stale.
	pathsCandidates map[string][]string
	// pathsAt is the clock reading at which pathsSet was last validated, used
	// only when statClock is injected (see transcriptPathsTTL).
	pathsAt libtime.DateTime
}

// projectDirStamp is one project directory's identity for the Paths cache key.
type projectDirStamp struct {
	name  string
	mtime int64
}

// transcriptChannelAborts is one cached set of channel facts and the file state
// they describe.
type transcriptChannelAborts struct {
	size   int64
	mtime  time.Time
	window time.Duration
	// info is the FileInfo of the state the facts were scanned from. os.SameFile
	// against a fresh stat is what tells an APPEND from a replacement: a new inode
	// at the same path must not be folded into the old facts.
	info  os.FileInfo
	facts managerChannelAbortFacts
	// carry holds the bytes after the last complete line of everything scanned so
	// far — one partial record at most. A record split across two reads is scanned
	// whole by the read that completes it, which a facts-only cache cannot do by
	// concatenating retained bytes.
	carry []byte
}

// The channel-facts cache outcomes, counted process-wide so a reading can tell a
// working cache from one that full-scans every pass. Read them with
// channelAbortCacheCounts; nothing else depends on them.
var (
	channelAbortCacheHits   atomic.Int64
	channelAbortCacheDeltas atomic.Int64
	channelAbortCacheFulls  atomic.Int64
	// channelAbortTouched counts recentChannelAborts calls process-wide, monotonically.
	// WakeOnce reads its before/after delta to size one pass — the number of distinct
	// transcript paths whose facts this pass actually read. channelAbortTouchedPerPass
	// holds the last pass's delta, which the touched_per_pass gauge reads.
	//
	// ⚠️ This is the reading len(r.channelAborts) CANNOT give: that map is capped at
	// transcriptChannelAbortsMaxEntries and evicts before every insert, so it reads
	// 256 whether a pass touched 300 paths or 3, and reads 256 on a full cache a pass
	// touched 10 paths against.
	channelAbortTouched        atomic.Int64
	channelAbortTouchedPerPass atomic.Int64

	// The Paths cache outcomes, counted process-wide so a reading can tell a
	// working cache from one that re-globs every call. Read them with
	// transcriptPathsCacheCounts; nothing else depends on them.
	transcriptPathsCacheHits  atomic.Int64
	transcriptPathsCacheWalks atomic.Int64
)

// transcriptPathsCacheCounts returns the Paths cache's outcome counts for this
// process: hits are calls answered from the cached set, walks are calls that ran
// the whole-tree glob.
func transcriptPathsCacheCounts() (hits, walks int64) {
	return transcriptPathsCacheHits.Load(), transcriptPathsCacheWalks.Load()
}

// channelAbortCacheCounts returns the cache's outcome counts for this process.
func channelAbortCacheCounts() (hits, deltas, fulls int64) {
	return channelAbortCacheHits.Load(),
		channelAbortCacheDeltas.Load(),
		channelAbortCacheFulls.Load()
}

// recentChannelAborts returns the closed-channel facts for a transcript, scanning
// only the bytes appended since the previous read.
//
// ⚠️ The fold-and-store below is a read-modify-write between two lock scopes, so
// two goroutines reading the SAME path concurrently would each fold from the same
// entry and lose one delta. That is safe today because only the wake job reaches
// it, one goroutine per pass (`managerWakeJob.Run`); a second caller must take the
// lock across the fold or give each path its own single writer.
//
// ⚠️ Growth alone does not prove an append. A file REPLACED at the same path, or
// rewritten in place to a larger size, must not have its new bytes folded into
// the old facts. Two checks rule that out: the stat must describe the SAME file
// (os.SameFile), and the byte just before the cached size must still be the one
// the scan already consumed (tailBoundaryByteMatches). Either failing falls back
// to a full scan.
//
// foldChannelAbortDelta scans (from, to) in bounded chunks, folding each into
// facts, and returns the size it actually consumed.
//
// ⚠️ A failed or short chunk read reports false; the caller keeps the partial
// progress (the size actually scanned) and resumes from there next pass. Advancing
// the recorded size past bytes that were never scanned would drop their aborts
// permanently, and a dropped abort reads as a healthy channel.
func (r *transcriptReader) foldChannelAbortDelta(
	path string,
	facts managerChannelAbortFacts,
	carry []byte,
	from, to int64,
	window time.Duration,
) (managerChannelAbortFacts, []byte, int64, bool) {
	for from < to {
		end := from + managerStuckReadMaxBytes
		if end > to {
			end = to
		}
		chunk, ok := r.readDelta(path, from, end)
		if !ok {
			return facts, carry, from, false
		}
		facts, carry = managerScanChannelAborts(facts, append(carry, chunk...), window)
		from = end
	}
	return facts, carry, from, true
}

func (r *transcriptReader) recentChannelAborts(
	path string,
) (managerChannelAbortFacts, bool) {
	// The channel read has exactly one window; a parameter that always carried it
	// is lint noise (unparam), so the constant is read here instead.
	window := managerStuckPermChannelWindow
	// One increment per call — the pass boundary in WakeOnce reads the delta. This
	// is the touched-path count the cap question needs; see the var block above.
	channelAbortTouched.Add(1)
	info, err := os.Stat(path)
	if err != nil {
		channelAbortCacheFulls.Add(1)
		facts, _, _, ok := readRecentChannelAbortFacts(path, window)
		return facts, ok
	}
	r.mu.Lock()
	cached, hit := r.channelAborts[path]
	r.mu.Unlock()
	if hit &&
		cached.size == info.Size() &&
		cached.mtime.Equal(info.ModTime()) &&
		cached.window == window &&
		sameFile(cached.info, info) {
		channelAbortCacheHits.Add(1)
		return cached.facts, true
	}
	// A transcript that only GREW costs its delta, not its whole window: an active
	// session is appended to between passes, so the (size, mtime) key misses on
	// exactly the sessions that cost the most.
	//
	// ⚠️ The delta is folded in CHUNKS, never refused for being large. Measured
	// 2026-12-08 on v0.131.0: the manager transcripts reach 0.4–1.2 GB and a busy
	// one appends tens of MB between two 10 s passes, so a "only if the growth is
	// under one read bound" guard sent every busy session down the full-scan path —
	// the wide tail was re-read on every pass (`managerJoinChunks` 26.77 % of the
	// alloc delta while the facts cache was live). Chunking keeps each fold's memory
	// bounded while the total cost stays proportional to the appended bytes.
	if hit &&
		cached.window == window &&
		sameFile(cached.info, info) &&
		info.Size() > cached.size &&
		tailBoundaryByteMatches(path, cached.size, cached.carry) {
		facts, carry, next, deltaOK := r.foldChannelAbortDelta(
			path,
			cached.facts,
			cached.carry,
			cached.size,
			info.Size(),
			window,
		)
		if deltaOK {
			channelAbortCacheDeltas.Add(1)
		}
		// ⚠️ A failed chunk keeps the PARTIAL progress: the entry records the size
		// actually scanned, so the next pass resumes there. Falling through to the
		// tail scan instead would record EOF while reading only the last window —
		// permanently skipping the unscanned prefix, and a skipped abort reads as a
		// healthy channel.
		r.storeChannelAborts(path, transcriptChannelAborts{
			size:   next,
			mtime:  info.ModTime(),
			window: window,
			info:   info,
			facts:  facts,
			carry:  carry,
		})
		return facts, true
	}
	// ⚠️ The size recorded here is the one the READ used, not the pre-read stat.
	// readRecentTail stats the file itself; if it grew between this function's
	// stat and that one, recording the earlier size would make the next delta
	// re-scan the overlap.
	channelAbortCacheFulls.Add(1)
	if glog.V(3) {
		glog.Infof(
			"channel aborts: full scan path=%s hit=%v cachedSize=%d size=%d sameFile=%v boundary=%v",
			path,
			hit,
			cached.size,
			info.Size(),
			sameFile(cached.info, info),
			hit && tailBoundaryByteMatches(path, cached.size, cached.carry),
		)
	}
	facts, carry, tailInfo, ok := readRecentChannelAbortFacts(path, window)
	entry := transcriptChannelAborts{window: window, info: tailInfo, facts: facts, carry: carry}
	if tailInfo != nil {
		entry.size = tailInfo.Size()
		entry.mtime = tailInfo.ModTime()
	}
	r.storeChannelAborts(path, entry)
	return facts, ok
}

// storeChannelAborts writes one cache entry under the lock.
//
// ⚠️ Bounded on purpose: a long-lived daemon sees every session that ever ran, so
// an unbounded map is the same unbounded-growth defect this cache exists to fix.
// At the cap the entry with the OLDEST mtime is dropped — the transcripts least
// likely to be read again.
func (r *transcriptReader) storeChannelAborts(path string, entry transcriptChannelAborts) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.channelAborts == nil {
		r.channelAborts = make(map[string]transcriptChannelAborts)
	}
	if len(r.channelAborts) >= transcriptChannelAbortsMaxEntries {
		evictOldestChannelAborts(r.channelAborts)
	}
	r.channelAborts[path] = entry
}

// transcriptChannelAbortsMaxEntries bounds the facts cache.
//
// ⚠️ The old value was 256, on the belief that "a real fleet holds far fewer sessions
// than this". Measured 2026-12-09 on the operator's Mac: the deduped session
// population is 4,956 (Paths()) and a steady wake pass touches 317–334 distinct paths
// over 50 consecutive passes — 256 sat ~25 % under the working set, so every pass
// evicted the entries it had just written and the delta path never took. The cap must
// exceed the per-pass working set with headroom, never sit under it.
//
// 1024 is ~3x the observed max (334): a pass cannot evict its own writes, with room
// for the working set to grow, without paying for the full 4,956-session population
// only ~325 of which touch per pass. Memory: each entry is a 136 B struct plus a ~16 B
// map-key header, ~60–100 B of path bytes and a small carry slice ≈ ~256 B/entry
// including map overhead, so 1024 entries ≈ 256 KB worst case — negligible against the
// 150 MB footprint bar.
const transcriptChannelAbortsMaxEntries = 1024

// evictOldestChannelAborts drops the entry whose file was least recently modified.
func evictOldestChannelAborts(entries map[string]transcriptChannelAborts) {
	oldestPath := ""
	var oldest time.Time
	for path, entry := range entries {
		if oldestPath == "" || entry.mtime.Before(oldest) {
			oldestPath = path
			oldest = entry.mtime
		}
	}
	if oldestPath != "" {
		delete(entries, oldestPath)
	}
}

// sameFile reports whether a and b describe the same file. A nil on either side
// is "unknown", which must never license a delta scan.
func sameFile(a os.FileInfo, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b)
}

// tailBoundaryByteMatches reports whether the byte just before size is the one
// the scan already consumed — the carry's last byte, or a newline when the last
// read ended on a record boundary. An append leaves that byte untouched; a
// rewrite in place to a larger size passes the size and inode tests but changes
// it.
func tailBoundaryByteMatches(path string, size int64, carry []byte) bool {
	if size <= 0 {
		return false
	}
	want := byte('\n')
	if len(carry) > 0 {
		want = carry[len(carry)-1]
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	var boundary [1]byte
	if _, err := file.ReadAt(boundary[:], size-1); err != nil {
		return false
	}
	return boundary[0] == want
}

// readTailDelta reads only the bytes appended after from, so a growing transcript
// costs its delta rather than its whole window. It never fails: an unreadable or
// short read reports false and the caller falls back to a full read.
func readTailDelta(path string, from int64, to int64) ([]byte, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	return readTailDeltaFrom(file, from, to)
}

// readTailDeltaFrom reads exactly [from, to) from r.
//
// ⚠️ A single Read may return FEWER bytes than asked with no error at all, and
// treating that short read as success advanced the cached size to `to` while the
// bytes between from+read and to were never stored — a permanent gap in the wake
// gate's view of the transcript, silent because every later pass resumed from
// the advanced size. io.ReadFull turns a short read into ErrUnexpectedEOF, which
// falls back to a full read instead.
func readTailDeltaFrom(r io.ReaderAt, from int64, to int64) ([]byte, bool) {
	if to <= from {
		return nil, false
	}
	buffer := make([]byte, to-from)
	if _, err := io.ReadFull(io.NewSectionReader(r, from, to-from), buffer); err != nil {
		return nil, false
	}
	return buffer, true
}

// transcriptBoundaryCount is one cached count and the file state it describes.
type transcriptBoundaryCount struct {
	size  int64
	mtime time.Time
	count int
}

// transcriptAbsence is the proof, for ONE transcript path, that a set of lines
// was ABSENT from the file as it stood at (size, mtime). Any change to either
// invalidates the whole entry, so a line appended after the scan is never
// masked by the earlier miss.
type transcriptAbsence struct {
	size  int64
	mtime time.Time
	lines map[string]struct{}
}

// Path returns the newest transcript for the session, or "".
//
// ⚠️ It reads the CACHED path set from Paths() instead of globbing every
// project folder per call. A per-call glob opened every project directory on
// each ModifiedAt from the compact trio's 2 s gate — measured 2026-12-26 at
// 0.66 s in a 60 s profile (25 % of the process's CPU, 1.10 % of one core)
// while a compact-trio sequence was live. The cache is keyed on the project
// directories' (name, mtime) snapshot, so a newly created, removed or renamed
// transcript still moves its directory's mtime and is seen on the next call;
// the maps are only read, never mutated.
//
// ⚠️ A session with more than one transcript re-ranks its cached candidate
// paths on fresh mtimes. The cache key does not move when a transcript is
// modified in place, so the winner picked at walk time alone would go stale
// when the other file becomes newer.
func (r *transcriptReader) Path(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	_, candidates := r.pathsSnapshot()
	paths := candidates[sessionID]
	switch len(paths) {
	case 0:
		return ""
	case 1:
		return paths[0]
	default:
		ranked := append([]string(nil), paths...)
		sort.Slice(ranked, func(i, j int) bool {
			return transcriptMTime(ranked[i]) > transcriptMTime(ranked[j])
		})
		return ranked[0]
	}
}

// Paths returns the newest transcript path for every session under the root,
// keyed by session id, from a SINGLE pass over the project directories.
//
// ⚠️ It exists because Path per session is O(sessions × files): Go's
// filepath.Glob opens and sorts EVERY project directory on each call, so one
// glob per registry session (the who-needs-me host snapshot did this for ~58
// sessions against 131 project dirs) burned 60 % of the process's CPU in
// readdir and stretched a read to 8–19 s (2026-11-19). One glob here answers
// the whole snapshot. A session with a single transcript is taken without a
// stat; mtime is consulted only to break a tie between two files for the same
// session, matching Path's "newest wins".
//
// ⚠️ The answer is CACHED and the walk runs only when the project-directory set
// has moved. Even one walk per call is ~8 600 full globs an hour at the 10 s
// manager wake, over 5 300 transcripts, to answer a question whose answer
// changes only when a session starts — measured 2026-12-12 at 1.02 GB of a 45 s
// allocation delta in this frame alone.
//
// The key is a snapshot of every project directory's (name, mtime). The path set
// can change only when an entry is created, removed or renamed inside a project
// directory, and each of those three moves that directory's mtime; a file
// modified in place moves no parent mtime and changes no path either. The key is
// therefore a function of exactly the events that change the answer.
//
// ⚠️ The ROOT's mtime is NOT the key. A new session in an existing project
// directory creates an entry one level down, so the root's mtime never moves —
// measured 2026-12-12: root 16:59:51, newest project directory 20:21:09. A
// root-mtime cache silently drops every session started in a project that
// already exists.
//
// ⚠️ The returned map is READ-ONLY: on a hit it is the cached map itself, so a
// caller that mutates it corrupts every later call. Copying ~5 300 entries per
// call would restore the allocation this removes.
func (r *transcriptReader) Paths() map[string]string {
	paths, _ := r.pathsSnapshot()
	return paths
}

// pathsSnapshot returns the cached path set and the per-session candidate paths
// from the same walk. Both maps are READ-ONLY.
func (r *transcriptReader) pathsSnapshot() (map[string]string, map[string][]string) {
	if r.root == "" {
		// An empty root would make the glob relative to the process cwd.
		return make(map[string]string), nil
	}
	r.pathsMu.Lock()
	defer r.pathsMu.Unlock()
	if r.pathsSet != nil && r.pathsFreshWithinTTL() {
		transcriptPathsCacheHits.Add(1)
		return r.pathsSet, r.pathsCandidates
	}
	stamps, stampsOK := r.projectDirStamps()
	if stampsOK && r.pathsSet != nil && sameProjectDirStamps(stamps, r.pathsStamp) {
		r.stampPaths()
		transcriptPathsCacheHits.Add(1)
		return r.pathsSet, r.pathsCandidates
	}
	transcriptPathsCacheWalks.Add(1)
	paths, candidates, walkOK := r.scanPaths()
	if !stampsOK || !walkOK {
		// An unreadable directory or a failed glob is NOT an empty transcript
		// set: answer this call, cache nothing, so the next call retries instead
		// of serving the failure until the directory set happens to move.
		return paths, candidates
	}
	r.pathsStamp, r.pathsSet, r.pathsCandidates = stamps, paths, candidates
	r.stampPaths()
	return paths, candidates
}

// transcriptPathsTTL bounds how stale the Paths cache key may be when the reader
// was built with a clock (NewTranscriptReaderWithStatCache). Rebuilding the key
// (os.ReadDir of the root plus one Info per project directory) measured 0.06 s
// (1.11 % of samples) in the after8 profile across 80 passes. A transcript
// created inside the window is seen within 2 s, far inside the 10 s wake tick.
const transcriptPathsTTL = 2 * time.Second

// pathsFreshWithinTTL reports whether the cached path set was stamped less than
// transcriptPathsTTL ago. With no clock injected it is false, so every call
// re-validates the stamps as before.
func (r *transcriptReader) pathsFreshWithinTTL() bool {
	if r.statClock == nil {
		return false
	}
	age := r.statClock.Now().Sub(r.pathsAt)
	return age >= 0 && age < libtime.Duration(transcriptPathsTTL)
}

// stampPaths records the clock reading at which the cached path set was last
// validated. No-op without an injected clock.
func (r *transcriptReader) stampPaths() {
	if r.statClock != nil {
		r.pathsAt = r.statClock.Now()
	}
}

// projectDirStamps reads the Paths cache key: one (name, mtime) pair per project
// directory, in the order os.ReadDir returns them (sorted by name).
//
// The bool is false when the key could not be built — an unreadable root, or a
// directory that vanished between the readdir and its stat. A partial snapshot
// must never be compared: it would read a removed project as unchanged.
func (r *transcriptReader) projectDirStamps() ([]projectDirStamp, bool) {
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return nil, false
	}
	stamps := make([]projectDirStamp, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, false
		}
		stamps = append(
			stamps,
			projectDirStamp{name: entry.Name(), mtime: info.ModTime().UnixNano()},
		)
	}
	return stamps, true
}

// sameProjectDirStamps reports whether two snapshots describe the same set of
// project directories in the same state.
func sameProjectDirStamps(a, b []projectDirStamp) bool {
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

// scanPaths runs the whole-tree glob Paths answers from on a cache miss.
//
// The bool is false when the glob itself failed: an error is not an empty
// transcript set, and Paths must not cache it.
func (r *transcriptReader) scanPaths() (map[string]string, map[string][]string, bool) {
	out := make(map[string]string)
	found, err := r.globPaths(filepath.Join(r.root, "*", "*.jsonl"))
	if err != nil {
		return out, nil, false
	}
	bySession := make(map[string][]string, len(found))
	for _, path := range found {
		sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if sessionID == "" {
			continue
		}
		bySession[sessionID] = append(bySession[sessionID], path)
	}
	for sessionID, paths := range bySession {
		if len(paths) == 1 {
			out[sessionID] = paths[0]
			continue
		}
		sort.Slice(paths, func(i, j int) bool {
			return transcriptMTime(paths[i]) > transcriptMTime(paths[j])
		})
		out[sessionID] = paths[0]
	}
	return out, bySession, true
}

// Offset returns the transcript's current byte length.
func (r *transcriptReader) Offset(sessionID string) (int64, bool) {
	path := r.Path(sessionID)
	if path == "" {
		return 0, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return info.Size(), true
}

// ModifiedAt returns when the transcript was last written.
//
// ⚠️ The stat is a THIRD syscall on the trio's hot path (glob, stat, read), and
// it is deliberate rather than folded into Offset: the two answer different
// questions. Offset bounds a submit check's scan; the mtime answers "is a turn
// running", which no offset can — an unchanged offset over one tick is one
// sample, while the mtime carries the quiet period that already elapsed.
func (r *transcriptReader) ModifiedAt(sessionID string) (time.Time, bool) {
	path := r.Path(sessionID)
	if path == "" {
		return time.Time{}, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// GateEvidence reads the gate's facts for an already-resolved transcript path.
//
// ⚠️ An empty path yields the zero value — every Known flag false — which is the
// same conservative direction the sessionID methods take for an absent
// transcript: the caller withholds rather than guessing. A failed tail read
// leaves CloserTail nil and both Known flags false for the same reason.
func (r *transcriptReader) GateEvidence(path string) TranscriptGateEvidence {
	var evidence TranscriptGateEvidence
	if path == "" {
		return evidence
	}
	// ⚠️ Stat FIRST and serve the cache before reading anything. The wake pass
	// calls this once per manager per pass — measured 2026-12-09 at 16 managers
	// and a 2.467 s median pass, of which GateStates was 99.9 % — and the tail
	// read is the whole cost. An unchanged transcript costs one Stat here.
	info, statErr := r.statTranscript(path)
	if statErr == nil {
		if cached, ok := r.cachedGateEvidence(path, info); ok {
			return cached
		}
	}
	if tail, ok := r.readWindow(path, nil); ok {
		facts := closerTailFromTail(tail)
		evidence.LastAssistantText = facts.LastAssistantText
		evidence.AssistantTextKnown = facts.AssistantTextKnown
		evidence.PendingToolCall = facts.PendingToolCall
		evidence.PendingToolKnown = facts.PendingToolKnown
		evidence.CloserTail = tail
	}
	if statErr == nil {
		evidence.ModifiedAt, evidence.ModifiedAtKnown = info.ModTime(), true
	}
	evidence.ChannelFacts, _ = r.recentChannelAborts(path)
	// Derive the stuck verdict here, so the cache stores a fact rather than the
	// tail bytes the caller would otherwise need.
	evidence.StuckReason = managerStuckReasonFacts(
		evidence.LastAssistantText,
		evidence.CloserTail,
		evidence.ChannelFacts,
	)
	if statErr == nil {
		r.rememberGateEvidence(path, info, evidence)
	}
	return evidence
}

// transcriptGateEvidenceCache is one cached evidence set and the file state it
// describes. ⚠️ Facts only — no tail bytes.
type transcriptGateEvidenceCache struct {
	size     int64
	mtime    time.Time
	evidence TranscriptGateEvidence
}

// gateEvidenceCacheMax bounds the per-path evidence cache.
//
// ⚠️ Sized to the TRACKED PATH COUNT, not to a round number. The wake pass reads
// one evidence set per live session per pass, and 64 sat under the real working
// set: measured 2026-12-10 on v0.137.1, `attention_channel_abort_cache_touched_
// per_pass` read **322** distinct transcript paths, so a 64-entry cache evicted
// roughly 80 % of its own writes every pass and the tail read ran again for
// almost every session. The `alloc_space` delta over 19 m 22 s (pid 879,
// 08:55:40 → 09:15:02) then put `pkg.readTranscriptWindow` at **8.81 GB /
// 11.39 % flat, rank 2** — a re-read cost this cache exists to remove.
//
// 1024 is ~3× the observed maximum, the same headroom the channel-abort cache
// took when 256 sat under 325 touched paths (v0.136.1). An entry holds derived
// facts only, never tail bytes, so the whole map stays well under a megabyte.
const gateEvidenceCacheMax = 1024

// cachedGateEvidence serves one session's evidence when the transcript has not
// changed since it was read.
//
// ⚠️ Keyed on BOTH size and mtime. Either alone can miss an append: a rewrite
// that preserves size, or a filesystem with coarse mtime granularity. Both
// moving together is what makes a stale closer impossible.
func (r *transcriptReader) cachedGateEvidence(
	path string,
	info os.FileInfo,
) (TranscriptGateEvidence, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cached, ok := r.gateEvidence[path]
	if !ok || cached.size != info.Size() || !cached.mtime.Equal(info.ModTime()) {
		return TranscriptGateEvidence{}, false
	}
	return cached.evidence, true
}

// rememberGateEvidence stores one evidence set against the file state it was
// read at.
func (r *transcriptReader) rememberGateEvidence(
	path string,
	info os.FileInfo,
	evidence TranscriptGateEvidence,
) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gateEvidence == nil {
		r.gateEvidence = map[string]transcriptGateEvidenceCache{}
	}
	if len(r.gateEvidence) >= gateEvidenceCacheMax {
		for stale := range r.gateEvidence {
			delete(r.gateEvidence, stale)
			break
		}
	}
	// The tail bytes are not cached; a hit only needs the derived facts.
	evidence.CloserTail = nil
	r.gateEvidence[path] = transcriptGateEvidenceCache{
		size:     info.Size(),
		mtime:    info.ModTime(),
		evidence: evidence,
	}
}

// compactionBoundaryMarker is the substring every compaction record carries.
//
// ⚠️ It is only a PRE-FILTER. The record is a `system` entry with
// `subtype: compact_boundary`; the string also appears inside ordinary user and
// tool-result records that merely mention it (measured on this machine: a
// `toolUseResult` quoting a compaction, and a `user` record carrying
// `compactMetadata` in nested text). Counting raw occurrences therefore reports
// a boundary that never happened — and a false boundary is the worst kind here,
// because it is what licenses `post-compact` to fire into a running compaction.
const compactionBoundaryMarker = "compact_boundary"

// compactionBoundarySubtype is the record's own declaration that it IS a
// boundary, matched at the TOP LEVEL of the line's JSON.
const compactionBoundarySubtype = "compact_boundary"

// compactionBoundaryCacheMax bounds the per-path count cache. One entry per
// session ever polled is tiny, but the map must not grow without limit in a
// process that lives for weeks.
const compactionBoundaryCacheMax = 64

// CompactionBoundaries counts the transcript's compaction records.
//
// ⚠️ The whole file is read, not the tail. A compaction boundary older than the
// tail window is still part of the COUNT, and a count that silently restarted
// from a partial file would read "a new boundary appeared" on the first poll
// after any window slide. The file is read once per gate poll, and the gate
// stops polling the moment the count moves.
//
// ⚠️ The count is CACHED against (size, mtime). The trio asks this every 2 s for
// up to ten minutes; on a 675 MB transcript an uncached read would be a
// multi-hundred-megabyte scan per poll. An append moves both fields, so the
// cache can never hide the boundary being waited for.
func (r *transcriptReader) CompactionBoundaries(sessionID string) (int, bool) {
	path := r.Path(sessionID)
	if path == "" {
		return 0, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	if cached, ok := r.cachedBoundaries(path, info); ok {
		return cached, true
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	count := countCompactionBoundaries(content)
	r.rememberBoundaries(path, info, count)
	return count, true
}

// countCompactionBoundaries counts the transcript's real compaction records.
//
// ⚠️ A line counts only when its TOP-LEVEL JSON declares
// `subtype: compact_boundary`. The marker string also occurs inside tool
// results and message text that merely quote a compaction, and those are nested
// rather than top-level — counting them would fabricate the very boundary the
// gate waits for.
func countCompactionBoundaries(content []byte) int {
	count := 0
	for _, line := range bytes.Split(content, []byte("\n")) {
		if !bytes.Contains(line, []byte(compactionBoundaryMarker)) {
			continue
		}
		var record struct {
			Subtype string `json:"subtype"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			continue
		}
		if record.Subtype == compactionBoundarySubtype {
			count++
		}
	}
	return count
}

// cachedBoundaries returns the cached count for exactly this file state.
func (r *transcriptReader) cachedBoundaries(path string, info os.FileInfo) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cached, ok := r.boundaries[path]
	if !ok || cached.size != info.Size() || !cached.mtime.Equal(info.ModTime()) {
		return 0, false
	}
	return cached.count, true
}

// rememberBoundaries stores one count against the file state it was taken at.
func (r *transcriptReader) rememberBoundaries(path string, info os.FileInfo, count int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.boundaries == nil {
		r.boundaries = map[string]transcriptBoundaryCount{}
	}
	if len(r.boundaries) >= compactionBoundaryCacheMax {
		// Forget one arbitrary entry rather than grow without bound. A dropped
		// entry costs one re-read on its next poll; it can never hide a boundary,
		// because the count is always recomputed from the file's current state.
		for stale := range r.boundaries {
			delete(r.boundaries, stale)
			break
		}
	}
	r.boundaries[path] = transcriptBoundaryCount{
		size:  info.Size(),
		mtime: info.ModTime(),
		count: count,
	}
}

// HoldsLine reports whether the transcript carries line as a delivered message.
//
// ⚠️ It matches `type: user` AND `api-request-blob` records. A message that
// arrives while the session is MID-TURN is never written as a `type: user`
// record at all — the harness surfaces it as a text block inside the next
// `api-request-blob`. Filtering on `type: user` therefore made the reader blind
// to every mid-turn delivery and the retry re-typed forever (measured
// 2026-10-19: six typings in four minutes, every delivery present only as an
// api-request-blob block).
//
// It matches by CONTAINMENT rather than equality because the harness sometimes
// wraps an arriving message ("The user sent a new message while you were
// working: …"), and a wrapped delivery is still a delivery. A tool result that
// happens to quote the delivered line is filtered out by the record-type test.
//
// ⚠️ A MISS is cached; a hit is not. The delivery carrier asks this on every
// ~2.6 s tick while a composer is busy, and an uncached miss re-read the
// transcript tail each time — measured 2026-11-16 at v0.92.0: 1113 retries in
// 17 min, 17.8 GB of 34.5 GB allocated from this one path. The proof is keyed
// on the file's (size, mtime), so an append invalidates it and a line that
// arrived after the scan is never masked by the earlier miss.
//
// ⚠️ The scan window is chosen by `since`: nil is the narrow tail (256 KiB),
// a non-nil zero is the WIDE tail (the last transcriptReaderScanMaxBytes), and
// a positive value scans from that byte mark. The wide tail exists for the
// fresh-entry delivery guard, which has no marker after a restart and must still
// find a copy the previous process typed.
func (r *transcriptReader) HoldsLine(sessionID string, line string, since *int64) bool {
	path := r.Path(sessionID)
	if path == "" {
		// No transcript under this session: any proof held for a file that was
		// pruned or rotated away is now about a different file.
		r.forgetMissing()
		return false
	}
	return r.holdsLineAt(path, line, since)
}

// HoldsLineAt is HoldsLine against an ALREADY-RESOLVED transcript path: a
// caller that took the path from the cached Paths() map avoids the per-call
// directory glob Path does. It is an optional method (not on TranscriptReader)
// so a test fake that only answers HoldsLine keeps working.
func (r *transcriptReader) HoldsLineAt(path string, line string, since *int64) bool {
	if path == "" {
		return false
	}
	return r.holdsLineAt(path, line, since)
}

// holdsLineAt is the shared body of HoldsLine and HoldsLineAt.
func (r *transcriptReader) holdsLineAt(path string, line string, since *int64) bool {
	want := strings.TrimSpace(line)
	if want == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		// A transcript that vanished between the glob and the stat proves
		// nothing, and any cached proof about it is now about another file.
		r.forgetAbsence(path)
		return false
	}
	key := transcriptAbsenceKey(want, since)
	if r.cachedAbsence(path, info, key) {
		return false
	}
	readWindow := r.readWindow
	if readWindow == nil {
		// Only NewTranscriptReader sets this; the default keeps a directly
		// constructed reader from panicking on the hot path.
		readWindow = readTranscriptWindow
	}
	raw, ok := readWindow(path, since)
	if !ok {
		r.forgetAbsence(path)
		return false
	}
	// The scan below walks an already-read in-memory buffer: no I/O, so there is
	// nothing to cancel mid-loop and the interface carries no ctx.
	for _, chunk := range bytes.Split(raw, []byte("\n")) {
		if transcriptRecordQuotes(string(chunk), want) {
			return true
		}
	}
	r.rememberAbsence(path, info, key)
	return false
}

// transcriptAbsenceKey identifies one (line, since) question. Three questions
// are distinct: no offset (the narrow tail), a zero offset (the WIDE tail — see
// readTranscriptWindow), and a positive offset (from that byte mark). They must
// not share a key, or a wide-tail miss would mask a narrow-tail hit.
func transcriptAbsenceKey(line string, since *int64) string {
	if since == nil {
		return line + "\x00tail"
	}
	return line + "\x00" + strconv.FormatInt(*since, 10)
}

// cachedAbsence reports whether (path, key) was already proven absent against
// exactly this file state. A size or mtime change drops the entry first, so the
// answer can only ever be about the file as it stands now.
func (r *transcriptReader) cachedAbsence(path string, info os.FileInfo, key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.cache[path]
	if !ok {
		return false
	}
	if entry.size != info.Size() || !entry.mtime.Equal(info.ModTime()) {
		delete(r.cache, path)
		return false
	}
	_, hit := entry.lines[key]
	return hit
}

// rememberAbsence records one absent line against the file state it was proven
// against, replacing the entry whenever that state moved.
func (r *transcriptReader) rememberAbsence(path string, info os.FileInfo, key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil {
		r.cache = make(map[string]*transcriptAbsence, 1)
	}
	entry, ok := r.cache[path]
	if !ok || entry.size != info.Size() || !entry.mtime.Equal(info.ModTime()) {
		entry = &transcriptAbsence{
			size:  info.Size(),
			mtime: info.ModTime(),
			lines: make(map[string]struct{}, 1),
		}
		r.cache[path] = entry
	}
	if len(entry.lines) >= transcriptNegativeCacheMaxLines {
		// The working set is one card per pane; a path that outgrew the cap is
		// asked about lines that can no longer be in flight. Start over rather
		// than grow without bound.
		entry.lines = make(map[string]struct{}, 1)
	}
	entry.lines[key] = struct{}{}
}

// forgetAbsence drops every proof held for one path.
func (r *transcriptReader) forgetAbsence(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.cache, path)
}

// forgetMissing drops proofs whose transcript no longer exists. Path() returns
// "" when the glob finds nothing, so the vanished path is not known at the call
// site; sweeping the few in-flight entries is cheaper than tracking it.
func (r *transcriptReader) forgetMissing() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for path := range r.cache {
		if _, err := os.Stat(path); err != nil {
			delete(r.cache, path)
		}
	}
}

// TurnEnded reports whether the session's last timestamped record is a
// turn-end.
//
// ⚠️ Conservative in every unsure direction: no transcript, an unreadable
// tail, or a last line that does not parse all read false, which keeps the
// caller's "no live process" refusal. Records without a `timestamp` are
// skipped, because the harness appends untimed bookkeeping lines after a turn
// ends.
func (r *transcriptReader) TurnEnded(sessionID string) bool {
	tail, midFile, ok := r.turnBoundaryTail(sessionID)
	if !ok {
		return false
	}
	return transcriptTailEndsTurn(tail, midFile)
}

// AtPrompt reports whether the session's transcript proves the session is at
// its prompt rather than inside a turn.
//
// ⚠️ It is NOT TurnEnded: TurnEnded asks whether the last timestamped record
// is a turn-end, and the harness appends bookkeeping records (`away_summary`,
// `pr-link`, …) after `turn_duration`, so it reads false for a session that is
// plainly at its prompt. AtPrompt walks the tail backwards to the last
// turn-boundary record: a `turn_duration` proves the turn ended, a `user` or
// `assistant` record proves a turn is open, and a `stop_hook_summary` is
// skipped because a Stop hook that continues a turn writes one mid-turn.
func (r *transcriptReader) AtPrompt(sessionID string) bool {
	tail, midFile, ok := r.turnBoundaryTail(sessionID)
	if !ok {
		return false
	}
	return transcriptTailAtPrompt(tail, midFile)
}

// turnBoundaryTail reads the last transcriptReaderTurnEndTailBytes of the
// session's transcript for the turn-boundary checks.
func (r *transcriptReader) turnBoundaryTail(sessionID string) ([]byte, bool, bool) {
	path := r.Path(sessionID)
	if path == "" {
		return nil, false, false
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, false
	}
	size := info.Size()
	start := size - transcriptReaderTurnEndTailBytes
	if start < 0 {
		start = 0
	}
	if _, err := file.Seek(start, 0); err != nil {
		return nil, false, false
	}
	buf := make([]byte, size-start)
	n, err := file.Read(buf)
	if err != nil && n == 0 {
		return nil, false, false
	}
	return buf[:n], start > 0, true
}

// transcriptTailAtPrompt walks the tail backwards to the last turn-boundary
// record: `turn_duration` is the harness's turn end; a `user` or `assistant`
// record is turn activity. A `stop_hook_summary` is skipped because a Stop hook
// that continues the turn writes one mid-turn; other timestamped records
// (away_summary, pr-link, attachments, queue operations) are bookkeeping that
// says nothing about whether a turn is open; and a user record that is
// local-command bookkeeping (`<local-command-stdout>`, `<local-command-caveat>`,
// `<command-name>`) starts no turn and is skipped too. Every other user record
// counts as turn activity — a prompt, a system-reminder, a task-notification
// and a cross-session message can all start a turn, so when in doubt this
// refuses. No turn-boundary record in the tail reads false.
func transcriptTailAtPrompt(tail []byte, midFile bool) bool {
	lines := bytes.Split(tail, []byte("\n"))
	if midFile && len(lines) > 0 {
		lines = lines[1:] // the first line of a mid-file read is partial
	}
	for i := len(lines) - 1; i >= 0; i-- {
		raw := bytes.TrimSpace(lines[i])
		if len(raw) == 0 {
			continue
		}
		var record struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			Timestamp string `json:"timestamp"`
			Message   *struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			return false // a torn last record is no proof of anything
		}
		if record.Timestamp == "" {
			continue
		}
		if record.Type == "assistant" {
			return false
		}
		if record.Type == "user" {
			var content json.RawMessage
			if record.Message != nil {
				content = record.Message.Content
			}
			if userRecordStartsNoTurn(content) {
				continue
			}
			return false
		}
		if record.Type == "system" && record.Subtype == "turn_duration" {
			return true
		}
	}
	return false
}

// userRecordStartsNoTurn reports whether a user record is local-command
// bookkeeping that starts no model turn: the `<local-command-caveat>` context
// line, the command's own `<command-name>` record and its
// `<local-command-stdout>` output. Measured across the host's transcripts on
// 2026-12-28: none of these three is ever followed directly by an assistant
// record, while every other user record kind (a prompt, a system-reminder, a
// task-notification, a cross-session message) can start a turn. Anything else —
// including structured content — answers false, so the record counts as turn
// activity and the delivery is refused.
func userRecordStartsNoTurn(content json.RawMessage) bool {
	if len(content) == 0 {
		return false
	}
	var text string
	if err := json.Unmarshal(content, &text); err != nil {
		return false // structured content is a message, not local-command text
	}
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "<local-command-stdout>") ||
		strings.HasPrefix(trimmed, "<local-command-caveat>") ||
		strings.HasPrefix(trimmed, "<command-name>")
}

// transcriptTailEndsTurn walks the tail backwards to the last timestamped,
// parseable record and reports whether it is a turn-end.
func transcriptTailEndsTurn(tail []byte, midFile bool) bool {
	lines := bytes.Split(tail, []byte("\n"))
	if midFile && len(lines) > 0 {
		lines = lines[1:] // the first line of a mid-file read is partial
	}
	for i := len(lines) - 1; i >= 0; i-- {
		raw := bytes.TrimSpace(lines[i])
		if len(raw) == 0 {
			continue
		}
		var record struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			Timestamp string `json:"timestamp"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			return false // a torn last record is no proof of anything
		}
		if record.Timestamp == "" {
			continue
		}
		if record.Type != "system" {
			return false
		}
		_, turnEnd := transcriptTurnEndSubtypes[record.Subtype]
		return turnEnd
	}
	return false
}

// LastAssistantText returns the text of the last assistant text block in the
// transcript tail.
//
// ⚠️ Fail-closed in every unsure direction: an absent transcript, an unreadable
// tail or a tail with no assistant text all report ("", false). A read failure
// must never be representable as an empty closer, because the caller reads the
// empty string as "this session said nothing".
func (r *transcriptReader) LastAssistantText(sessionID string) (string, bool) {
	path := r.Path(sessionID)
	if path == "" {
		return "", false
	}
	tail, ok := readTranscriptWindow(path, nil)
	if !ok {
		return "", false
	}
	return lastAssistantTextFromTail(tail)
}

// lastAssistantTextFromTail walks the tail in ORDER and keeps the last non-empty
// text block of any assistant record.
//
// ⚠️ The last assistant record is frequently NOT the last record in the file — a
// `user` tool-result record follows it. Stopping at the last line, or returning
// the first assistant text, both report the wrong turn.
func lastAssistantTextFromTail(tail []byte) (string, bool) {
	facts := closerTailFromTail(tail)
	return facts.LastAssistantText, facts.AssistantTextKnown
}

// PendingToolCall returns the name of the last tool_use with no matching
// tool_result.
//
// ⚠️ It reports the CALL NAME only and claims nothing about the session being
// parked: the park decision needs the transcript's mtime, which the caller reads
// through ModifiedAt rather than this method stat-ing the file a second time.
func (r *transcriptReader) PendingToolCall(sessionID string) (string, bool) {
	path := r.Path(sessionID)
	if path == "" {
		return "", false
	}
	tail, ok := readTranscriptWindow(path, nil)
	if !ok {
		return "", false
	}
	return pendingToolCallFromTail(tail)
}

// pendingToolCallFromTail walks the tail in ORDER holding ONE pending slot.
//
// ⚠️ A tool_result clears the slot only when it answers the call the slot holds.
// A result for an OLDER call must not clear a newer pending one — measured shape:
// `tool_use tu-1`, `tool_use tu-2`, `tool_result tu-1`, where the session is
// still parked on tu-2. One slot, last-writer-wins; a set would report a call
// that is already answered.
func pendingToolCallFromTail(tail []byte) (string, bool) {
	facts := closerTailFromTail(tail)
	return facts.PendingToolCall, facts.PendingToolKnown
}

// PendingToolInput is the pending tool call a parked session is waiting on: its
// name and its raw `input` object, exactly as the transcript recorded it.
type PendingToolInput struct {
	Name  string
	Input json.RawMessage
}

// PendingToolInput reads the pending call's name and input from path.
func (r *transcriptReader) PendingToolInput(path string) (PendingToolInput, bool) {
	if path == "" {
		return PendingToolInput{}, false
	}
	tail, ok := readTranscriptWindow(path, nil)
	if !ok {
		return PendingToolInput{}, false
	}
	return pendingToolInputFromTail(tail)
}

// pendingToolInputBlock is closerTailBlock plus the tool_use `input`. It is a
// separate type so the closer-tail decode never pays for the input copy.
type pendingToolInputBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
}

type pendingToolInputMessage struct {
	Content []pendingToolInputBlock `json:"content"`
}

type pendingToolInputRecord struct {
	Message *pendingToolInputMessage `json:"message"`
}

// pendingToolInputFromTail walks the tail in ORDER holding ONE pending slot, the
// same rule closerTailFromTail applies: a tool_result clears the slot only when
// it answers the call the slot holds.
func pendingToolInputFromTail(tail []byte) (PendingToolInput, bool) {
	var pending PendingToolInput
	pendingID := ""
	known := false
	walkTranscriptLines(tail, func(line []byte) {
		if !bytes.Contains(line, closerTailToolUse) &&
			!bytes.Contains(line, closerTailToolResult) {
			return
		}
		var record pendingToolInputRecord
		if err := json.Unmarshal(line, &record); err != nil || record.Message == nil {
			return
		}
		for _, block := range record.Message.Content {
			switch block.Type {
			case "tool_use":
				pendingID = block.ID
				pending = PendingToolInput{Name: block.Name, Input: block.Input}
				known = true
			case "tool_result":
				if known && block.ToolUseID == pendingID {
					pendingID = ""
					pending = PendingToolInput{}
					known = false
				}
			}
		}
	})
	return pending, known
}

// closerTailFacts is the closer-tail evidence one pass over the tail yields.
type closerTailFacts struct {
	LastAssistantText  string
	AssistantTextKnown bool
	PendingToolCall    string
	PendingToolKnown   bool
}

// walkTranscriptLines visits every line of a tail in order, without the
// per-line slice header bytes.Split allocates.
//
// ⚠️ The line set is EXACTLY bytes.Split(tail, "\n")'s — same count, same order,
// including the empty element after a trailing separator and the unterminated
// final line. That equality is pinned by TestWalkTranscriptLinesMatchesSplit.
// Do not "simplify" the terminating visit(rest) away: a tail that does not end
// in a newline has a final line only that call delivers.
//
// ⚠️ bytes.Split allocates one []byte header per line before a single line is
// filtered or decoded, and the closer tail is up to transcriptReaderScanMaxBytes
// (measured 2026-12-09 on v0.134.0: 33 GB alloc_space per 10 minutes, with
// jsontext.(*Value).UnmarshalJSON at rank 2 of 8.01 %). This walk pays one
// stack-resident funcval and one indirect call per line instead.
func walkTranscriptLines(tail []byte, visit func(line []byte)) {
	rest := tail
	for {
		index := bytes.IndexByte(rest, '\n')
		if index < 0 {
			visit(rest)
			return
		}
		visit(rest[:index])
		rest = rest[index+1:]
	}
}

// closerTailFromTail reads BOTH closer-tail facts in one pass over the tail.
//
// ⚠️ GateEvidence used to run the two readers back to back over the SAME tail,
// decoding every line twice — and the tail is up to transcriptReaderScanMaxBytes
// (measured 2026-12-08 on v0.129.3: pendingToolCallFromTail 1.18 GB and
// lastAssistantTextFromTail 0.77 GB of a 10-minute alloc delta). The second pass
// was duplicated decode work, not a second read.
func closerTailFromTail(tail []byte) closerTailFacts {
	var facts closerTailFacts
	pendingID := ""
	walkTranscriptLines(tail, func(line []byte) {
		record, ok := decodeCloserTailRecord(line)
		if !ok || record.Message == nil {
			return
		}
		for _, block := range record.Message.Content {
			switch block.Type {
			case "text":
				if record.Type == "assistant" && block.Text != "" {
					facts.LastAssistantText = block.Text
					facts.AssistantTextKnown = true
				}
			case "tool_use":
				pendingID = block.ID
				facts.PendingToolCall = block.Name
				facts.PendingToolKnown = true
			case "tool_result":
				if facts.PendingToolKnown && block.ToolUseID == pendingID {
					pendingID = ""
					facts.PendingToolCall = ""
					facts.PendingToolKnown = false
				}
			}
		}
	})
	return facts
}

// closerTailAssistantMark is the quoted record type an assistant record carries.
// Only an assistant record can yield a closer text, so a line without these
// bytes contributes none.
const closerTailAssistantMark = `"assistant"`

// closerTailToolUseMark and closerTailToolResultMark are the quoted block types
// the pending slot moves on. A line carrying neither holds no tool block, so it
// can neither open nor clear the slot.
const closerTailToolUseMark = `"tool_use"`

const closerTailToolResultMark = `"tool_result"`

var (
	closerTailAssistant  = []byte(closerTailAssistantMark)
	closerTailToolUse    = []byte(closerTailToolUseMark)
	closerTailToolResult = []byte(closerTailToolResultMark)
)

// closerTailRecord is the part of a transcript line the closer-tail readers use.
//
// ⚠️ `message.content` decodes STRAIGHT into blocks, never through a
// json.RawMessage. The RawMessage form copies the whole content value once per
// line and the block decode then reads it a second time; a tool_result carries
// its tool output in that content, so that copy is the single largest wasted
// allocation on the wake job's tail read.
type closerTailRecord struct {
	Type    string             `json:"type"`
	Message *closerTailMessage `json:"message"`
}

type closerTailMessage struct {
	Content []closerTailBlock `json:"content"`
}

// closerTailBlock is one element of message.content, narrowed to the fields the
// closer-tail readers read. `content` and `is_error` are deliberately absent:
// nothing on this path reads them, and `content` is where a tool_result's output
// lives.
type closerTailBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	ToolUseID string `json:"tool_use_id"`
}

// decodeCloserTailRecord decodes one tail line only when it can contribute a
// closer-tail fact.
//
// ⚠️ The prefilter is a byte scan over the quoted record and block types — the
// same lever #450 used for the channel path. It rests on the transcript's shape:
// a block's type is always a JSON string, so a line holding a tool_use block
// always carries the bytes `"tool_use"`. A line with none of these marks cannot
// yield a text or tool block, so decoding it would only allocate a content copy
// that is thrown away. False positives are harmless; a false negative would not
// be, which is why the marks are the quoted values rather than bare words.
func decodeCloserTailRecord(line []byte) (closerTailRecord, bool) {
	if !closerTailLineMatters(line) {
		return closerTailRecord{}, false
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return closerTailRecord{}, false
	}
	var record closerTailRecord
	if err := json.Unmarshal(line, &record); err != nil {
		return closerTailRecord{}, false
	}
	return record, true
}

// closerTailLineMatters reports whether a line carries a byte sequence either
// closer-tail reader can match.
func closerTailLineMatters(line []byte) bool {
	return bytes.Contains(line, closerTailAssistant) ||
		bytes.Contains(line, closerTailToolUse) ||
		bytes.Contains(line, closerTailToolResult)
}

// transcriptContentBlock is one element of a record's message.content, for the
// readers that need a block's whole payload. It is a superset of transcriptBlock
// and of closerTailBlock: the stuck detection reads the tool fields AND the
// result `content`/`is_error`, which the closer-tail readers never touch and
// therefore do not pay to copy.
type transcriptContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// transcriptContentBlocks decodes a message content block list. It returns nil
// for a bare string content or a malformed body, which is the fail-closed
// direction every reader on this file takes.
func transcriptContentBlocks(raw json.RawMessage) []transcriptContentBlock {
	if len(raw) == 0 {
		return nil
	}
	var blocks []transcriptContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	return blocks
}

// readTranscriptWindow reads the portion of the transcript a delivery check
// looks at: from just before `since` when it is set, else the tail, capped at
// transcriptReaderScanMaxBytes.
//
// ⚠️ The cap bounds how much is READ, never where the read STARTS. Clamping the
// start forward (an earlier shape) skipped past the delivery and reported every
// delivered answer as missing — the false negative this whole check exists to
// remove.
func readTranscriptWindow(path string, since *int64) ([]byte, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	size := info.Size()
	start := size - transcriptReaderTailBytes
	switch {
	case since != nil && *since > 0:
		start = *since - transcriptReaderBackupBytes
	case since != nil:
		// ⚠️ A non-nil zero offset asks for the WIDE tail, not the narrow one. The
		// delivery carrier's fresh-entry guard uses it: after a controller restart
		// the in-process pending marker is gone, and a copy the previous process
		// typed may sit further back than the narrow tail on a busy transcript.
		// Without this a restart re-typed a delivery that had already landed
		// (measured 2026-11-24: one answer arrived at 07:14:52 and again at
		// 07:19:55, ~1.75 MB apart, the second on a fresh process).
		start = size - transcriptReaderScanMaxBytes
	}
	if start < 0 {
		start = 0
	}
	if start > size {
		start = size
	}
	if _, err := file.Seek(start, 0); err != nil {
		return nil, false
	}
	// ⚠️ Size the buffer to what will be read, never to the cap. A fixed
	// transcriptReaderScanMaxBytes allocation made every call cost 16 MiB
	// whatever the window held — measured 2026-11-16 at v0.92.0: 1113 calls,
	// 17.8 GB. The cap bounds the read; it is not the working size.
	length := size - start
	if length > transcriptReaderScanMaxBytes {
		length = transcriptReaderScanMaxBytes
	}
	buf := make([]byte, length)
	n, err := file.Read(buf)
	if err != nil && n == 0 {
		return nil, false
	}
	return buf[:n], true
}

// transcriptRecordQuotes reports whether one transcript line is a user or
// api-request-blob record whose text contains want, or a queue-operation
// enqueue record whose content contains want.
//
// ⚠️ The enqueue arm is what proves a delivery into a BUSY session. A line
// submitted while the session is mid-turn is queued, not taken as a turn: the
// harness writes `{"type":"queue-operation","operation":"enqueue","content":…}`
// and redraws the composer with the queued-messages hint, which reads as empty.
// Without this arm the submit proof saw an empty composer and no transcript
// record, reported "changed before Enter 2 … delivery uncertain", and the
// retry typed the answer a second time. Measured 2026-12-05 on v0.122.1: three
// answers to one busy session were each enqueued twice, ~13 min apart.
//
// Only `enqueue` counts. Every `remove` observed carries reason
// `absorbed_mid_turn` or `delivered_to_agent`, both following an enqueue that
// is already proof, so neither `remove` nor `dequeue` adds anything.
func transcriptRecordQuotes(chunk string, want string) bool {
	chunk = strings.TrimSpace(chunk)
	if chunk == "" {
		return false
	}
	var record struct {
		Type      string          `json:"type"`
		Operation string          `json:"operation"`
		Content   json.RawMessage `json:"content"`
		Message   *struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(chunk), &record); err != nil {
		return false // the first line of a tail read is usually a partial record
	}
	if record.Type == "queue-operation" {
		return queuedRecordQuotes(record.Operation, record.Content, want)
	}
	if record.Type != "user" && record.Type != "api-request-blob" {
		return false
	}
	if record.Message == nil {
		return false
	}
	for _, text := range transcriptMessageTexts(record.Message.Content) {
		if strings.Contains(text, want) {
			return true
		}
	}
	return false
}

// queuedRecordQuotes reports whether a queue-operation record is an enqueue
// whose string content contains want. A non-string content proves nothing.
func queuedRecordQuotes(operation string, content json.RawMessage, want string) bool {
	if operation != "enqueue" || len(content) == 0 {
		return false
	}
	var text string
	if err := json.Unmarshal(content, &text); err != nil {
		return false
	}
	return strings.Contains(text, want)
}

// transcriptMessageTexts returns a message content's text whether it is a bare
// string or a block list.
func transcriptMessageTexts(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []string{text}
	}
	var blocks []transcriptBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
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

// transcriptMTime returns a transcript's mtime, or 0 when it cannot be read.
func transcriptMTime(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.ModTime().UnixNano()
}

// Compile-time guard: the reader must satisfy its own interface.
var _ TranscriptReader = (*transcriptReader)(nil)
