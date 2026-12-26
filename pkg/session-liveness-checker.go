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
	"sync"
	"time"

	"github.com/bborbe/collection"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// sessionRegistryCacheWindow is how long one listing of the session registry
// is reused before the next caller re-reads it.
//
// Measured on the deployed board 2026-10-07 with /debug/pprof/profile (45 s
// under live poll load): the registry read path was 35.33 % of the process's
// CPU — the single largest application frame — because every read request took
// a fresh listing, and each listing is roughly 41 openat+read+close triples
// over `~/.claude/sessions`. The clients that drive it poll every 2 s, while
// the registry itself changes only when a session starts or exits, so nearly
// every one of those listings re-read bytes that had not moved.
//
// ⚠️ The window is NOT a correctness budget. `IsLive` re-lists fresh on a miss
// before it answers "gone", so a stale window can only ever delay a "gone",
// never cause one.
// ⚠️ 2 s since 2026-12-17: the wake pass asks IsLive for every ledger owner on
// every pass, and a 1 s window re-listed the registry ~30 times per 30 s —
// liveManagers + resolveFleetManager measured 0.11 s (2.03 % of samples) in the
// after8 profile. A stale window can only delay a "gone" by up to 2 s.
const sessionRegistryCacheWindow = libtime.Duration(2 * time.Second)

// freshListingWindow bounds how old a "fresh" listing may be when the registry
// directory itself has not changed.
//
// ⚠️ It exists because the fresh re-list ran on EVERY `IsLive` miss, and a dead
// producer misses forever. Measured 2026-11-05 on v0.67.4 with 56 live sessions
// and 57 registry files: a 45 s profile put `syscall.rawsyscalln` at 33 % of all
// CPU, every stack ending in `LiveSessionsFresh → list` — one stat per registry
// file per miss, from every reader whose items include a dead producer — and
// `ps -o pcpu=` read 28 % with a 5.76 % mean over two minutes.
//
// The directory's own mtime is the primary invalidation: a session registering
// creates a file, which moves the mtime, so a newly registered session is seen
// immediately. This ceiling covers the one case the mtime cannot: a pid reused
// by a new session whose registry file is rewritten in place. The worst case is
// therefore a new session reading "gone" for at most this long, against a
// re-list that otherwise ran continuously.
// ⚠️ 2 s since 2026-12-17 for the same wake-pass cost as
// sessionRegistryCacheWindow: the fresh re-list on an IsLive miss is cached for
// this long, and 1 s re-listed twice as often. The worst case — a new session
// on a reused pid reading "gone" — is still bounded by 2 s.
const freshListingWindow = libtime.Duration(2 * time.Second)

//counterfeiter:generate -o ../mocks/session-liveness-checker.go --fake-name SessionLivenessChecker . SessionLivenessChecker

// SessionLivenessChecker reports whether a long-lived producer's session is
// still registered and live.
//
// ⚠️ The schema requires this check but names no registry — a recorded silence.
// The registry read here is `~/.claude/sessions/<pid>.json`, whose entry is
// deleted when the session exits, so its presence is the authoritative
// live-vs-exited probe. It is a *host-local* probe: a session on another host
// reads as gone. That is the store's own resolution of the silence, not a
// schema value, and it is deliberately behind an interface so a remote probe
// can replace it without touching the store.
type SessionLivenessChecker interface {
	IsLive(ctx context.Context, sessionID string) bool
	Liveness(ctx context.Context, sessionID string) SessionLiveness
}

// SessionLiveness is the three-valued verdict of the liveness read: the
// session is live, its record is stale so the answer is unknown, or it is
// exited.
type SessionLiveness string

const (
	// LiveSessionLiveness is a fresh record whose activity is not exited, or a
	// registry listing that holds the session.
	LiveSessionLiveness SessionLiveness = "live"
	// UnknownSessionLiveness is a stale record (past the freshness window) or
	// a source that could not be read.
	UnknownSessionLiveness SessionLiveness = "unknown"
	// ExitedSessionLiveness is a record whose activity is exited, or a readable
	// registry that no longer holds the session.
	ExitedSessionLiveness SessionLiveness = "exited"
)

