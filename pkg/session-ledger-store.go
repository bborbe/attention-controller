// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// sessionLedgerBucketName is the bucket the spawn ledger lives in.
//
// ⚠️ It is a SEPARATE bucket from the attention-item store, and that separation
// is load-bearing rather than tidy. The two have different lifetimes — an item
// is closed and eventually swept, a ledger row is permanent — and a shared
// bucket would make any future sweep over one a candidate sweep over the other.
// The bucket's key is `session_id`, never `agent_id`; see SessionLedgerEntry
// for why the latter cannot be a key at all.
var sessionLedgerBucketName = libkv.NewBucketName("session-ledger")

//counterfeiter:generate -o ../mocks/session-ledger-store.go --fake-name SessionLedgerStore . SessionLedgerStore

// SessionLedgerStore is the spawn ledger's read and write path.
//
// ⚠️ **It answers IDENTITY, never LIVENESS.** Nothing here consults a clock or
// a heartbeat, and `List` returns rows whose `status` says `running` for
// workers that died days ago — 1480 of the 1891 rows the legacy ledger holds
// say exactly that, because nothing closes an entry whose supervisor went away.
// A caller that needs liveness reads the heartbeat store BESIDE this one and
// joins on `session_id`; the split is the same one `worker-sessions.mjs` and
// `registry-rehydrate.mjs` already make on the Node side.
type SessionLedgerStore interface {
	// Post records one spawn, replacing any row that session already holds. A
	// session is spawned once, so it has one row and not a history.
	Post(ctx context.Context, entry SessionLedgerEntry) error
	// Patch merges the named fields into the row for one session, leaving every
	// field the patch does not name exactly as its owner wrote it. The bool is
	// false when no row exists — the same `absent` answer Get gives, so a caller
	// can tell "never spawned" from "spawned and patched".
	//
	// ⚠️ **It exists because Post REPLACES a whole row.** The worker a manager
	// stops is often the one it did NOT spawn, so a stop recorded through Post by
	// an adopting server would rebuild the row from identity alone and blank
	// everything the owner had written — the loss the supervisor's single-writer
	// guard prevents by refusing the write altogether, at the cost of never
	// recording the stop. Merging is what lets the write land without the loss.
	Patch(
		ctx context.Context,
		sessionID string,
		patch SessionLedgerPatch,
	) (SessionLedgerEntry, bool, error)
	// Get returns the row for one session id. The bool is false when no row
	// exists — a distinct answer from a row that exists and is stale, which is
	// what lets a reader tell `absent` from `ended`.
	Get(ctx context.Context, sessionID string) (SessionLedgerEntry, bool, error)
	// List returns every row the store holds, in no guaranteed order.
	//
	// ⚠️ The caller must not modify the returned slice — it is shared with the
	// next reader, because a cache hit hands back the same backing array rather
	// than a copy. Callers that need to sort or filter must copy first; the ones
	// in this repo only range over it, which is why the cache can be shared at
	// all. A write replaces the slice wholesale (copy-on-write) rather than
	// mutating it, so a slice already handed out stays a stable snapshot.
	List(ctx context.Context) (SessionLedgerEntries, error)
	// ListJSON writes List's rows to w as the encoded JSON body the list endpoint
	// answers. It streams from a per-row cache that every write updates in place,
	// so a read allocates nothing and a write re-encodes only the row it changed.
	//
	// ⚠️ All fallible work — listing on a cold cache, and marshaling any row whose
	// bytes are not yet cached — happens BEFORE the first byte is written, so a
	// caller can still answer an error status. A write failure after the body has
	// begun is returned, but the status is already sent.
	ListJSON(ctx context.Context, w io.Writer, join SessionIDSet) error
	// ListJSONIdentity writes the identity projection of every row to w: the same
	// population as ListJSON, each row reduced to the six fields
	// SessionLedgerIdentityProjection declares.
	//
	// ⚠️ It exists because a caller that counts five dimensions has no use for the
	// other twenty fields — `result` alone is 75.39 % of the whole body. The cache
	// keeps the projected bytes beside the whole-row ones, so a read allocates
	// nothing and a write re-encodes only the row it changed.
	ListJSONIdentity(ctx context.Context, w io.Writer, join SessionIDSet) error
	// ListJSONTick writes the tick projection of every row to w: the same
	// population as ListJSON, each row reduced to the five fields
	// SessionLedgerTickProjection declares.
	//
	// ⚠️ It exists because claude-supervisor's flagged tick reads five fields of
	// every row once a minute and nothing else — the ~8.6 MB body is almost all
	// `result` payloads the tick never decodes. The cache keeps the projected
	// bytes beside the identity and whole-row ones, so a read allocates nothing
	// and a write re-encodes only the row it changed.
	ListJSONTick(ctx context.Context, w io.Writer, join SessionIDSet) error
	// Import adds the rows that are not already present and returns how many it
	// added. See the implementation for why it is idempotent.
	Import(ctx context.Context, entries SessionLedgerEntries) (int, error)
}

