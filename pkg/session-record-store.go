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
// read that follows it never wait for a tick.
const sessionRecordWatchInterval = 2 * time.Second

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
	// 0750 rather than 0755: the directory is read only by this process and the
	// supervisor scripts running as the same user, and the records inside it
	// name each session's task and vault.
	if err := os.MkdirAll(s.dir, 0750); err != nil {
		return SessionRecord{}, errors.Wrapf(
			ctx, err, "create session-record dir '%s' failed", s.dir,
		)
	}
	content, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return SessionRecord{}, errors.Wrap(ctx, err, "marshal session record failed")
	}
	if err := s.writeAtomic(ctx, record.SessionID, content); err != nil {
		return SessionRecord{}, errors.Wrap(ctx, err, "write session record failed")
	}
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
	return record, nil
}

// writeAtomic writes the record to a temp file in the store directory and
// renames it over the target.
//
// ⚠️ The rename is load-bearing: a stream re-reads the directory on every wake,
// and a half-written file read at that moment would parse as absent — the one
// answer that authorises a caller to treat a live session as never having
// existed.
func (s *sessionRecordStore) writeAtomic(
	ctx context.Context,
	sessionID string,
	content []byte,
) error {
	temp, err := os.CreateTemp(s.dir, ".session-record-*.tmp")
	if err != nil {
		return errors.Wrapf(
			ctx, err, "create temp session-record file in '%s' failed", s.dir,
		)
	}
	tempName := temp.Name()
	// Best-effort cleanup: after a successful rename the temp name no longer
	// exists, and Remove's error is therefore not worth reporting.
	defer func() { _ = os.Remove(tempName) }()

	if _, err := temp.Write(content); err != nil {
		_ = temp.Close()
		return errors.Wrapf(ctx, err, "write temp session-record file '%s' failed", tempName)
	}
	if err := temp.Close(); err != nil {
		return errors.Wrapf(ctx, err, "close temp session-record file '%s' failed", tempName)
	}
	if err := os.Chmod(tempName, 0600); err != nil {
		return errors.Wrapf(ctx, err, "chmod temp session-record file '%s' failed", tempName)
	}
	target := s.path(sessionID)
	if err := os.Rename(tempName, target); err != nil {
		return errors.Wrapf(ctx, err, "rename session-record file to '%s' failed", target)
	}
	return nil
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
	return nil
}

// readAll scans the directory into a fresh snapshot map.
//
// ⚠️ A file that cannot be parsed is skipped with a log line rather than failing
// the listing, so one corrupt record cannot take the read path down — but the
// skip is logged, so it is visible rather than silent.
func (s *sessionRecordStore) readAll(ctx context.Context) (map[string]SessionRecord, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			// A store that has never been written to holds nothing. That is an
			// empty answer, not a failure.
			return map[string]SessionRecord{}, nil
		}
		return nil, errors.Wrapf(ctx, err, "list session-record dir '%s' failed", s.dir)
	}
	rows := make(map[string]SessionRecord, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, errors.Wrap(ctx, ctx.Err(), "read session-record dir cancelled")
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), sessionRecordFileSuffix) {
			continue
		}
		content, err := os.ReadFile(filepath.Join(s.dir, entry.Name()))
		if err != nil {
			glog.Warningf("read session-record file %s failed: %v", entry.Name(), err)
			continue
		}
		var record SessionRecord
		if err := json.Unmarshal(content, &record); err != nil {
			glog.Warningf("parse session-record file %s failed: %v", entry.Name(), err)
			continue
		}
		if record.SessionID == "" {
			continue
		}
		rows[record.SessionID] = record
	}
	return rows, nil
}

// Run re-reads the directory on every tick, publishes any difference into the
// snapshot, prunes records past the retention bound, and signals subscribers.
//
// ⚠️ Retention bounds the SNAPSHOT and the directory, not liveness. A record
// past the freshness window is still a real record — it answers `stale`, and
// pruning at that boundary would collapse `absent` onto `stale`, the one
// distinction the read endpoints exist to keep.
func (s *sessionRecordStore) Run(ctx context.Context) error {
	ticker := time.NewTicker(sessionRecordWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.tick(ctx); err != nil {
				// ⚠️ Fail-soft: an unwatchable directory costs freshness and
				// loses nothing, so the loop keeps ticking rather than exiting.
				glog.Warningf("session-record watch tick failed: %v", err)
			}
		}
	}
}

// tick performs one watch pass.
func (s *sessionRecordStore) tick(ctx context.Context) error {
	rows, err := s.readAll(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "read session records failed")
	}
	now := s.now.Now()
	for sessionID, record := range rows {
		age := now.Sub(record.ObservedAt)
		if age > s.retention {
			delete(rows, sessionID)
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
	if changed {
		s.notifier.Notify()
	}
	return nil
}

// sameSessionRecords reports whether two snapshots hold identical records.
//
// ⚠️ It compares the marshalled form rather than the structs, because
// SessionRecord carries a pointer field (`Question`) and is therefore not
// comparable with `==`. The marshalled form is also exactly what a reader would
// see, so a difference here is a difference the stream must send.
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

// sameSessionRecord reports whether two records would serialise identically.
func sameSessionRecord(left, right SessionRecord) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	if leftErr != nil || rightErr != nil {
		// An un-marshallable record cannot be compared; treat it as changed so
		// the stream re-sends rather than silently withholding an update.
		return false
	}
	return string(leftJSON) == string(rightJSON)
}

// path resolves one session's file inside the store directory.
func (s *sessionRecordStore) path(sessionID string) string {
	return filepath.Join(s.dir, sessionID+sessionRecordFileSuffix)
}
