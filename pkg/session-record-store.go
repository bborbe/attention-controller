// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// sessionRecordFileSuffix is the extension every record file carries.
const sessionRecordFileSuffix = ".json"

// sessionRecordWatchInterval is how often Run re-reads the directory.
//
// ⚠️ It bounds only the WATCHER's view of a directory another process wrote.
// This process's own writes update the snapshot immediately, so a post and the
// read that follows it never wait for a tick. The interval is 30 s: the bulk
// directory scan is the tick's whole cost (measured 2026-12-20: 0.12 s per 30 s
// at 2 s, 0.04 s at 10 s over ~1,250 records) and nothing in this process waits
// on it. Deferred refreshes are flushed separately every
// sessionRecordFlushInterval, so the durable refresh bound does not grow with
// the scan interval.
const sessionRecordWatchInterval = 30 * time.Second

// sessionRecordFlushInterval is how often Run flushes due deferred records
// between directory scans. 15 s refresh + 10 s flush = 25 s worst-case durable
// lag, well inside the 60 s freshness window.
const sessionRecordFlushInterval = 10 * time.Second

// sessionRecordRefreshInterval is how long an UNCHANGED record may keep its
// persisted `observed_at` before the tick rewrites it.
//
// ⚠️ A session that posts the same record on every event (measured 2026-12-20:
// 719 POSTs in 30 s, 418 of them from one session) would otherwise rewrite an
// identical file on every POST — the write is a temp-file create, write, close
// and rename, ~0.6 ms each. The snapshot still carries the fresh stamp on every
// accepted write; only the durable copy is refreshed on this cadence (30 s +
// the 10 s flush = 40 s worst case, inside the 60 s freshness window). A
// CONTENT change is always written at once.
const sessionRecordRefreshInterval = 30 * time.Second

//counterfeiter:generate -o ../mocks/session-record-store.go --fake-name SessionRecordStore . SessionRecordStore

// SessionRecordStore is the session-record store's read and write path.
//
// ⚠️ Like the heartbeat store it is deliberately DUMB about freshness: Get and
// List return records as they lie on disk. Freshness is derived at the read by
// SessionRecord.Project, so the window has exactly one home and a test can move
// the clock without the store knowing.
type SessionRecordStore interface {
	// WriteObserved stores the observed half of one session's record, replacing
	// any record that session already holds, and returns what was stored — with
	// the store's own `observed_at`.
	WriteObserved(ctx context.Context, record SessionRecord) (SessionRecord, error)
	// Get returns the record for one session id. The bool is false when no
	// record exists — a distinct answer from a record that exists and is stale,
	// which is what lets a reader tell `absent` (404) from `stale` (200, live:
	// false).
	Get(ctx context.Context, sessionID string) (SessionRecord, bool, error)
	// List returns every record the store holds, in no guaranteed order.
	List(ctx context.Context) (SessionRecords, error)
}

// SessionRecordService is the store plus its lifecycle: the read/write path the
// handlers need, and the background loop that keeps the in-memory snapshot
// current.
//
// ⚠️ Run is NOT on SessionRecordStore, for the same reason it is not on
// SessionHeartbeatStore: a handler-facing interface that carried it would force
// every fake to answer a question the handlers never ask.
type SessionRecordService interface {
	SessionRecordStore
	// Run watches the record directory until ctx is cancelled, keeping the
	// in-memory snapshot current and pruning records past the retention bound.
	// It is fail-soft: a watcher that cannot be established logs and leaves the
	// snapshot served as-is.
	Run(ctx context.Context) error
}

// NewSessionRecordStore creates a file-backed store over the given directory,
// stamping each record from the given clock and signalling changes through the
// given notifier.
//
// ⚠️ The notifier is injected rather than created here, so `main` can hand the
// same instance to the store and to the stream handler — one signal per write,
// one subscriber set. A store that minted its own would leave the stream
// subscribed to a notifier nothing writes to.
func NewSessionRecordStore(
	dir string,
	now libtime.CurrentDateTimeGetter,
	retention libtime.Duration,
	notifier AttentionChangeNotifier,
) SessionRecordService {
	return &sessionRecordStore{
		dir:       dir,
		now:       now,
		retention: retention,
		notifier:  notifier,
	}
}