// sessionLedgerStore is the libkv-backed implementation.
type sessionLedgerStore struct {
	db      libkv.DB
	entries libkv.StoreTx[string, SessionLedgerEntry]
	cache   *ledgerListCache
	// writeMu serializes the DB commit and the cache update that follows it, so
	// the cache is updated in the SAME order the DB commits. Without it, two
	// concurrent writes to one session_id each commit under bbolt's own writer
	// lock and then update the cache outside it, and a later commit's cache update
	// can be overtaken by an earlier one's — leaving the cache serving a stale row
	// until the next write to any row. Reads do not take it; they take the cache
	// mutex.
	writeMu sync.Mutex
	// now and retention bound what List SERVES, without deleting anything.
	//
	// ⚠️ A filter, not a prune, and the difference is load-bearing: `Get` still
	// answers for a row outside the window, so `absent` and `ended` stay
	// distinguishable — the distinction `docs/session-ledger.md` says a `404`
	// authorises a caller to act on. A prune would collapse "never spawned" into
	// "spawned, then deleted", which is a different and worse answer.
	//
	// retention <= 0 serves every row, which is the behaviour before this bound
	// existed and is what a store built for the import command keeps.
	now       libtime.CurrentDateTimeGetter
	retention time.Duration
}

// ledgerListCache holds the decoded rows and their per-row encoded bytes.
//
// ⚠️ **It exists because the list endpoint is polled far more often than the
// ledger changes, and each response is huge.** Every supervisor script and
// manager loop reads the whole ledger on a timer; by 2026-12-08 the store served
// 8,329 rows as a 19 MB body, and the endpoint was polled two to three times a
// second. Re-listing and re-encoding that body on every poll was the process's
// largest single allocation source — measured 2026-12-08 at 33.7 % of a ten-minute
// alloc_space delta (9.8 GB of 29 GB) — and it drove the GC share the goal's SC2
// bounds.
//
// ⚠️ **The cost is the size of a rebuild, not the frequency of reads, so the cache
// removes the rebuild rather than the read.** A full rebuild re-listed every row
// from BoltDB and re-encoded all 8,329 with the reflection encoder — ~244 MB of
// allocation per rebuild. This cache keeps the decoded rows AND the marshaled
// bytes of every row, so a write re-encodes only the row it touched and a read
// writes the cached bytes straight to the response. A read now allocates nothing;
// a write allocates one row plus a copy-on-write of the row slice.
//
// ⚠️ **The decoded rows carry no payload.** `Result` and `ParkedPermission` are
// `json.RawMessage`, and a `List` row is read for ownership and liveness — its
// session id, status, mode and timestamps. Nothing reads either payload off a
// `List` row; they are written by the importer and served to callers from the
// encoded fragments, which keep them. Holding them here as well put a second copy
// of every row's payload in memory for the collector to walk: measured
// 2026-12-11 at 35.70 MB of a 109.88 MB live heap (32.49 %), the single largest
// retainer in the process, on a daemon whose GC mark phase was 58.28 % of CPU.
// The snapshot is therefore stored with both fields nil — see `cacheEntry`.
//
// ⚠️ **The generation counter is what makes the cache safe, not the mutex.** A
// List that started before a write would otherwise publish rows that predate it,
// and the next reader would be answered a ledger missing the write. Every write
// bumps the generation, and a list is only stored if the generation it was read
// under is still current — so a racing write costs one cache miss, never a stale
// answer.
type ledgerListCache struct {
	mu        sync.Mutex
	gen       uint64
	loaded    bool                 // entries have been listed at least once
	entries   SessionLedgerEntries // immutable snapshot, replaced wholesale on write; payloads nil
	frags     [][]byte             // entries[i]'s marshaled JSON; nil when a write invalidated it
	fragments map[string][]byte    // session_id -> marshaled row, payloads included
	// identityFrags and identityFragments hold the same rows reduced to the six
	// identity fields, beside the whole-row bytes rather than instead of them.
	//
	// ⚠️ **They are separate because the projection is a different body, not a
	// filtered view of this one** — the whole-row fragments carry `result`, which
	// the projection must not, and a caller that wants the projection must not pay
	// to marshal the payload first. One canonical projection means one extra slice
	// and one extra map, not a cache keyed by requested field lists.
	identityFrags     [][]byte          // entries[i]'s marshaled projection
	identityFragments map[string][]byte // session_id -> marshaled projection
	// tickFrags and tickFragments hold the same rows reduced to the five tick
	// fields, beside the identity and whole-row bytes for the same reason: the
	// tick projection is a different body, not a filtered view of this one.
	tickFrags     [][]byte          // entries[i]'s marshaled tick projection
	tickFragments map[string][]byte // session_id -> marshaled tick projection
}

// cacheEntry returns the row as the cache keeps it: the two raw JSON payloads
// dropped. They are served from the encoded fragments, never from the decoded
// snapshot, and no `List` caller reads them — so retaining them here only held a
// second copy of every row's payload for the collector to mark.
//
// `Get` does not use this cache and still returns the payloads, as does the list
// endpoint, whose body is streamed from the fragments.
func cacheEntry(entry SessionLedgerEntry) SessionLedgerEntry {
	entry.Result = nil
	entry.ParkedPermission = nil
	return entry
}

// loadEntries returns the cached rows, the generation they were read under, and
// whether the store has been listed at all. `loaded` is distinct from
// `entries != nil`: an empty ledger is a real, cached answer (`[]`), not "never
// listed", and folding the two would re-list an empty store on every poll.
func (c *ledgerListCache) loadEntries() (SessionLedgerEntries, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries, c.gen, c.loaded
}

