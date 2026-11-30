// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"
	"time"

	"github.com/bborbe/errors"
)

// ManagerHold is one gate held off the board while its manager can still
// answer it.
//
// ⚠️ The hold is a DELAY, not a filter: the card is posted when the window
// expires, whether or not the manager engaged. A hold that could silently drop
// a gate would trade a slow card for a lost one.
type ManagerHold struct {
	// Record is the event that would otherwise have been pushed.
	Record EventIngestRecord
	// Manager is the session the gate was held for.
	Manager string
	// Reason is why this gate belongs to a manager rather than to the board.
	Reason string
	// HeldAt is when the hold started; the expiry window is measured from it,
	// never from the latest re-read of the same event.
	HeldAt time.Time
}

// ManagerInflight is a hold removed from the waiting set and being posted. It
// keeps the hold record so a restart can restore it, and records whether a
// close arrived during the post.
type ManagerInflight struct {
	Hold   ManagerHold `json:"hold"`
	Closed bool        `json:"closed"`
}

// ManagerHoldState is the durable form of the book.
type ManagerHoldState struct {
	// Holds are gates still waiting for their window.
	Holds map[string]ManagerHold `json:"holds"`
	// Inflight are gates removed for posting. Presence means "post in
	// progress"; Closed means a close arrived during it.
	Inflight map[string]ManagerInflight `json:"inflight"`
}

// ManagerHoldStore persists the book. A nil store is legal and means "in
// memory only" — the shape the unit tests use.
type ManagerHoldStore interface {
	// Load returns the persisted book, or an empty one when nothing is stored.
	Load(ctx context.Context) (ManagerHoldState, error)
	// Save writes the whole book atomically.
	Save(ctx context.Context, state ManagerHoldState) error
}

// ManagerHoldBook holds gates off the board until their window expires.
//
// ⚠️ It is DURABLE. A hold is a delay, and a delay a restart erases was never a
// delay: the ingest advances its cursor when a gate is held, so an in-memory
// hold lost to a restart is a gate dropped with no card ever shown. Every
// mutation is persisted before it returns, and an in-flight claim is restored
// to the waiting set on load so a crash between the claim and the post cannot
// lose the gate.
//
// ⚠️ Claim/FinishClaim make the hold a delay and never a filter. A snapshot —
// list the expired holds, post them, take them — cannot close the
// close-vs-release window. So the release arm CLAIMS a hold (moves it to
// in-flight, persisted), posts it, and FINISHES the claim (removes it,
// persisted). A Close during the post is recorded with MarkClosed and read by
// FinishClaim, so the poster retires what it just posted.
//
// ⚠️ The mutex is held across the store write, so a mutation is atomic AND
// durable. That serialises Hold/Close against each other, but only per HELD
// gate (a subset of records), and each write is one Bolt commit — the ingest
// pass is not disk-serialised per record, only per gate it decides to hold.
type ManagerHoldBook interface {
	// Hold records a gate held for a manager. A repeated hold of the same id is
	// a no-op (the first clock wins). An error means the hold was not persisted,
	// so the caller must NOT advance past the record.
	Hold(ctx context.Context, itemID string, hold ManagerHold) error
	// Take removes and returns a still-held gate (the ingest's close path).
	Take(ctx context.Context, itemID string) (ManagerHold, bool, error)
	// Claim removes and returns the OLDEST expired hold, moving it to in-flight
	// (persisted). false means no hold is expired.
	Claim(ctx context.Context, now time.Time, window time.Duration) (ManagerHold, bool, error)
	// Restore returns a claimed hold to the waiting set after a failed post,
	// unless a close was recorded during it — then the gate is answered and the
	// hold is dropped.
	Restore(ctx context.Context, hold ManagerHold) error
	// MarkClosed records a close that arrived during the item's in-flight post.
	// false means the item was not in flight (the caller delegates the close).
	MarkClosed(ctx context.Context, itemID string) (bool, error)
	// WasClosed reports whether a close arrived during the item's post.
	WasClosed(itemID string) bool
	// FinishClaim ends the in-flight post and reports whether a close arrived.
	FinishClaim(ctx context.Context, itemID string) (bool, error)
	// Len returns how many gates are waiting (in-flight are not counted).
	Len() int
}

// NewManagerHoldBook creates the book, loading any persisted state and
// restoring in-flight claims to the waiting set so a restart retries them.
func NewManagerHoldBook(ctx context.Context, store ManagerHoldStore) (ManagerHoldBook, error) {
	state := ManagerHoldState{
		Holds:    map[string]ManagerHold{},
		Inflight: map[string]ManagerInflight{},
	}
	if store != nil {
		loaded, err := store.Load(ctx)
		if err != nil {
			return nil, errors.Wrap(ctx, err, "load manager hold book failed")
		}
		if loaded.Holds != nil {
			state.Holds = loaded.Holds
		}
		if loaded.Inflight != nil {
			state.Inflight = loaded.Inflight
		}
	}
	// ⚠️ Restore in-flight claims on load. A claim is removed from Holds and
	// moved to Inflight before the post, so a crash leaves it in Inflight with
	// no live poster. It must be retried (Closed=false) or dropped (Closed=true
	// — the manager answered during the post). A re-post the store already has is
	// deduped on the dedup key, so "posted exactly once" holds.
	for itemID, inflight := range state.Inflight {
		delete(state.Inflight, itemID)
		if inflight.Closed {
			continue
		}
		if _, exists := state.Holds[itemID]; !exists {
			state.Holds[itemID] = inflight.Hold
		}
	}
	book := &managerHoldBook{store: store, state: state}
	// Persist the recovery so a crash during startup does not re-restore.
	if store != nil {
		if err := store.Save(ctx, book.snapshot()); err != nil {
			return nil, errors.Wrap(ctx, err, "persist manager hold recovery failed")
		}
	}
	return book, nil
}