type sessionRecordStore struct {
	dir       string
	now       libtime.CurrentDateTimeGetter
	retention libtime.Duration
	notifier  AttentionChangeNotifier

	// loadMu serialises the one-time snapshot load so a burst of first requests
	// cannot each scan the directory. Separate from mu because the load does
	// I/O, which mu must never cover.
	loadMu sync.Mutex

	// mu guards rows and loaded. rows is the snapshot List serves; loaded is
	// false until the first successful load, which is what keeps a store that
	// cannot be read an ERROR rather than an empty answer.
	mu     sync.RWMutex
	rows   map[string]SessionRecord
	loaded bool

	// cacheMu guards cache. It is separate from mu because readAll does disk
	// I/O, which mu must never cover.
	cacheMu sync.Mutex
	cache   map[string]sessionRecordCacheEntry

	// writeMu serialises disk writes and guards pending, lastWriteAt, lastRecord
	// and dirReady. pending holds the latest record for a session whose disk
	// write was deferred (an unchanged record within the refresh interval); the
	// snapshot carries it immediately, the tick flushes it. lastWriteAt is the
	// observed_at of the record last written to disk for a session — the age of
	// the durable copy. lastRecord is the record last written to disk, the
	// comparison base for "unchanged". dirReady is set once the directory exists
	// so the common write skips the per-write os.MkdirAll.
	writeMu     sync.Mutex
	pending     map[string]SessionRecord
	lastWriteAt map[string]time.Time
	lastRecord  map[string]SessionRecord
	dirReady    bool
}

// sessionRecordFileStamp identifies one version of a record file. Size and
// modification time are what ReadDir exposes cheaply; a tick re-reads and
// unmarshals only files whose stamp changed instead of every *.json file.
type sessionRecordFileStamp struct {
	size    int64
	modTime time.Time
}

func (s sessionRecordFileStamp) equal(other sessionRecordFileStamp) bool {
	return s.size == other.size && s.modTime.Equal(other.modTime)
}

// sessionRecordCacheEntry is one parsed record file. valid is false when the
// file was unparseable or carried no session id, so the stamp is still cached
// and an unchanged invalid file is not re-read every tick.
type sessionRecordCacheEntry struct {
	stamp  sessionRecordFileStamp
	record SessionRecord
	valid  bool
}

// WriteObserved stores one record, stamping `observed_at` from the store's own
// clock.
//
// ⚠️ The stamp is the STORE's, never the caller's. A writer that could declare
// its own freshness could declare itself immortal — the liveness check deleted
// by the party it checks.
//
// ⚠️ The change signal fires only AFTER the write and the snapshot update
// succeed, so a failed write cannot wake a stream that would then read the
// unchanged store and find nothing to send. A write refused before reaching this
// method (a non-owner's 403) therefore emits no event at all.
func (s *sessionRecordStore) WriteObserved(
	ctx context.Context,
	record SessionRecord,
) (SessionRecord, error) {
	if err := record.Validate(ctx); err != nil {
		return SessionRecord{}, errors.Wrap(ctx, err, "validate session record failed")
	}
	if err := validateSessionID(ctx, record.SessionID); err != nil {
		return SessionRecord{}, err
	}
	record.ObservedAt = s.now.Now()
	now := time.Time(record.ObservedAt)

	// ⚠️ A session that posts the same record on every event writes the file
	// once per sessionRecordRefreshInterval, not once per POST: the snapshot
	// carries the fresh observed_at immediately, and the tick refreshes the
	// durable copy when the persisted stamp is old enough. A content change is
	// always written at once, so a reader never sees a stale field.
	s.writeMu.Lock()
	previous, seen := s.lastRecord[record.SessionID]
	if seen &&
		sameSessionRecordContent(previous, record) &&
		now.Sub(s.lastWriteAt[record.SessionID]) < sessionRecordRefreshInterval {
		s.deferWriteLocked(record)
		// ⚠️ publish runs while writeMu is held so the snapshot update is
		// atomic with the write: a tick that scans the directory cannot
		// interleave between them and publish a snapshot missing this record.
		s.publish(record)
		s.writeMu.Unlock()
		return record, nil
	}
	if err := s.writeRecordLocked(ctx, record); err != nil {
		s.writeMu.Unlock()
		return SessionRecord{}, err
	}
	s.publish(record)
	s.writeMu.Unlock()
	return record, nil
}

// deferWriteLocked records a record whose disk write is deferred to the tick.
// The caller holds writeMu.
func (s *sessionRecordStore) deferWriteLocked(record SessionRecord) {
	if s.pending == nil {
		s.pending = map[string]SessionRecord{}
	}
	s.pending[record.SessionID] = record
}