// storeEntries caches a freshly listed snapshot, only when no write landed since
// it was read. A write that landed first has already updated the cache, and this
// pre-write snapshot must not overwrite it.
//
// It encodes every row before dropping its payload, because the fragments are the
// only copy of `Result` / `ParkedPermission` this cache keeps, and it returns the
// rows as the cache holds them — payloads nil — so the caller that populated the
// cache and the callers that read it see the same shape.
func (c *ledgerListCache) storeEntries(
	ctx context.Context,
	gen uint64,
	entries SessionLedgerEntries,
) SessionLedgerEntries {
	stripped := make(SessionLedgerEntries, len(entries))
	fragments := make(map[string][]byte, len(entries))
	frags := make([][]byte, len(entries))
	identityFragments := make(map[string][]byte, len(entries))
	identityFrags := make([][]byte, len(entries))
	tickFragments := make(map[string][]byte, len(entries))
	tickFrags := make([][]byte, len(entries))
	for i, entry := range entries {
		select {
		case <-ctx.Done():
			return entries
		default:
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			// Hand the caller the rows it already had rather than a snapshot with
			// holes in it, and leave the cache untouched so the next read re-lists
			// and re-encodes there.
			return entries
		}
		fragments[entry.SessionID] = encoded
		frags[i] = encoded
		// The projection is encoded from the FULL entry, before cacheEntry strips
		// the payloads, so the two caches are built from one pass over the row.
		projected, err := json.Marshal(entry.IdentityProjection())
		if err != nil {
			// Same all-or-nothing rule as the whole-row encode above: hand back the
			// rows the caller already had and leave the cache untouched, rather than
			// publish a projection with holes in it.
			return entries
		}
		identityFragments[entry.SessionID] = projected
		identityFrags[i] = projected
		tickProjected, terr := json.Marshal(entry.TickProjection())
		if terr != nil {
			// Same all-or-nothing rule as the whole-row and identity encodes
			// above: hand back the rows the caller already had and leave the
			// cache untouched rather than publish a projection with holes.
			return entries
		}
		tickFragments[entry.SessionID] = tickProjected
		tickFrags[i] = tickProjected
		stripped[i] = cacheEntry(entry)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return stripped
	}
	c.entries = stripped
	c.loaded = true
	c.frags = frags
	c.fragments = fragments
	c.identityFrags = identityFrags
	c.identityFragments = identityFragments
	c.tickFrags = tickFrags
	c.tickFragments = tickFragments
	return stripped
}

// snapshotFrags returns the ordered marshaled bytes of every row, building and
// caching them on first use. The returned slice is shared with the next reader
// and must not be modified; a write replaces it wholesale rather than mutating it,
// so a reader that already holds it streams a consistent point-in-time view.
func (c *ledgerListCache) snapshotFrags(ctx context.Context) ([][]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fragsLocked(ctx)
}

// snapshotEntriesAndFrags returns the cached rows and their encoded bytes from the
// SAME snapshot, under one lock.
//
// ⚠️ Two separate reads are not equivalent. `snapshotFrags` and `List` can land on
// different generations — a write between them replaces the snapshot wholesale — and
// pairing `frags[i]` with `entries[i]` across the two hands one row another row's
// body. The window filter needs both, so it takes them together.
func (c *ledgerListCache) snapshotEntriesAndFrags(
	ctx context.Context,
) (SessionLedgerEntries, [][]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded {
		return nil, nil, false, nil
	}
	frags, ok, err := c.fragsLocked(ctx)
	if err != nil || !ok {
		return nil, nil, false, err
	}
	return c.entries, frags, true, nil
}

// fragsLocked builds (and caches) the encoded body aligned with c.entries. The
// caller must hold c.mu.
func (c *ledgerListCache) fragsLocked(ctx context.Context) ([][]byte, bool, error) {
	if !c.loaded {
		return nil, false, nil
	}
	if c.frags != nil {
		return c.frags, true, nil
	}
	if len(c.entries) > 0 && c.fragments == nil {
		c.fragments = make(map[string][]byte, len(c.entries))
	}
	frags := make([][]byte, len(c.entries))
	for i, entry := range c.entries {
		select {
		case <-ctx.Done():
			return nil, false, errors.Wrap(
				ctx,
				ctx.Err(),
				"build session ledger list body cancelled",
			)
		default:
		}
		frag, ok := c.fragments[entry.SessionID]
		if !ok {
			// ⚠️ Do not encode here. `c.entries` is the payload-stripped snapshot,
			// so an encoding built from it would silently drop `Result` and
			// `ParkedPermission` from the list body. Every row the cache holds was
			// encoded by storeEntries or by the write that followed it, so a miss
			// means the map and the snapshot disagree: drop the snapshot and let the
			// next read re-list, which re-encodes every row in full.
			c.loaded = false
			c.entries = nil
			c.fragments = nil
			return nil, false, nil
		}
		frags[i] = frag
	}
	c.frags = frags
	return frags, true, nil
}

