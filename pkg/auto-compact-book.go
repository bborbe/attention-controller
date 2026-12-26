// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the auto-compact book: the durable record of which sessions
// crossed the token threshold and still need an automatic compaction.
//
// ⚠️ It is persisted for the same reason the crossing book is: the controller
// restarts on every deploy, and an in-memory record would re-run the sequence
// — compacting a session twice — after every restart. One entry per session and
// the state is the decision: `pending` is work the compact job may advance,
// `running` is a sequence whose first command was sent and which must finish,
// and `delivered` and `failed` are terminal for the crossing.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// AutoCompactBookFileName is the file the auto-compact book is persisted to,
// beneath the attention state dir. The statusline owns the context-state dir,
// so the book lives beside the crossing book instead of among the readings.
const AutoCompactBookFileName = "auto-compact-book.json"

// AutoCompactState is one session's position in its automatic compaction.
type AutoCompactState string

const (
	// AutoCompactPending is a crossing waiting for its automatic compaction.
	AutoCompactPending AutoCompactState = "pending"
	// AutoCompactRunning is a sequence whose first command was sent. It is
	// protected from a Clear (re-arm) so a sub-threshold reading produced by the
	// compaction itself cannot drop the in-flight sequence before post-compact.
	AutoCompactRunning AutoCompactState = "running"
	// AutoCompactDelivered is a crossing whose three commands were sent.
	AutoCompactDelivered AutoCompactState = "delivered"
	// AutoCompactFailed is a crossing whose compaction failed and was reported.
	AutoCompactFailed AutoCompactState = "failed"
)

// autoCompactEntry is what the book keeps for one session.
type autoCompactEntry struct {
	State  AutoCompactState `json:"state"`
	Reason string           `json:"reason,omitempty"`
	// Generation is unique per crossing (a monotonically increasing counter the
	// book persists). The compact job uses it to give each sequence its own
	// carrier key, so a leftover submit-intent from an earlier crossing cannot
	// make the next crossing's first command read as already delivered.
	Generation int `json:"generation,omitempty"`
}

// AutoCompactBook is the durable record of sessions waiting for an automatic
// compaction.
//
// ⚠️ It is shared by two jobs — the crossing job enqueues and clears, the
// compact job reads and settles — so every access is serialized by mu: both
// jobs write the same file, and an unguarded read-modify-write would drop the
// other job's entry.
type AutoCompactBook struct {
	path    string
	mu      sync.Mutex
	entries map[string]autoCompactEntry
	// nextGeneration is the highest generation handed out, persisted with the
	// book so a restart never reuses a crossing's carrier key.
	nextGeneration int
	loaded         bool
}

// NewAutoCompactBook creates an empty book over the given file.
//
// An empty path makes the book memory-only, which is the test seam and the
// honest degradation for a job constructed without a state dir.
func NewAutoCompactBook(path string) *AutoCompactBook {
	return &AutoCompactBook{
		path:    path,
		entries: map[string]autoCompactEntry{},
	}
}

// Enqueue records a pending automatic compaction for the session. It is
// idempotent: a session already in the book keeps its state, so a re-detected
// crossing never re-arms a delivered or failed one.
func (b *AutoCompactBook) Enqueue(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return err
	}
	if _, ok := b.entries[sessionID]; ok {
		return nil
	}
	b.nextGeneration++
	b.entries[sessionID] = autoCompactEntry{
		State:      AutoCompactPending,
		Generation: b.nextGeneration,
	}
	return b.saveLocked(ctx)
}

// Generation returns the crossing generation of the session's entry, or 0 when
// the book holds no entry for it.
func (b *AutoCompactBook) Generation(ctx context.Context, sessionID string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return 0, err
	}
	return b.entries[sessionID].Generation, nil
}

// Pending returns the sessions the compact job may advance — every entry in
// state `pending` or `running` — sorted so a pass is reproducible.
//
// ⚠️ `running` entries are returned so an in-flight sequence keeps advancing
// after the crossing job's re-arm cleared the crossing book.
func (b *AutoCompactBook) Pending(ctx context.Context) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(b.entries))
	for sessionID, entry := range b.entries {
		if entry.State == AutoCompactPending || entry.State == AutoCompactRunning {
			out = append(out, sessionID)
		}
	}
	sort.Strings(out)
	return out, nil
}

// State returns the session's current state, and false when the book holds no
// entry for it.
func (b *AutoCompactBook) State(
	ctx context.Context,
	sessionID string,
) (AutoCompactState, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return "", false, err
	}
	entry, ok := b.entries[sessionID]
	if !ok {
		return "", false, nil
	}
	return entry.State, true, nil
}

