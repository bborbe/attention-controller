// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"sync"
	"time"
)

// ManagerHold is one gate held off the board while its manager can still
// answer it.
//
// ⚠️ The hold is a DELAY, not a filter: the card is posted when the window
// expires, whether or not the manager engaged. That is the Python watcher's
// contract and it is kept here — a hold that could silently drop a gate would
// trade a slow card for a lost one.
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

// ManagerHoldBook holds gates off the board until their window expires.
//
// ⚠️ It is an interface with a mutex-guarded implementation because two jobs
// touch it from different goroutines: the ingest adds (and closes) a hold, the
// release arm claims and finishes one. A map shared without a lock is the shape
// that loses a gate in the window between "expired" and "posted".
//
// ⚠️ The Claim/FinishClaim pair is what makes the hold a delay and never a
// filter. A SNAPSHOT — list the expired holds, post them, take them — cannot
// close the close-vs-release window: a Close landing between the snapshot and
// the post is never seen (a ghost card the manager already answered), and a
// hold removed before its post fails is a lost card. So the release arm instead
// CLAIMS a hold (removes it under the lock and marks it in flight), posts it
// outside the lock, and FINISHES the claim under the lock. A Close arriving in
// between either takes a still-held gate or records itself with MarkClosed; the
// poster reads that record with FinishClaim and retires what it just posted.
type ManagerHoldBook interface {
	// Hold records a gate held for a manager. A repeated hold of the same id is
	// a no-op: the first hold keeps its original clock, so a re-read of the
	// same event cannot extend the window indefinitely.
	Hold(itemID string, hold ManagerHold)
	// Take removes and returns a still-held gate. It is the ingest's path: a
	// gate that has not been claimed is resolved by taking it.
	Take(itemID string) (ManagerHold, bool)
	// Claim atomically removes and returns the OLDEST hold whose window has run
	// out, marking it in flight. It is false when no hold is expired.
	Claim(now time.Time, window time.Duration) (ManagerHold, bool)
	// Restore returns a claimed hold to the book after its post failed, unless a
	// Close recorded it while the post was in flight — then the gate is answered
	// and the hold is dropped rather than re-posted.
	Restore(hold ManagerHold)
	// MarkClosed records a close that arrived while its gate's post was in
	// flight. It reports whether the item was in fact in flight; a close of a
	// gate that was never claimed is not recorded (the caller delegates it).
	MarkClosed(itemID string) bool
	// WasClosed reports whether a close arrived during the item's in-flight
	// post. It never clears the mark; FinishClaim owns that.
	WasClosed(itemID string) bool
	// FinishClaim ends the in-flight post and reports whether a close arrived
	// during it. The caller retires the card it just posted when this is true.
	FinishClaim(itemID string) bool
	// Len returns how many gates are currently held. A gate being posted is no
	// longer held, so it is not counted.
	Len() int
}

// NewManagerHoldBook creates an empty hold book.
func NewManagerHoldBook() ManagerHoldBook {
	return &managerHoldBook{
		holds:    map[string]ManagerHold{},
		inflight: map[string]bool{},
	}
}

type managerHoldBook struct {
	mutex sync.Mutex
	// holds are gates still waiting for their window.
	holds map[string]ManagerHold
	// inflight maps a claimed item to whether a close arrived during its post.
	// Presence means "claimed, post in progress"; the bool means "closed".
	inflight map[string]bool
}

// Hold records a gate held for a manager, keeping the first hold's clock.
func (b *managerHoldBook) Hold(itemID string, hold ManagerHold) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if _, claimed := b.inflight[itemID]; claimed {
		// The gate is being posted right now; re-holding it would let the
		// release arm post a second copy.
		return
	}
	if _, exists := b.holds[itemID]; exists {
		return
	}
	b.holds[itemID] = hold
}

// Take removes and returns a still-held gate.
func (b *managerHoldBook) Take(itemID string) (ManagerHold, bool) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	hold, exists := b.holds[itemID]
	if !exists {
		return ManagerHold{}, false
	}
	delete(b.holds, itemID)
	return hold, true
}

// Claim atomically removes and returns the oldest expired hold, marking it in
// flight.
func (b *managerHoldBook) Claim(now time.Time, window time.Duration) (ManagerHold, bool) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	oldestID := ""
	var oldest ManagerHold
	for itemID, hold := range b.holds {
		if now.Sub(hold.HeldAt) < window {
			continue
		}
		if oldestID == "" || hold.HeldAt.Before(oldest.HeldAt) {
			oldestID, oldest = itemID, hold
		}
	}
	if oldestID == "" {
		return ManagerHold{}, false
	}
	delete(b.holds, oldestID)
	b.inflight[oldestID] = false
	return oldest, true
}

// Restore returns a claimed hold to the book after a failed post, or drops it
// when a close recorded the gate while the post was in flight.
func (b *managerHoldBook) Restore(hold ManagerHold) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	itemID := hold.Record.ItemID
	closed, claimed := b.inflight[itemID]
	delete(b.inflight, itemID)
	if claimed && closed {
		// The manager answered during the failed post: the gate is resolved, so
		// it is neither re-held nor posted.
		return
	}
	if _, exists := b.holds[itemID]; !exists {
		b.holds[itemID] = hold
	}
}

// MarkClosed records a close that arrived while its gate was in flight.
func (b *managerHoldBook) MarkClosed(itemID string) bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if _, claimed := b.inflight[itemID]; !claimed {
		return false
	}
	b.inflight[itemID] = true
	return true
}

// WasClosed reports whether a close arrived during the item's in-flight post.
func (b *managerHoldBook) WasClosed(itemID string) bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.inflight[itemID]
}

// FinishClaim ends the in-flight post, reporting whether a close arrived.
func (b *managerHoldBook) FinishClaim(itemID string) bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	closed := b.inflight[itemID]
	delete(b.inflight, itemID)
	return closed
}

// Len returns how many gates are currently held.
func (b *managerHoldBook) Len() int {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return len(b.holds)
}

// Compile-time guard: the book must satisfy its own interface.
var _ ManagerHoldBook = (*managerHoldBook)(nil)