// snapshotIdentityFrags returns the ordered marshaled projections, building and
// caching them on first use.
//
// ⚠️ **A miss here is encodable, unlike a miss in snapshotFrags.** The whole-row
// body must not be rebuilt from `c.entries` because that snapshot is
// payload-stripped, so a rebuild would silently drop `Result`. The projection
// carries no payload field by construction, so the same snapshot is a sound
// source and a miss costs one encode rather than a full re-list.
// ⚠️ **It returns the entries it built the fragments from, and that is the fix
// for a real race.** The caller used to take `entries` from
// snapshotEntriesAndFrags and the bytes from this method — two locks — so an
// `upsert` landing between them kept `loaded` true and rebuilt `identityFrags`
// for a NEWER snapshot, leaving the window to pair old entries with new
// fragments and filter the wrong rows. One critical section makes the pair
// consistent by construction.
// snapshotIdentityFrags returns the ordered marshaled identity projections,
// building and caching them on first use.
func (c *ledgerListCache) snapshotIdentityFrags(
	ctx context.Context,
) (SessionLedgerEntries, [][]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotProjectedFragsLocked(
		ctx,
		"identity",
		&c.identityFrags,
		&c.identityFragments,
		func(entry SessionLedgerEntry) ([]byte, error) {
			return json.Marshal(entry.IdentityProjection())
		},
	)
}

// snapshotTickFrags returns the ordered marshaled tick projections, building
// and caching them on first use.
func (c *ledgerListCache) snapshotTickFrags(
	ctx context.Context,
) (SessionLedgerEntries, [][]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotProjectedFragsLocked(
		ctx,
		"tick",
		&c.tickFrags,
		&c.tickFragments,
		func(entry SessionLedgerEntry) ([]byte, error) {
			return json.Marshal(entry.TickProjection())
		},
	)
}

// snapshotProjectedFragsLocked returns the ordered marshaled projections for
// one closed projection, building and caching them on first use. The caller
// holds c.mu.
//
// ⚠️ **A miss here is encodable, unlike a miss in snapshotFrags.** The
// whole-row body must not be rebuilt from `c.entries` because that snapshot is
// payload-stripped, so a rebuild would silently drop `Result`. A projection
// carries no payload field by construction, so the same snapshot is a sound
// source and a miss costs one encode rather than a full re-list.
// ⚠️ **It returns the entries it built the fragments from, and that is the fix
// for a real race.** The caller used to take `entries` from
// snapshotEntriesAndFrags and the bytes from this method — two locks — so an
// `upsert` landing between them kept `loaded` true and rebuilt `identityFrags`
// for a NEWER snapshot, leaving the window to pair old entries with new
// fragments and filter the wrong rows. One critical section makes the pair
// consistent by construction.
func (c *ledgerListCache) snapshotProjectedFragsLocked(
	ctx context.Context,
	name string,
	fragsSlot *[][]byte,
	fragmentsSlot *map[string][]byte,
	project func(SessionLedgerEntry) ([]byte, error),
) (SessionLedgerEntries, [][]byte, bool, error) {
	if !c.loaded {
		return nil, nil, false, nil
	}
	if *fragsSlot != nil {
		return c.entries, *fragsSlot, true, nil
	}
	if len(c.entries) > 0 && *fragmentsSlot == nil {
		*fragmentsSlot = make(map[string][]byte, len(c.entries))
	}
	frags := make([][]byte, len(c.entries))
	for i, entry := range c.entries {
		select {
		case <-ctx.Done():
			return nil, nil, false, errors.Wrap(
				ctx,
				ctx.Err(),
				"build session ledger "+name+" body cancelled",
			)
		default:
		}
		frag, ok := (*fragmentsSlot)[entry.SessionID]
		if !ok {
			encoded, err := project(entry)
			if err != nil {
				return nil, nil, false, errors.Wrap(
					ctx,
					err,
					"encode session ledger "+name+" row failed",
				)
			}
			(*fragmentsSlot)[entry.SessionID] = encoded
			frag = encoded
		}
		frags[i] = frag
	}
	*fragsSlot = frags
	return c.entries, frags, true, nil
}

// upsert applies a Post to the cache: it replaces the row's slot, or inserts it
// in session_id order, and caches its freshly marshaled bytes. It is copy-on-write
// because List hands the entries slice to callers that range over it outside the
// lock — mutating it in place would be a data race.
//
// A write that lands while the cache is still cold (never listed) only bumps the
// generation: the next List lists and finds the row, which is cheaper and safer
// than reconstructing the whole set from one write.
func (c *ledgerListCache) upsert(entry SessionLedgerEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.frags = nil
	c.identityFrags = nil
	c.tickFrags = nil
	if !c.loaded {
		return
	}
	c.entries = upsertSorted(c.entries, cacheEntry(entry))
	c.setFragmentLocked(entry)
}

// replace applies a Patch to the cache: it swaps the row in place, keeping the
// list order (a patch never changes the key). A row the cache does not hold is a
// disagreement with the store, so the snapshot is dropped and the next read
// re-lists rather than serving a list that omits the patched row.
func (c *ledgerListCache) replace(sessionID string, entry SessionLedgerEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.frags = nil
	c.identityFrags = nil
	c.tickFrags = nil
	if !c.loaded {
		return
	}
	idx := sort.Search(len(c.entries), func(i int) bool {
		return c.entries[i].SessionID >= sessionID
	})
	if idx >= len(c.entries) || c.entries[idx].SessionID != sessionID {
		c.loaded = false
		c.entries = nil
		c.fragments = nil
		return
	}
	next := make(SessionLedgerEntries, len(c.entries))
	copy(next, c.entries)
	next[idx] = cacheEntry(entry)
	c.entries = next
	c.setFragmentLocked(entry)
}