// writeRecordLocked writes one record to disk and records it as the session's
// durable copy. The caller holds writeMu.
func (s *sessionRecordStore) writeRecordLocked(
	ctx context.Context,
	record SessionRecord,
) error {
	if !s.dirReady {
		// 0750 rather than 0755: the directory is read only by this process and
		// the supervisor scripts running as the same user, and the records
		// inside it name each session's task and vault.
		if err := os.MkdirAll(s.dir, 0750); err != nil {
			return errors.Wrapf(
				ctx, err, "create session-record dir '%s' failed", s.dir,
			)
		}
		s.dirReady = true
	}
	content, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return errors.Wrap(ctx, err, "marshal session record failed")
	}
	if err := writeFileAtomic(
		ctx, s.dir, ".session-record-*.tmp", s.path(record.SessionID), content,
	); err != nil {
		// A vanished directory is re-created by the next write rather than
		// failing every write after it. Any other failure leaves dirReady alone
		// — re-running os.MkdirAll would not fix a full disk.
		if _, statErr := os.Stat(s.dir); statErr != nil {
			s.dirReady = false
		}
		return errors.Wrap(ctx, err, "write session record failed")
	}
	if s.lastWriteAt == nil {
		s.lastWriteAt = map[string]time.Time{}
	}
	if s.lastRecord == nil {
		s.lastRecord = map[string]SessionRecord{}
	}
	s.lastWriteAt[record.SessionID] = time.Time(record.ObservedAt)
	s.lastRecord[record.SessionID] = record
	delete(s.pending, record.SessionID)
	// Keep the read cache current so the next directory scan does not re-read
	// and re-parse the file this write just replaced.
	if info, statErr := os.Stat(s.path(record.SessionID)); statErr == nil {
		s.cacheMu.Lock()
		if s.cache == nil {
			s.cache = map[string]sessionRecordCacheEntry{}
		}
		s.cache[record.SessionID+sessionRecordFileSuffix] = sessionRecordCacheEntry{
			stamp:  sessionRecordFileStamp{size: info.Size(), modTime: info.ModTime()},
			record: record,
			valid:  true,
		}
		s.cacheMu.Unlock()
	}
	return nil
}

// publish updates the in-memory snapshot and signals subscribers.
func (s *sessionRecordStore) publish(record SessionRecord) {
	s.mu.Lock()
	if s.loaded {
		s.rows[record.SessionID] = record
	}
	s.mu.Unlock()
	// ⚠️ Every accepted write restamps `observed_at`, so every accepted write is
	// a change and exactly one signal is right. Firing before the snapshot
	// update would let a waking stream read the pre-write record and send
	// nothing, then miss the change entirely.
	s.notifier.Notify()
}

// Get returns the record for one session id, and false when there is none.
//
// ⚠️ An unreadable or unparseable file is reported as an ERROR, never as absent.
// "Absent" is the answer that lets a caller resume onto a session, so a read
// failure must not be able to produce it.
func (s *sessionRecordStore) Get(
	ctx context.Context,
	sessionID string,
) (SessionRecord, bool, error) {
	if err := validateSessionID(ctx, sessionID); err != nil {
		return SessionRecord{}, false, err
	}
	// ⚠️ A record whose disk write is deferred lives in pending and the snapshot
	// first, so both answer before the file does.
	s.writeMu.Lock()
	pending, deferred := s.pending[sessionID]
	s.writeMu.Unlock()
	if deferred {
		return pending, true, nil
	}
	s.mu.RLock()
	snapshot, inSnapshot := s.rows[sessionID]
	s.mu.RUnlock()
	if inSnapshot {
		return snapshot, true, nil
	}
	content, err := os.ReadFile(s.path(sessionID))
	if err != nil {
		if os.IsNotExist(err) {
			return SessionRecord{}, false, nil
		}
		return SessionRecord{}, false, errors.Wrapf(
			ctx, err, "read session-record file for '%s' failed", sessionID,
		)
	}
	var record SessionRecord
	if err := json.Unmarshal(content, &record); err != nil {
		return SessionRecord{}, false, errors.Wrapf(
			ctx, err, "unmarshal session-record file for '%s' failed", sessionID,
		)
	}
	if record.SessionID == "" {
		// The file exists and carries no session id — not a record.
		return SessionRecord{}, false, nil
	}
	return record, true, nil
}

