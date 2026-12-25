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
// `delivered` and `failed` are terminal for the crossing.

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
	// AutoCompactDelivered is a crossing whose three commands were sent.
	AutoCompactDelivered AutoCompactState = "delivered"
	// AutoCompactFailed is a crossing whose compaction failed and was reported.
	AutoCompactFailed AutoCompactState = "failed"
)

// autoCompactEntry is what the book keeps for one session.
type autoCompactEntry struct {
	State  AutoCompactState `json:"state"`
	Reason string           `json:"reason,omitempty"`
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
	loaded  bool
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
	b.entries[sessionID] = autoCompactEntry{State: AutoCompactPending}
	return b.saveLocked(ctx)
}

// Pending returns the sessions waiting for an automatic compaction, sorted so a
// pass is reproducible.
func (b *AutoCompactBook) Pending(ctx context.Context) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(b.entries))
	for sessionID, entry := range b.entries {
		if entry.State == AutoCompactPending {
			out = append(out, sessionID)
		}
	}
	sort.Strings(out)
	return out, nil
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
func (b *AutoCompactBook) Clear(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx); err != nil {
		return err
	}
	if _, ok := b.entries[sessionID]; !ok {
		return nil
	}
	delete(b.entries, sessionID)
	return b.saveLocked(ctx)
}

// setState writes one entry's state.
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
	entry := b.entries[sessionID]
	entry.State = state
	entry.Reason = reason
	b.entries[sessionID] = entry
	return b.saveLocked(ctx)
}

// loadLocked reads the book from disk once.
//
// ⚠️ A missing file is an empty book, not an error. An UNREADABLE file is also
// an empty book, logged rather than returned: the cost is one extra compaction
// attempt per live crossing, while failing the scan would stop the arm.
func (b *AutoCompactBook) loadLocked(ctx context.Context) error {
	if b.loaded {
		return nil
	}
	b.loaded = true
	if b.path == "" {
		return nil
	}
	content, err := os.ReadFile(b.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errors.Wrap(ctx, err, "read auto compact book failed")
	}
	var raw struct {
		Entries map[string]autoCompactEntry `json:"entries"`
	}
	if err := json.Unmarshal(content, &raw); err != nil {
		glog.Warningf(
			"job=compact-trio action=auto_book_unreadable path=%s error=%v",
			b.path,
			err,
		)
		return nil
	}
	if raw.Entries != nil {
		b.entries = raw.Entries
	}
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
		Entries map[string]autoCompactEntry `json:"entries"`
	}{Entries: b.entries})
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