// setFragmentLocked caches the row's marshaled bytes, or drops the fragment map
// when the row cannot be marshaled so the next read rebuilds it (and surfaces the
// error there).
func (c *ledgerListCache) setFragmentLocked(entry SessionLedgerEntry) {
	if c.fragments == nil {
		return
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		c.fragments = nil
		return
	}
	c.fragments[entry.SessionID] = encoded
	// The projections are updated in the same breath, so a write never leaves the
	// caches disagreeing about which row is current.
	if c.identityFragments == nil {
		return
	}
	projected, perr := json.Marshal(entry.IdentityProjection())
	if perr != nil {
		c.identityFragments = nil
		return
	}
	c.identityFragments[entry.SessionID] = projected
	if c.tickFragments == nil {
		return
	}
	tickProjected, terr := json.Marshal(entry.TickProjection())
	if terr != nil {
		c.tickFragments = nil
		return
	}
	c.tickFragments[entry.SessionID] = tickProjected
}

// invalidate drops the whole cache and bumps the generation. Used by the rare
// writes (Import) whose effect on the set is cheaper to re-list than to apply row
// by row.
func (c *ledgerListCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.loaded = false
	c.entries = nil
	c.frags = nil
	c.fragments = nil
	c.identityFrags = nil
	c.identityFragments = nil
	c.tickFrags = nil
	c.tickFragments = nil
}

// upsertSorted returns a copy of entries with entry inserted or replaced,
// preserving the lexicographic session_id order BoltDB's List yields.
func upsertSorted(entries SessionLedgerEntries, entry SessionLedgerEntry) SessionLedgerEntries {
	idx := sort.Search(len(entries), func(i int) bool {
		return entries[i].SessionID >= entry.SessionID
	})
	if idx < len(entries) && entries[idx].SessionID == entry.SessionID {
		next := make(SessionLedgerEntries, len(entries))
		copy(next, entries)
		next[idx] = entry
		return next
	}
	next := make(SessionLedgerEntries, len(entries)+1)
	copy(next, entries[:idx])
	next[idx] = entry
	copy(next[idx+1:], entries[idx:])
	return next
}

// NewSessionLedgerStore creates a store over the given database.
//
// ⚠️ It takes a `libkv.DB` rather than a directory, so the ledger shares the
// process's single BoltDB handle. A second handle on the same file is what
// BoltDB refuses, and the refusal arrives as a lock timeout rather than a
// readable error — the same reason NewAttentionStore is constructed this way.
func NewSessionLedgerStore(db libkv.DB) SessionLedgerStore {
	return NewSessionLedgerStoreWithRetention(db, nil, 0)
}

// NewSessionLedgerStoreWithRetention creates a store whose LIST BODY carries only
// the rows inside retention, measured against now.
//
// ⚠️ `List` is NOT filtered — it has three internal consumers that are not the
// endpoint (the owner-tier spawner chain, the manager wake job, the provenance
// join), and bounding them would drop a live session out of card routing. The
// window is applied in `listFragments`, the only path that builds the HTTP body.
// The rows stay in the store and Get still resolves one outside the window. A zero
// retention serves everything.
func NewSessionLedgerStoreWithRetention(
	db libkv.DB,
	now libtime.CurrentDateTimeGetter,
	retention time.Duration,
) SessionLedgerStore {
	if now == nil {
		now = libtime.NewCurrentDateTime()
	}
	return &sessionLedgerStore{
		db:        db,
		entries:   libkv.NewStoreTx[string, SessionLedgerEntry](sessionLedgerBucketName),
		cache:     &ledgerListCache{},
		now:       now,
		retention: retention,
	}
}

// SessionIDSet is the set of session ids another store reports as live — the
// session registry joined with the heartbeat. The ledger store cannot see
// liveness, so the LIST caller supplies this set at request time and the window
// keeps a row whose id is in it however old its spawn is.
//
// It is a plain set rather than a slice because the filter is a membership test
// per row, and the list is polled two to three times a second.
type SessionIDSet map[string]struct{}

// LiveSessionIDProvider reports the session ids another store knows to be live:
// the session registry joined with the heartbeat. The list handler supplies the
// result to the ledger store at request time so a row whose session is still
// alive is kept however old its spawn is.
//
// ⚠️ It is read per request, never cached by the store: a store-held set would
// need a setter, and the store's three internal `List` consumers must keep
// seeing every row unbounded, so the join belongs to the LIST path only.
type LiveSessionIDProvider interface {
	LiveSessionIDs(ctx context.Context) (SessionIDSet, error)
}