// MarkStarted records that the sequence's first command was sent. It returns
// an error when the book holds no entry for the session — the crossing ended
// and was cleared before the sequence started, so the caller must not send.
func (b *AutoCompactBook) MarkStarted(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return err
	}
	entry, ok := b.entries[sessionID]
	if !ok {
		return errors.Errorf(ctx, "auto compact entry for %s is gone", sessionID)
	}
	entry.State = AutoCompactRunning
	entry.Reason = ""
	b.entries[sessionID] = entry
	return b.saveLocked(ctx)
}

// MarkDelivered records that the crossing's three commands were sent.
func (b *AutoCompactBook) MarkDelivered(ctx context.Context, sessionID string) error {
	return b.setState(ctx, sessionID, AutoCompactDelivered, "")
}

// MarkFailed records that the crossing's compaction failed, with the reason.
func (b *AutoCompactBook) MarkFailed(
	ctx context.Context,
	sessionID string,
	reason string,
) error {
	return b.setState(ctx, sessionID, AutoCompactFailed, reason)
}

// Clear removes the session's entry, re-arming the next crossing.
//
// ⚠️ It is called on ONE thing: a real sub-threshold reading of the crossing.
// A session that dropped below the threshold no longer needs a compaction, and
// leaving a pending entry would compact a session that is already under the
// line.
//
// ⚠️ A `running` entry is KEPT: the token drop below the threshold is the
// compaction's own result, and clearing the entry mid-sequence would drop the
// in-flight progress and lose `post-compact`. The sequence settles the entry to
// `delivered`/`failed`, and the next sub-threshold reading clears it then.
func (b *AutoCompactBook) Clear(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return err
	}
	entry, ok := b.entries[sessionID]
	if !ok || entry.State == AutoCompactRunning {
		return nil
	}
	delete(b.entries, sessionID)
	return b.saveLocked(ctx)
}

// setState updates an existing entry's state. It is update-only: a terminal
// mark that lands after a Clear never resurrects the session as a fresh entry
// (which would block its next crossing through Enqueue's idempotency guard).
func (b *AutoCompactBook) setState(
	ctx context.Context,
	sessionID string,
	state AutoCompactState,
	reason string,
) error {
	if sessionID == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return err
	}
	entry, ok := b.entries[sessionID]
	if !ok {
		return nil
	}
	entry.State = state
	entry.Reason = reason
	b.entries[sessionID] = entry
	return b.saveLocked(ctx)
}

// loadLocked reads the book from disk once.
//
// ⚠️ A missing file is an empty book, not an error. An UNPARSEABLE file is also
// an empty book, logged: the next save replaces it. A READ error is RETURNED
// and `loaded` stays false, so the next call retries — marking the book loaded
// on a failed read would make the next save overwrite a book whose entries were
// never read, dropping every pending/delivered/failed entry.
func (b *AutoCompactBook) loadLocked(ctx context.Context) error {
	if b.loaded {
		return nil
	}
	if b.path == "" {
		b.loaded = true
		return nil
	}
	content, err := os.ReadFile(b.path)
	if err != nil {
		if os.IsNotExist(err) {
			b.loaded = true
			return nil
		}
		return errors.Wrap(ctx, err, "read auto compact book failed")
	}
	var raw struct {
		Entries        map[string]autoCompactEntry `json:"entries"`
		NextGeneration int                         `json:"next_generation"`
	}
	if err := json.Unmarshal(content, &raw); err != nil {
		glog.Warningf(
			"job=compact-trio action=auto_book_unreadable path=%s error=%v",
			b.path,
			err,
		)
		b.loaded = true
		return nil
	}
	if raw.Entries != nil {
		b.entries = raw.Entries
	}
	b.nextGeneration = raw.NextGeneration
	for _, entry := range b.entries {
		if entry.Generation > b.nextGeneration {
			b.nextGeneration = entry.Generation
		}
	}
	b.loaded = true
	return nil
}

// saveLocked writes the book atomically: a temp file in the same directory,
// then a rename, so a reader never sees half a book.
func (b *AutoCompactBook) saveLocked(ctx context.Context) error {
	if b.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o750); err != nil {
		return errors.Wrap(ctx, err, "create auto compact book dir failed")
	}
	body, err := json.Marshal(struct {
		Entries        map[string]autoCompactEntry `json:"entries"`
		NextGeneration int                         `json:"next_generation"`
	}{Entries: b.entries, NextGeneration: b.nextGeneration})
	if err != nil {
		return errors.Wrap(ctx, err, "encode auto compact book failed")
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return errors.Wrap(ctx, err, "write auto compact book failed")
	}
	if err := os.Rename(tmp, b.path); err != nil {
		return errors.Wrap(ctx, err, "replace auto compact book failed")
	}
	return nil
}