// List returns every record the store holds, from the in-memory snapshot.
//
// ⚠️ A load failure is an ERROR, never an empty list. "No records" is the
// answer that lets a caller treat every live session as never having existed.
func (s *sessionRecordStore) List(ctx context.Context) (SessionRecords, error) {
	if err := s.ensureLoaded(ctx); err != nil {
		return nil, errors.Wrap(ctx, err, "ensure session-record snapshot loaded failed")
	}
	s.mu.RLock()
	records := make(SessionRecords, 0, len(s.rows))
	for _, record := range s.rows {
		if ctx.Err() != nil {
			s.mu.RUnlock()
			return nil, errors.Wrap(ctx, ctx.Err(), "list session records cancelled")
		}
		records = append(records, record)
	}
	s.mu.RUnlock()
	sort.Slice(records, func(i, j int) bool {
		return records[i].SessionID < records[j].SessionID
	})
	return records, nil
}

// ensureLoaded loads the snapshot on first use, and returns the load's error on
// every call until a load succeeds.
//
// ⚠️ A failed load is retried by the next List rather than latched: the
// directory can be unreadable transiently, and a latched failure would make the
// endpoint answer 500 for the rest of the process's life.
func (s *sessionRecordStore) ensureLoaded(ctx context.Context) error {
	s.mu.RLock()
	loaded := s.loaded
	s.mu.RUnlock()
	if loaded {
		return nil
	}
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	s.mu.RLock()
	loaded = s.loaded
	s.mu.RUnlock()
	if loaded {
		return nil
	}
	rows, err := s.readAll(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "load session-record snapshot failed")
	}
	// ⚠️ writeMu then mu: the same order WriteObserved uses (writeMu held across
	// publish), so a write accepted while the scan was in flight is never
	// overwritten by the scan's older rows.
	s.writeMu.Lock()
	rows = s.mergeWritesLocked(rows)
	s.mu.Lock()
	// ⚠️ Publish only if nothing else has loaded in the meantime — the same
	// lost-update guard the heartbeat store carries. `tick` publishes a PRUNED
	// snapshot concurrently with this load, and an unconditional write here
	// would clobber it with the unpruned rows this call just read.
	if !s.loaded {
		s.rows = rows
		s.loaded = true
	}
	s.mu.Unlock()
	s.writeMu.Unlock()
	return nil
}

// mergeWritesLocked overlays the records this store has accepted on top of a
// directory scan. The caller holds writeMu.
//
// ⚠️ The scan reads the directory without writeMu held, so a WriteObserved
// accepted while the scan was in flight is not in the scanned rows. lastRecord
// holds the newest record written to disk and pending the newest deferred one,
// so merging both keeps a concurrent write from being overwritten by an older
// scan (the snapshot would otherwise serve the stale record until the next
// tick).
func (s *sessionRecordStore) mergeWritesLocked(
	rows map[string]SessionRecord,
) map[string]SessionRecord {
	if rows == nil {
		rows = map[string]SessionRecord{}
	}
	for sessionID, record := range s.lastRecord {
		if scanned, ok := rows[sessionID]; ok &&
			!record.ObservedAt.Time().After(scanned.ObservedAt.Time()) {
			continue
		}
		rows[sessionID] = record
	}
	for sessionID, record := range s.pending {
		rows[sessionID] = record
	}
	return rows
}

// readAll scans the directory into a fresh snapshot map.
//
// ⚠️ A file that cannot be parsed is skipped with a log line rather than failing
// the listing, so one corrupt record cannot take the read path down — but the
// skip is logged, so it is visible rather than silent.
//
// Parsed files are cached by name and (size, modTime): the directory held 1,038
// records on 2026-12-18, and reading and unmarshalling every one every two
// seconds was 15.8% of the daemon's CPU. The directory scan reads every entry's
// name, size and modTime in bulk (getattrlistbulk on darwin) instead of one
// lstat per file; only new or changed files are read, and entries whose file
// vanished are dropped from the cache.
func (s *sessionRecordStore) readAll(ctx context.Context) (map[string]SessionRecord, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	entries, err := scanDirEntries(ctx, s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			// A store that has never been written to holds nothing. That is an
			// empty answer, not a failure.
			s.cache = map[string]sessionRecordCacheEntry{}
			return map[string]SessionRecord{}, nil
		}
		return nil, errors.Wrapf(ctx, err, "list session-record dir '%s' failed", s.dir)
	}
	if s.cache == nil {
		s.cache = map[string]sessionRecordCacheEntry{}
	}
	seen := make(map[string]struct{}, len(entries))
	rows := make(map[string]SessionRecord, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, errors.Wrap(ctx, ctx.Err(), "read session-record dir cancelled")
		}
		cached, ok := s.cachedRecordEntry(entry, seen)
		if !ok {
			continue
		}
		if cached.valid {
			rows[cached.record.SessionID] = cached.record
		}
	}
	s.dropVanishedCacheEntries(seen)
	return rows, nil
}