// NewSessionLivenessChecker creates a checker reading the given registry
// directory.
func NewSessionLivenessChecker(sessionsDir string) SessionLivenessChecker {
	return NewSessionLivenessCheckerWithClock(sessionsDir, libtime.NewCurrentDateTime())
}

// NewSessionLivenessCheckerWithClock creates a checker reading the given
// registry directory and measuring its cache window against the given clock.
func NewSessionLivenessCheckerWithClock(
	sessionsDir string,
	now libtime.CurrentDateTimeGetter,
) SessionLivenessChecker {
	return &sessionLivenessChecker{
		sessionsDir: sessionsDir,
		now:         now,
		entryStamps: map[string]registryEntryStamp{},
	}
}

// NewAlwaysLiveSessionLivenessChecker returns a checker that reports every
// session live, so no item's defaulted deadline is ever left unrenewed.
//
// ⚠️ This is the cluster backend's checker, and it exists because the registry
// the other constructor reads is host-local. `NewSessionLivenessChecker` reads
// `~/.claude/sessions/<pid>.json`, which names sessions on ONE host — a backend
// in a cluster reads every producer elsewhere as gone. The store already fails
// open when that directory is *absent* (an unreadable registry reads as live —
// see IsLive), so an ordinary container does not stop renewing by accident; but
// the guarantee must not rest on whether a path happens to exist. A container
// that creates `$HOME/.claude/sessions` — an emptyDir mount, or a base image
// that makes the directory — turns the registry *readable and empty*, and every
// producer is then read as gone. Wiring this checker makes the cluster's
// behaviour explicit rather than a side effect of the filesystem.
//
// ⚠️ Its effect is now the opposite of pruning: a liveness verdict no longer
// removes an item, it only decides whether a defaulted `expires_at` is pushed
// forward — so an always-live checker means a defaulted deadline on the cluster
// backend is renewed indefinitely. Items there are bounded by the answered
// sweep (`answered-max-age`) and by whatever `expires_at` a producer declares.
// That is the intended shape for a cluster backend — "the attention controller
// in the cluster only stores its attentions and makes them available for
// others" — and it is why the schema's dead-asker resolution stays a host-side
// concern rather than this one's.
func NewAlwaysLiveSessionLivenessChecker() SessionLivenessChecker {
	return &alwaysLiveSessionLivenessChecker{}
}

type alwaysLiveSessionLivenessChecker struct{}

// IsLive reports true for every id, including the empty one. This checker's
// whole contract is that nothing is dead, so a caller asking about an
// unresolvable producer is told live rather than pruned.
func (a *alwaysLiveSessionLivenessChecker) IsLive(_ context.Context, _ string) bool {
	return true
}

// PositivelyLive reports true for every id: this checker's whole contract is
// that every session is live, which is a deliberate live answer rather than the
// fail-open unknown of an unreadable registry.
func (a *alwaysLiveSessionLivenessChecker) PositivelyLive(
	_ context.Context,
	_ string,
) bool {
	return true
}

// Liveness reports live for every id, matching IsLive.
func (a *alwaysLiveSessionLivenessChecker) Liveness(
	_ context.Context,
	_ string,
) SessionLiveness {
	return LiveSessionLiveness
}