// withinRetention keeps a row the window would otherwise drop when it ended
// inside the window, or when its session is still live by another store's
// account.
//
// ⚠️ A row with a null `ended_at` and a spawn older than the window IS dropped
// by the age test alone, even when the heartbeat still reports the session
// alive (measured 2026-12-13: one such id, `9f23b011-…`, spawned 2026-11-26,
// `ended_at` null, still heartbeating). The store cannot see liveness — that
// lives in the heartbeat and the registry — so `join` carries the ids those two
// stores report and a row whose session id is in it is kept regardless of age.
//
// ⚠️ **`spawned_at` alone is the wrong key.** A resumed session keeps its
// original spawn time, so a session spawned seventeen days ago and resumed today
// would vanish from the list while the registry still holds it — measured
// 2026-12-13: 38 registry ∪ heartbeat ids had a row older than the 336 h window,
// one of them a live resumed session. `ended_at` is the row's last activity, so a
// row whose `ended_at` is inside the window is kept however old its spawn is.
//
// This still FILTERS rather than prunes, and `Get` is untouched, so a row outside
// the window stays resolvable and `absent` and `ended` remain different answers.
func (s *sessionLedgerStore) withinRetention(
	entries SessionLedgerEntries,
	join SessionIDSet,
) SessionLedgerEntries {
	if s.retention <= 0 || s.now == nil {
		return entries
	}
	cutoff := s.now.Now().Time().Add(-s.retention)
	// ⚠️ No capacity hint: the window keeps a small fraction of the store, so
	// preallocating len(entries) would allocate a full-store-sized slice on every
	// ListJSON call to hold the few rows that survive.
	var kept SessionLedgerEntries
	for _, entry := range entries {
		// ⚠️ Liveness wins over age. A row that never closed has no recent
		// timestamp to be kept by, however recently it heartbeated, so the join
		// is checked FIRST and an id in it is kept without consulting the clock.
		if _, live := join[entry.SessionID]; live {
			kept = append(kept, entry)
			continue
		}
		if entry.SpawnedAt.Time().After(cutoff) {
			kept = append(kept, entry)
			continue
		}
		if entry.EndedAt != nil && entry.EndedAt.Time().After(cutoff) {
			kept = append(kept, entry)
		}
	}
	return kept
}

// Post stores one row, keyed by its session id.
func (s *sessionLedgerStore) Post(ctx context.Context, entry SessionLedgerEntry) error {
	if err := entry.Validate(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate session ledger entry failed")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	err := s.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		if err := s.entries.Add(ctx, tx, entry.SessionID, entry); err != nil {
			return errors.Wrap(ctx, err, "add session ledger entry failed")
		}
		return nil
	})
	if err != nil {
		return errors.Wrap(ctx, err, "post session ledger entry failed")
	}
	s.cache.upsert(entry)
	return nil
}

// Patch merges the given fields into the row for one session id.
//
// ⚠️ **The read and the write share one transaction, and that is load-bearing
// rather than tidy.** A merge is a read-modify-write, so a read outside the
// transaction would let two patches that arrive together each merge into the
// pre-write row and the later one silently drop the earlier one's field — the same
// lost update the endpoint exists to prevent, reintroduced inside the store.
func (s *sessionLedgerStore) Patch(
	ctx context.Context,
	sessionID string,
	patch SessionLedgerPatch,
) (SessionLedgerEntry, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var merged SessionLedgerEntry
	found := false
	err := s.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		merged = SessionLedgerEntry{}
		found = false
		got, err := s.entries.Get(ctx, tx, sessionID)
		if err != nil {
			// ⚠️ A missing key is a NORMAL answer here, not an error — the same
			// rule Get states, and the reason this reports `found` instead of
			// folding absence into the error branch. A patch against a row that was
			// never spawned is `absent` (404), not a failure.
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "get session ledger entry failed")
		}
		next, err := patch.Apply(ctx, *got)
		if err != nil {
			return err
		}
		// ⚠️ The MERGED row is validated even though the patch alone is not.
		// `Post` validates every row it stores, so skipping this would make PATCH
		// the one route able to write a row the store's own readers cannot use:
		// clearing `spawned_at` would sort the row to the epoch and make every
		// age-based read wrong in the same direction.
		if err := next.Validate(ctx); err != nil {
			return errors.Wrapf(
				ctx,
				ErrSessionLedgerPatchInvalid,
				"merged row would be invalid: %v",
				err,
			)
		}
		if err := s.entries.Add(ctx, tx, sessionID, next); err != nil {
			return errors.Wrap(ctx, err, "add session ledger entry failed")
		}
		merged = next
		found = true
		return nil
	})
	if err != nil {
		return SessionLedgerEntry{}, false, err
	}
	if found {
		s.cache.replace(sessionID, merged)
	}
	return merged, found, nil
}

// Get returns the row for one session id.
func (s *sessionLedgerStore) Get(
	ctx context.Context,
	sessionID string,
) (SessionLedgerEntry, bool, error) {
	var entry SessionLedgerEntry
	found := false
	err := s.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		got, err := s.entries.Get(ctx, tx, sessionID)
		if err != nil {
			// ⚠️ A missing key is a NORMAL answer here, not an error: the
			// endpoint's whole contract is that `absent` and `ended` are
			// different answers. Folding it into the error branch would make the
			// 404 indistinguishable from a store failure.
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "get session ledger entry failed")
		}
		entry = *got
		found = true
		return nil
	})
	if err != nil {
		return SessionLedgerEntry{}, false, errors.Wrap(ctx, err, "get session ledger entry failed")
	}
	return entry, found, nil
}

// List returns every row the store holds, from the cache unless it is cold.
//
// ⚠️ **The caller must not modify the returned slice** — it is shared with the
// next reader, and a write replaces it wholesale rather than mutating it, so a
// slice already handed out stays a stable snapshot.
//
// ⚠️ **It is cached for the same reason ListJSON is, and the read it removes was
// the larger one.** The provenance resolver calls List once per page refresh to
// build its `session id -> mode` map, and that read decodes every row: measured
// 2026-11-03 at 37.6 % of all allocation — 654 MB per ten minutes — for a ledger
// that changes only when a session posts. The cache is kept current across writes
// (see ledgerListCache), so the whole read is dropped rather than merely the
// unchanged-list case.
func (s *sessionLedgerStore) List(ctx context.Context) (SessionLedgerEntries, error) {
	cached, gen, ok := s.cache.loadEntries()
	if ok {
		return cached, nil
	}
	var entries SessionLedgerEntries
	err := s.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		got, err := s.entries.List(ctx, tx)
		if err != nil {
			return errors.Wrap(ctx, err, "list session ledger entries failed")
		}
		entries = got
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list session ledger entries failed")
	}
	// ⚠️ The window is NOT applied here. `List` has three internal consumers that
	// are not the list endpoint — the owner-tier spawner chain
	// (`owner-tier.go`), the manager wake job (`manager-wake-job.go`) and the
	// provenance join (`provenance.go`) — and a bound applied here would drop a
	// live long-running session out of card routing and the board's mode map. The
	// window belongs to the HTTP body, so it is applied in `listFragments`.
	return s.cache.storeEntries(ctx, gen, entries), nil
}