// cachedRecordEntry returns the cached record for one directory entry,
// re-reading it when its stamp changed. The bool is false for entries that are
// not record files.
func (s *sessionRecordStore) cachedRecordEntry(
	entry dirScanEntry,
	seen map[string]struct{},
) (sessionRecordCacheEntry, bool) {
	if entry.IsDir || !strings.HasSuffix(entry.Name, sessionRecordFileSuffix) {
		return sessionRecordCacheEntry{}, false
	}
	name := entry.Name
	seen[name] = struct{}{}
	stamp := sessionRecordFileStamp{size: entry.Size, modTime: entry.ModTime}
	cached, ok := s.cache[name]
	if ok && cached.stamp.equal(stamp) {
		return cached, true
	}
	cached, cacheable := s.readRecordFile(name, stamp)
	if cacheable {
		s.cache[name] = cached
	} else {
		delete(s.cache, name)
	}
	return cached, true
}

// dropVanishedCacheEntries removes cache entries whose file is no longer in
// the directory.
func (s *sessionRecordStore) dropVanishedCacheEntries(seen map[string]struct{}) {
	for name := range s.cache {
		if _, ok := seen[name]; !ok {
			delete(s.cache, name)
		}
	}
}

// readRecordFile reads and parses one record file, reporting whether the result
// may be cached. A read error is not cached so the next tick retries it; a
// parse failure is cached because the file is unchanged until its stamp moves.
func (s *sessionRecordStore) readRecordFile(
	name string,
	stamp sessionRecordFileStamp,
) (sessionRecordCacheEntry, bool) {
	content, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		if !os.IsNotExist(err) {
			glog.Warningf("read session-record file %s failed: %v", name, err)
		}
		return sessionRecordCacheEntry{stamp: stamp}, false
	}
	var record SessionRecord
	if err := json.Unmarshal(content, &record); err != nil {
		glog.Warningf("parse session-record file %s failed: %v", name, err)
		return sessionRecordCacheEntry{stamp: stamp}, true
	}
	if record.SessionID == "" {
		return sessionRecordCacheEntry{stamp: stamp}, true
	}
	return sessionRecordCacheEntry{stamp: stamp, record: record, valid: true}, true
}

// Run re-reads the directory on every tick, publishes any difference into the
// snapshot, prunes records past the retention bound, and signals subscribers.
//
// ⚠️ Retention bounds the SNAPSHOT and the directory, not liveness. A record
// past the freshness window is still a real record — it answers `stale`, and
// pruning at that boundary would collapse `absent` onto `stale`, the one
// distinction the read endpoints exist to keep.
func (s *sessionRecordStore) Run(ctx context.Context) error {
	scanTicker := time.NewTicker(sessionRecordWatchInterval)
	defer scanTicker.Stop()
	flushTicker := time.NewTicker(sessionRecordFlushInterval)
	defer flushTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Best effort: persist any deferred refresh before the process ends.
			s.flushPending(ctx, true)
			return nil
		case <-flushTicker.C:
			s.flushPending(ctx, false)
		case <-scanTicker.C:
			if err := s.tick(ctx); err != nil {
				// ⚠️ Fail-soft: an unwatchable directory costs freshness and
				// loses nothing, so the loop keeps ticking rather than exiting.
				glog.Warningf("session-record watch tick failed: %v", err)
			}
		}
	}
}

// flushPending writes deferred records whose durable observed_at is older than
// sessionRecordRefreshInterval (or every deferred record when force is set).
// A write failure is logged and the record stays pending for the next tick.
func (s *sessionRecordStore) flushPending(ctx context.Context, force bool) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if len(s.pending) == 0 {
		return
	}
	now := s.now.Now().Time()
	for sessionID, record := range s.pending {
		// On shutdown (force) the context is already cancelled and the flush is
		// the last thing the loop does; a mid-loop cancel stops only a tick flush.
		if !force && ctx.Err() != nil {
			return
		}
		if !force &&
			now.Sub(s.lastWriteAt[sessionID]) < sessionRecordRefreshInterval {
			continue
		}
		if err := s.writeRecordLocked(ctx, record); err != nil {
			glog.Warningf("flush session-record %s failed: %v", sessionID, err)
		}
	}
}