type sessionLivenessChecker struct {
	sessionsDir string
	now         libtime.CurrentDateTimeGetter
	// mu guards the cached listing below. ⚠️ Unlike the sibling cache in
	// provenanceResolver it IS held across the listing itself — see
	// LiveSessions for why.
	mu sync.Mutex
	// cached is the last listing, cachedReadable whether it could be read at
	// all, and cachedAt the clock reading at which it was taken. haveCached
	// separates "no listing yet" from a listing of an empty registry.
	cached         SessionIDs
	cachedReadable bool
	cachedAt       libtime.DateTime
	haveCached     bool
	// entryMu guards entryStamps. ⚠️ It is deliberately separate from mu:
	// LiveSessionsFresh calls list without holding mu, so a list that took mu
	// would deadlock against LiveSessions, which holds it across the call.
	entryMu sync.Mutex
	// entryStamps is the last-seen stamp of each registry file, so a listing
	// re-reads only the files that changed. See list for why it exists.
	entryStamps map[string]registryEntryStamp
	// freshMu guards the fresh listing below. It is separate from mu because
	// IsLive calls LiveSessionsFresh after LiveSessions has released mu, and
	// from entryMu because list takes entryMu itself.
	freshMu     sync.Mutex
	fresh       SessionIDs
	freshAt     libtime.DateTime
	freshDirMod int64
	haveFresh   bool
	// records and recordProjector serve the liveness read from the session
	// record. Nil keeps the registry-only behaviour.
	records         SessionRecordStore
	recordProjector SessionRecordProjector
}

// SetSessionRecords attaches the session-record store the liveness read is
// served from. It is called once at startup, before the checker is used.
func (s *sessionLivenessChecker) SetSessionRecords(
	records SessionRecordStore,
	projector SessionRecordProjector,
) {
	s.records = records
	s.recordProjector = projector
}

// registryEntryStamp is one registry file's size, modification time and the
// session id parsed from it. A file whose stamp is unchanged is not re-read.
type registryEntryStamp struct {
	size      int64
	modNano   int64
	sessionID string
}

// sessionRegistryEntry is one `<pid>.json` in the session registry. Three
// fields are read across the store: `SessionID` by the liveness check, and
// `SessionID`, `Name` and `NameSource` by the provenance resolver, which needs
// the name a session holds *now* to prove pane ownership and the source that
// says who chose that name before it renders it. One definition so the two
// readers cannot disagree about what an entry is.
//
// `Status` is the registry's own `idle` / `busy` / `waiting` / `shell` word,
// read by the gate computation. ⚠️ The JSON tag is `status` — the field the
// Python watcher reads — not a spelled-out variant.
type sessionRegistryEntry struct {
	SessionID  string `json:"sessionId"`
	Name       string `json:"name"`
	NameSource string `json:"nameSource"`
	Status     string `json:"status"` // idle / busy / waiting / shell
}

// SessionIDs is a collection of live session ids, as one listing of the
// registry produced them.
type SessionIDs []string

// Contains reports whether the collection holds the given session id. The empty
// id is never a member: no registry entry carries it, so a caller asking about
// it is told "not live" rather than matching an entry that recorded nothing.
func (s SessionIDs) Contains(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	return collection.Contains(s, sessionID)
}

// IsLive reports whether any registry entry carries this session id. The
// registry is authoritative: an entry is deleted on exit, so presence means
// live and absence means gone.
func (s *sessionLivenessChecker) IsLive(ctx context.Context, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	return s.Liveness(ctx, sessionID) != ExitedSessionLiveness
}