// ledgerListBufPool reuses the list stream's write buffer across requests, so a
// read allocates no body buffer at all — allocating a fresh 64 KB per read would
// put ~0.3–1 % back on the ListJSON share the fix exists to remove.
var ledgerListBufPool = sync.Pool{
	New: func() any { return bufio.NewWriterSize(io.Discard, 64*1024) },
}

// ListJSON writes the encoded List body to w, streaming the cached per-row bytes
// so a read allocates nothing and a write re-encodes only the row it changed.
//
// The bytes are identical to what `libhttp.SendJSONResponse` writes for the same
// rows — a compact array, each element marshaled exactly as `json.Marshal` does,
// with the trailing newline `json.NewEncoder.Encode` adds — so serving it changes
// no byte a caller receives.
func (s *sessionLedgerStore) ListJSON(
	ctx context.Context,
	w io.Writer,
	join SessionIDSet,
) error {
	frags, err := s.listFragments(ctx, join)
	if err != nil {
		return err
	}
	return writeLedgerFragments(ctx, w, frags)
}

// ListJSONIdentity writes the identity projection of every row to w, streaming
// the cached projected bytes so a read allocates nothing and a write re-encodes
// only the row it changed.
//
// ⚠️ **The body is a compact array of the same rows, not an object wrapping
// them** — so a caller's `jq 'length'` answers the same question on both URLs,
// which is what lets a row-count comparison police the projection's population.
func (s *sessionLedgerStore) ListJSONIdentity(
	ctx context.Context,
	w io.Writer,
	join SessionIDSet,
) error {
	frags, err := s.listIdentityFragments(ctx, join)
	if err != nil {
		return err
	}
	return writeLedgerFragments(ctx, w, frags)
}

// ListJSONTick writes the tick projection of every row to w, streaming the
// cached projected bytes so a read allocates nothing and a write re-encodes only
// the row it changed. The framing is writeLedgerFragments' — a compact array of
// the same rows, so a caller's `jq 'length'` answers the same question on every
// URL.
func (s *sessionLedgerStore) ListJSONTick(
	ctx context.Context,
	w io.Writer,
	join SessionIDSet,
) error {
	frags, err := s.listTickFragments(ctx, join)
	if err != nil {
		return err
	}
	return writeLedgerFragments(ctx, w, frags)
}

// writeLedgerFragments writes the encoded rows to w as the list endpoint's body:
// a compact array with the trailing newline `json.NewEncoder.Encode` adds.
//
// It is shared by the whole-row and projected paths because the framing must be
// identical — a caller compares the two bodies byte for byte when no projection
// is asked for, and compares their lengths when one is.
func writeLedgerFragments(ctx context.Context, w io.Writer, frags [][]byte) error {
	bw, ok := ledgerListBufPool.Get().(*bufio.Writer)
	if !ok {
		bw = bufio.NewWriterSize(io.Discard, 64*1024)
	}
	bw.Reset(w)
	defer func() {
		bw.Reset(io.Discard)
		ledgerListBufPool.Put(bw)
	}()
	if _, err := bw.WriteString("["); err != nil {
		return errors.Wrap(ctx, err, "write session ledger list body failed")
	}
	for i, frag := range frags {
		if i > 0 {
			if err := bw.WriteByte(','); err != nil {
				return errors.Wrap(ctx, err, "write session ledger list body failed")
			}
		}
		if _, err := bw.Write(frag); err != nil {
			return errors.Wrap(ctx, err, "write session ledger list body failed")
		}
	}
	if _, err := bw.WriteString("]\n"); err != nil {
		return errors.Wrap(ctx, err, "write session ledger list body failed")
	}
	if err := bw.Flush(); err != nil {
		return errors.Wrap(ctx, err, "flush session ledger list body failed")
	}
	return nil
}

// listFragments returns the ordered marshaled rows, listing once on a cold cache.
//
// A cold cache can race a write: the write sees an unlisted cache and only bumps
// the generation, so the list it interrupts is discarded. Retrying is what turns
// that race into a cache miss instead of an error — the second list runs under the
// post-write generation and stores cleanly.
// listFragments returns the encoded rows the LIST ENDPOINT serves, in the cache's
// order. It is the only place the retention window is applied: `List` stays
// unfiltered because its internal consumers (owner-tier, the manager wake job, the
// provenance join) must keep seeing every row — bounding them would drop a live
// long-running session out of card routing.
func (s *sessionLedgerStore) listFragments(
	ctx context.Context,
	join SessionIDSet,
) ([][]byte, error) {
	for attempt := 0; attempt < 3; attempt++ {
		entries, frags, ok, err := s.cache.snapshotEntriesAndFrags(ctx)
		if err != nil {
			return nil, errors.Wrap(ctx, err, "build session ledger list body failed")
		}
		if !ok {
			if _, err := s.List(ctx); err != nil {
				return nil, errors.Wrap(ctx, err, "build session ledger list body failed")
			}
			continue
		}
		return s.windowedFragments(entries, frags, join), nil
	}
	return nil, errors.Errorf(ctx, "session ledger list cache did not load")
}