// tick performs one watch pass: flushes due deferred writes, re-reads the
// directory, publishes any difference into the snapshot and prunes records past
// the retention bound.
func (s *sessionRecordStore) tick(ctx context.Context) error {
	s.flushPending(ctx, false)
	rows, err := s.readAll(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "read session records failed")
	}
	now := s.now.Now()
	// ⚠️ writeMu then mu: WriteObserved holds writeMu across its publish, so a
	// write accepted while the scan was in flight is merged over the scan
	// (mergeWritesLocked) and cannot be overwritten by the older snapshot.
	s.writeMu.Lock()
	rows = s.mergeWritesLocked(rows)
	for sessionID, record := range rows {
		age := now.Sub(record.ObservedAt)
		if age > s.retention {
			delete(rows, sessionID)
			delete(s.lastRecord, sessionID)
			delete(s.pending, sessionID)
			if err := os.Remove(s.path(sessionID)); err != nil && !os.IsNotExist(err) {
				glog.Warningf("prune session-record file for %s failed: %v", sessionID, err)
			}
		}
	}
	s.mu.Lock()
	changed := !sameSessionRecords(s.rows, rows)
	s.rows = rows
	s.loaded = true
	s.mu.Unlock()
	s.writeMu.Unlock()
	if changed {
		s.notifier.Notify()
	}
	return nil
}

// sameSessionRecords reports whether two snapshots hold identical records.
func sameSessionRecords(left, right map[string]SessionRecord) bool {
	if len(left) != len(right) {
		return false
	}
	for sessionID, record := range left {
		other, ok := right[sessionID]
		if !ok {
			return false
		}
		if !sameSessionRecord(record, other) {
			return false
		}
	}
	return true
}

// sameSessionRecord reports whether two records carry the same values,
// including `observed_at`.
func sameSessionRecord(left, right SessionRecord) bool {
	return sameSessionRecordContent(left, right) &&
		left.ObservedAt.Time().Equal(right.ObservedAt.Time())
}

// sameSessionRecordContent reports whether two records carry the same values
// apart from `observed_at` — what a write compares to decide the file is
// already current.
//
// ⚠️ It compares the fields directly rather than marshalling both to JSON: the
// tick calls it for every record every interval (1,038 records on 2026-12-20),
// and two json.Marshal calls per record measured 0.04 s per 30 s of CPU. The
// comparison still covers every field a reader can see, including the pointer
// fields and the question's option slice.
func sameSessionRecordContent(left, right SessionRecord) bool {
	if left.SessionID != right.SessionID ||
		left.Role != right.Role ||
		left.Owner != right.Owner ||
		left.Task != right.Task ||
		left.Vault != right.Vault ||
		left.SessionType != right.SessionType ||
		left.Activity != right.Activity ||
		left.Composer != right.Composer ||
		left.TranscriptOffset != right.TranscriptOffset {
		return false
	}
	return sameSessionRecordLocation(left.Location, right.Location) &&
		sameSessionRecordQuestion(left.Question, right.Question) &&
		sameSessionRecordClosed(left.Closed, right.Closed)
}

func sameSessionRecordLocation(left, right *SessionRecordLocation) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func sameSessionRecordQuestion(left, right *SessionRecordQuestion) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.ID != right.ID ||
		left.Kind != right.Kind ||
		left.Text != right.Text ||
		left.Channel != right.Channel {
		return false
	}
	if (left.OpenedAt == nil) != (right.OpenedAt == nil) {
		return false
	}
	if left.OpenedAt != nil && !left.OpenedAt.Time().Equal(right.OpenedAt.Time()) {
		return false
	}
	if len(left.Options) != len(right.Options) {
		return false
	}
	for i := range left.Options {
		if left.Options[i] != right.Options[i] {
			return false
		}
	}
	return true
}

func sameSessionRecordClosed(left, right *SessionRecordClosed) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

// path resolves one session's file inside the store directory.
func (s *sessionRecordStore) path(sessionID string) string {
	return filepath.Join(s.dir, sessionID+sessionRecordFileSuffix)
}