// Liveness is the tri-state liveness read. The session record is the source: a
// stored `activity: exited` reads exited (even past the freshness window), a
// fresh record reads live, and a stale record reads unknown — a record past the
// window is a snapshot, never a statement about now. Only a session with NO
// record falls back to the registry listing: a readable listing that holds the
// session reads live, a readable listing that does not reads exited, and an
// unreadable registry reads unknown. An unreadable record store reads unknown.
func (s *sessionLivenessChecker) Liveness(
	ctx context.Context,
	sessionID string,
) SessionLiveness {
	if sessionID == "" {
		return UnknownSessionLiveness
	}
	if verdict, ok := s.livenessFromRecord(ctx, sessionID); ok {
		return verdict
	}
	ids, readable := s.LiveSessions(ctx)
	if !readable {
		// An unreadable registry cannot prove a session is dead. Reporting
		// "gone" here would sweep every legitimate item the moment the store
		// ran somewhere the registry is absent — so an unreadable registry
		// reads as unknown, never exited.
		return UnknownSessionLiveness
	}
	if ids.Contains(sessionID) {
		return LiveSessionLiveness
	}
	// The listing above may be a cached one up to sessionRegistryCacheWindow
	// old, and a session that registered inside that window is absent from it.
	// Answering "gone" from a stale listing is the one wrong answer this cache
	// could produce, so a miss re-lists fresh before it commits to it.
	fresh, freshReadable := s.LiveSessionsFresh(ctx)
	if !freshReadable {
		return UnknownSessionLiveness
	}
	if fresh.Contains(sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

// livenessFromRecord answers the liveness verdict from the session record when
// a record exists. ok is false only when no record store is wired or the
// session has no record, so the caller falls back to the registry listing.
func (s *sessionLivenessChecker) livenessFromRecord(
	ctx context.Context,
	sessionID string,
) (SessionLiveness, bool) {
	if s.records == nil || s.recordProjector == nil {
		return UnknownSessionLiveness, false
	}
	record, ok, err := s.records.Get(ctx, sessionID)
	if err != nil {
		glog.Warningf("session liveness record read failed for %s: %v", sessionID, err)
		return UnknownSessionLiveness, true
	}
	if !ok {
		return UnknownSessionLiveness, false
	}
	// Check the STORED activity before projection: Project rewrites a stale
	// record's activity to `unknown`, which would lose a terminal `exited`.
	if record.Activity == ExitedSessionRecordActivity {
		return ExitedSessionLiveness, true
	}
	read := s.recordProjector.Project(record)
	if read.Live {
		return LiveSessionLiveness, true
	}
	// A stale record reads unknown — a record past the window is a snapshot, not
	// a statement about now, and the registry does not override it.
	return UnknownSessionLiveness, true
}

// PositivelyLive reports whether the registry PROVES the session live: the
// listing was readable AND holds the id. Unlike IsLive it does NOT treat an
// unreadable registry as live — that is "unknown", and callers that act on a
// live answer (clearing a held card's session-ended wait) must not act on an
// unknown one.
//
// ⚠️ It reads ONLY the fresh listing: a cached HIT can still name a session
// that exited inside the 2 s cache window, and acting on it would clear a held
// card's wait for a session that is already gone. The fresh listing re-reads
// whenever the registry directory's mtime changed (an exit removes its file).
func (s *sessionLivenessChecker) PositivelyLive(ctx context.Context, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	fresh, readable := s.LiveSessionsFresh(ctx)
	if !readable {
		return false
	}
	return fresh.Contains(sessionID)
}

// LiveSessions lists every session id the registry holds, serving a listing
// taken within sessionRegistryCacheWindow when one is held and re-listing
// otherwise.
//
// ⚠️ The mutex IS held across the listing, and that is the one place this file
// departs from the sibling cache in provenanceResolver. The listing is a
// bounded local directory walk — no subprocess, no network — so holding the
// lock costs a bounded read, and it is what stops N concurrent pollers turning
// one stale window into N simultaneous listings: the stampede this cache exists
// to remove. provenanceResolver releases its lock across its refresh because
// that refresh runs a subprocess with a multi-second timeout.
func (s *sessionLivenessChecker) LiveSessions(ctx context.Context) (SessionIDs, bool) {
	now := s.now.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.haveCached && now.Sub(s.cachedAt) < sessionRegistryCacheWindow {
		return s.cached, s.cachedReadable
	}
	ids, readable := s.list(ctx)
	s.cached = ids
	s.cachedReadable = readable
	// ⚠️ Stamped AFTER the listing returns, not from the `now` read at entry.
	// Stamping at entry would make the window cover the listing itself, so a
	// slow listing would publish an already-expired snapshot.
	s.cachedAt = s.now.Now()
	s.haveCached = true
	return ids, readable
}

// LiveSessionsFresh lists the registry without consulting the cache. It
// publishes nothing: a fresh read must leave the cache as it found it, so this
// cannot be turned into a cache-poisoning path.
//
// "Fresh" means "reflects every registry change": the result is reused only
// while the directory's mtime is unchanged and it is younger than
// freshListingWindow. See freshListingWindow for why the reuse exists.
func (s *sessionLivenessChecker) LiveSessionsFresh(ctx context.Context) (SessionIDs, bool) {
	dirMod, dirOK := s.registryDirMod()
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	now := s.now.Now()
	// ⚠️ A negative age (the clock stepped backwards) is not "young": it would
	// otherwise extend the reuse indefinitely.
	age := now.Sub(s.freshAt)
	if dirOK && s.haveFresh && s.freshDirMod == dirMod &&
		age >= 0 && age < freshListingWindow {
		return s.fresh, true
	}
	// ⚠️ complete comes back from THIS listing, never from shared state: a
	// concurrent LiveSessions listing could otherwise overwrite it between the
	// listing and the read, and an incomplete listing would be cached.
	ids, readable, complete := sessionRegistryLister(ctx, s)
	if !dirOK || !readable || !complete {
		// An unstattable directory proves nothing about what changed, and an
		// incomplete listing must be retried, so neither is cached.
		s.haveFresh = false
		return ids, readable
	}
	s.fresh = ids
	s.freshAt = s.now.Now()
	s.freshDirMod = dirMod
	s.haveFresh = true
	return ids, readable
}

// registryDirMod returns the registry directory's modification time.
func (s *sessionLivenessChecker) registryDirMod() (int64, bool) {
	info, err := os.Stat(s.sessionsDir)
	if err != nil {
		// Without the stamp the fresh listing cannot be reused, so CPU returns
		// to a listing per miss; say so rather than regress silently.
		glog.V(3).Infof("stat session registry %s failed: %v", s.sessionsDir, err)
		return 0, false
	}
	return info.ModTime().UnixNano(), true
}

// sessionRegistryLister runs one full listing. ⚠️ It is a package variable so a
// spec can count listings: the fresh cache's claim is that an unchanged
// directory is not re-listed, and a count cannot be asserted against a call the
// spec cannot see. Same seam shape as sessionRegistryFileReader.
var sessionRegistryLister = func(ctx context.Context, s *sessionLivenessChecker) (SessionIDs, bool, bool) {
	return s.listResolved(ctx)
}

// list reads every session id the registry holds, in one pass. It is the ONLY
// place Readdirnames is called on the registry, so a read of the store pays one
// listing rather than one per item.
//
// The second result is false when the registry could not be read at all — an
// absent directory, an unopenable one, or a failed listing. That is a distinct
// answer from an empty set: an empty readable registry proves every session is
// gone, while an unreadable one proves nothing and reads as live.
//
// ⚠️ The ctx parameter is unused, and the signature is kept anyway: it is the
// single body both halves of the listing capability share — LiveSessions and
// LiveSessionsFresh — so it carries their shape rather than a shape this body
// needs. Dropping it would make the two callers adapt instead.
func (s *sessionLivenessChecker) list(ctx context.Context) (SessionIDs, bool) {
	ids, readable, _ := s.listResolved(ctx)
	return ids, readable
}

// listResolved is list plus a third result: whether every registry file was
// resolved. stampOf leaves an unreadable entry out so the next listing retries
// it, which is why only a complete listing may be reused as a fresh one.
//
//nolint:unparam // ctx is fixed by the listing capability's signature, not by this body
func (s *sessionLivenessChecker) listResolved(ctx context.Context) (SessionIDs, bool, bool) {
	// The registry is opened as an os.Root so every read is confined beneath
	// it — the entry names come from ReadDir, but scoping the handle makes the
	// confinement structural rather than an assumption about those names.
	root, err := os.OpenRoot(s.sessionsDir)
	if err != nil {
		glog.Warningf("session registry %s unreadable: %v", s.sessionsDir, err)
		return nil, false, false
	}
	defer root.Close()

	entries, err := root.Open(".")
	if err != nil {
		glog.Warningf("session registry %s unreadable: %v", s.sessionsDir, err)
		return nil, false, false
	}
	defer entries.Close()

	names, err := entries.Readdirnames(-1)
	if err != nil {
		glog.Warningf("session registry %s listing failed: %v", s.sessionsDir, err)
		return nil, false, false
	}
	ids := make(SessionIDs, 0, len(names))
	s.entryMu.Lock()
	defer s.entryMu.Unlock()
	next := make(map[string]registryEntryStamp, len(names))
	complete := true
	for _, name := range names {
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		stamp, ok := s.stampOf(root, name, next)
		if !ok {
			complete = false
			continue
		}
		if stamp.sessionID == "" {
			continue
		}
		ids = append(ids, stamp.sessionID)
	}
	s.entryStamps = next
	return ids, true, complete
}

// stampOf returns one registry file's stamp, reusing the cached session id when
// the file's size and modification time are unchanged.
//
// ⚠️ It exists because the listing is not cheap and is not rare. `IsLive`
// re-lists the registry on every miss so a session that registered inside the
// cache window is not wrongly reported gone, and every attention read whose
// items include a dead producer is a miss. Reading and JSON-decoding every
// registry file each time was 19 % of all allocation — 172 MB per ten minutes,
// 70 % of it through this one function — for a directory whose files change
// only when a session starts, renames itself or exits.
//
// ⚠️ An entry that cannot be read or parsed is left out of `next` rather than
// stamped, so a transient failure is retried on the following listing instead
// of being cached until the file happens to change.
func (s *sessionLivenessChecker) stampOf(
	root *os.Root,
	name string,
	next map[string]registryEntryStamp,
) (registryEntryStamp, bool) {
	info, err := root.Stat(name)
	if err != nil {
		return registryEntryStamp{}, false
	}
	stamp := registryEntryStamp{size: info.Size(), modNano: info.ModTime().UnixNano()}
	if prev, ok := s.entryStamps[name]; ok &&
		prev.size == stamp.size && prev.modNano == stamp.modNano {
		stamp.sessionID = prev.sessionID
		next[name] = stamp
		return stamp, true
	}
	sessionID, ok := s.entrySessionID(root, name)
	if !ok {
		return registryEntryStamp{}, false
	}
	stamp.sessionID = sessionID
	next[name] = stamp
	return stamp, true
}

// sessionRegistryFileReader reads one registry file.
//
// ⚠️ It is a package variable rather than a direct os.Root.ReadFile so a spec
// can count the reads one listing performs. The stamp cache's whole claim is
// that a repeat listing re-reads only the files that changed, and a claim about
// a count cannot be asserted against a reader the spec cannot see.
var sessionRegistryFileReader = func(root *os.Root, name string) ([]byte, error) {
	return root.ReadFile(name)
}

// entrySessionID reads one registry entry and returns the session id it
// carries. ok is false for an unreadable file, an unparseable one, or one that
// records no session id — none of which contributes an id to the listing.
func (s *sessionLivenessChecker) entrySessionID(root *os.Root, name string) (string, bool) {
	content, err := sessionRegistryFileReader(root, name)
	if err != nil {
		glog.V(3).Infof("read session registry entry %s failed: %v", name, err)
		return "", false
	}
	var entry sessionRegistryEntry
	if err := json.Unmarshal(content, &entry); err != nil {
		glog.V(3).Infof("parse session registry entry %s failed: %v", name, err)
		return "", false
	}
	if entry.SessionID == "" {
		return "", false
	}
	return entry.SessionID, true
}

// sessionsDirFromEnv resolves the registry directory, honouring an override so
// the store can be pointed at a different host's registry mount.
func sessionsDirFromEnv() string {
	if value := os.Getenv("SESSIONS_DIR"); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "sessions")
}

// NewSessionLivenessCheckerFromEnv creates a checker reading the registry
// directory from SESSIONS_DIR, falling back to ~/.claude/sessions.
func NewSessionLivenessCheckerFromEnv(ctx context.Context) (SessionLivenessChecker, error) {
	dir := sessionsDirFromEnv()
	if dir == "" {
		return nil, errors.New(ctx, "resolve sessions dir failed")
	}
	return NewSessionLivenessChecker(dir), nil
}