// listIdentityFragments returns the ordered marshaled projections, listing once
// on a cold cache. The retry has the same shape as listFragments and for the
// same reason: a write that lands mid-list bumps the generation and discards the
// list it interrupted, and retrying turns that race into a cache miss.
func (s *sessionLedgerStore) listIdentityFragments(
	ctx context.Context,
	join SessionIDSet,
) ([][]byte, error) {
	for attempt := 0; attempt < 3; attempt++ {
		entries, frags, ok, err := s.cache.snapshotIdentityFrags(ctx)
		if err != nil {
			return nil, errors.Wrap(ctx, err, "build session ledger identity body failed")
		}
		if !ok {
			if _, err := s.List(ctx); err != nil {
				return nil, errors.Wrap(ctx, err, "build session ledger identity body failed")
			}
			continue
		}
		// ⚠️ The SAME retention window the whole-array body applies. Without it the
		// projection would serve rows the whole array has already dropped, and the
		// population comparison that catches a truncated route would invert — the
		// projection would read LARGER than the array it is a subset of.
		return s.windowedFragments(entries, frags, join), nil
	}
	return nil, errors.Errorf(ctx, "session ledger identity cache did not load")
}

// listTickFragments returns the ordered marshaled tick projections, listing once
// on a cold cache. The retry has the same shape as listFragments and for the
// same reason: a write that lands mid-list bumps the generation and discards the
// list it interrupted, and retrying turns that race into a cache miss.
func (s *sessionLedgerStore) listTickFragments(
	ctx context.Context,
	join SessionIDSet,
) ([][]byte, error) {
	for attempt := 0; attempt < 3; attempt++ {
		entries, frags, ok, err := s.cache.snapshotTickFrags(ctx)
		if err != nil {
			return nil, errors.Wrap(ctx, err, "build session ledger tick body failed")
		}
		if !ok {
			if _, err := s.List(ctx); err != nil {
				return nil, errors.Wrap(ctx, err, "build session ledger tick body failed")
			}
			continue
		}
		// The SAME retention window the whole-array body applies, so the
		// projection's population stays a subset of the array's.
		return s.windowedFragments(entries, frags, join), nil
	}
	return nil, errors.Errorf(ctx, "session ledger tick cache did not load")
}

// windowedFragments keeps the fragments whose row is inside the window, in the
// cache's order. A retention of zero means no window, so the whole set is served.
func (s *sessionLedgerStore) windowedFragments(
	entries SessionLedgerEntries,
	frags [][]byte,
	join SessionIDSet,
) [][]byte {
	if s.retention <= 0 || s.now == nil {
		return frags
	}
	kept := s.withinRetention(entries, join)
	keep := make(map[string]struct{}, len(kept))
	for _, entry := range kept {
		keep[entry.SessionID] = struct{}{}
	}
	out := make([][]byte, 0, len(keep))
	for i, entry := range entries {
		if i >= len(frags) {
			break
		}
		if _, ok := keep[entry.SessionID]; ok {
			out = append(out, frags[i])
		}
	}
	return out
}

// Import adds the rows that are not already present.
//
// ⚠️ **It is idempotent by `session_id`, and that is the criterion rather than a
// nicety.** The one-time migration runs against a directory the supervisor is
// still writing to, so a second run — a retry after a partial failure, or an
// operator re-running it by hand — must add zero rows rather than duplicate the
// ledger under itself. Presence is decided by the key alone, so a re-import of
// a CHANGED row is skipped rather than applied: the endpoint is the source of
// truth once the switch lands, and an import that could overwrite it would let
// a stale file undo a live write.
//
// ⚠️ `added` is reset inside the transaction body, and the reset is DEFENSIVE rather
// than load-bearing. The justification this comment carried ("`db.Update` may run the
// closure more than once on a write conflict") is FALSE and was corrected 2026-10-14:
// `boltkv.Update` calls bbolt's `db.Update`, which runs its closure exactly once and
// does not retry. It is kept because counting outside the body would be wrong the day a
// retry is introduced, but it must not be read as a description of bbolt's behaviour
// today.
func (s *sessionLedgerStore) Import(
	ctx context.Context,
	entries SessionLedgerEntries,
) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	added := 0
	err := s.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		added = 0
		for _, entry := range entries {
			if err := entry.Validate(ctx); err != nil {
				return errors.Wrap(ctx, err, "validate session ledger entry failed")
			}
			_, err := s.entries.Get(ctx, tx, entry.SessionID)
			switch {
			case err == nil:
				continue
			case !isNotFound(err):
				return errors.Wrap(ctx, err, "get existing session ledger entry failed")
			}
			if err := s.entries.Add(ctx, tx, entry.SessionID, entry); err != nil {
				return errors.Wrap(ctx, err, "add session ledger entry failed")
			}
			added++
		}
		return nil
	})
	if err != nil {
		return 0, errors.Wrap(ctx, err, "import session ledger entries failed")
	}
	if added > 0 {
		s.cache.invalidate()
	}
	return added, nil
}