type managerHoldBook struct {
	mutex sync.Mutex
	store ManagerHoldStore
	state ManagerHoldState
}

// snapshot returns a copy of the state for persistence.
func (b *managerHoldBook) snapshot() ManagerHoldState {
	holds := make(map[string]ManagerHold, len(b.state.Holds))
	for k, v := range b.state.Holds {
		holds[k] = v
	}
	inflight := make(map[string]ManagerInflight, len(b.state.Inflight))
	for k, v := range b.state.Inflight {
		inflight[k] = v
	}
	return ManagerHoldState{Holds: holds, Inflight: inflight}
}

// persist writes the current state. Caller holds the mutex.
func (b *managerHoldBook) persist(ctx context.Context) error {
	if b.store == nil {
		return nil
	}
	if err := b.store.Save(ctx, b.snapshot()); err != nil {
		return errors.Wrap(ctx, err, "persist manager hold book failed")
	}
	return nil
}

// Hold records a gate held for a manager, keeping the first hold's clock.
func (b *managerHoldBook) Hold(ctx context.Context, itemID string, hold ManagerHold) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if _, claimed := b.state.Inflight[itemID]; claimed {
		return nil
	}
	if _, exists := b.state.Holds[itemID]; exists {
		return nil
	}
	b.state.Holds[itemID] = hold
	return b.persist(ctx)
}

// Take removes and returns a still-held gate.
func (b *managerHoldBook) Take(
	ctx context.Context,
	itemID string,
) (ManagerHold, bool, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	hold, exists := b.state.Holds[itemID]
	if !exists {
		return ManagerHold{}, false, nil
	}
	delete(b.state.Holds, itemID)
	if err := b.persist(ctx); err != nil {
		return ManagerHold{}, false, err
	}
	return hold, true, nil
}

// Claim removes and returns the oldest expired hold, moving it to in-flight.
func (b *managerHoldBook) Claim(
	ctx context.Context,
	now time.Time,
	window time.Duration,
) (ManagerHold, bool, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	oldestID := ""
	var oldest ManagerHold
	for itemID, hold := range b.state.Holds {
		if now.Sub(hold.HeldAt) < window {
			continue
		}
		if oldestID == "" || hold.HeldAt.Before(oldest.HeldAt) {
			oldestID, oldest = itemID, hold
		}
	}
	if oldestID == "" {
		return ManagerHold{}, false, nil
	}
	delete(b.state.Holds, oldestID)
	b.state.Inflight[oldestID] = ManagerInflight{Hold: oldest, Closed: false}
	if err := b.persist(ctx); err != nil {
		return ManagerHold{}, false, err
	}
	return oldest, true, nil
}

// Restore returns a claimed hold to the waiting set after a failed post, or
// drops it when a close was recorded during the post.
func (b *managerHoldBook) Restore(ctx context.Context, hold ManagerHold) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	itemID := hold.Record.ItemID
	inflight, claimed := b.state.Inflight[itemID]
	delete(b.state.Inflight, itemID)
	if claimed && inflight.Closed {
		return b.persist(ctx)
	}
	if _, exists := b.state.Holds[itemID]; !exists {
		b.state.Holds[itemID] = hold
	}
	return b.persist(ctx)
}

// MarkClosed records a close that arrived during the item's in-flight post.
func (b *managerHoldBook) MarkClosed(ctx context.Context, itemID string) (bool, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	inflight, claimed := b.state.Inflight[itemID]
	if !claimed {
		return false, nil
	}
	inflight.Closed = true
	b.state.Inflight[itemID] = inflight
	if err := b.persist(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// WasClosed reports whether a close arrived during the item's in-flight post.
func (b *managerHoldBook) WasClosed(itemID string) bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.state.Inflight[itemID].Closed
}

// FinishClaim ends the in-flight post, reporting whether a close arrived.
func (b *managerHoldBook) FinishClaim(ctx context.Context, itemID string) (bool, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	closed := b.state.Inflight[itemID].Closed
	delete(b.state.Inflight, itemID)
	if err := b.persist(ctx); err != nil {
		return closed, err
	}
	return closed, nil
}

// Len returns how many gates are waiting.
func (b *managerHoldBook) Len() int {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return len(b.state.Holds)
}

// Compile-time guard.
var _ ManagerHoldBook = (*managerHoldBook)(nil)
