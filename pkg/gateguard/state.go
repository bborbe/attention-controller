// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gateguard

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/errors"
)

// State is one bounded gate-on window.
//
// Owner is the session that enabled the gate when it recorded itself through
// `gate-guard on`, and "unknown" when the tick detected an enable nobody
// claimed — the case the 2026-12-11 leaks were. Deadline is when the window
// becomes loud; Ceiling is when it removes itself.
type State struct {
	Owner     string    `json:"owner"`
	EnabledAt time.Time `json:"enabled_at"`
	Deadline  time.Time `json:"deadline"`
	Ceiling   time.Time `json:"ceiling"`
	// ReloadPending marks a window whose key was already removed but whose job
	// reload did not complete. The running job still carries GATEWAY_SECRET in
	// its environment until that reload succeeds, so the window is kept and the
	// next tick retries rather than reporting the gate off.
	ReloadPending bool `json:"reload_pending,omitempty"`
}

// Store persists the window between ticks.
//
// Load returns (nil, nil) when no window is recorded — an absent file is the
// gate being off, not an error.
type Store interface {
	Load(ctx context.Context) (*State, error)
	Save(ctx context.Context, state State) error
	Clear(ctx context.Context) error
}

// FileStore is the JSON-file store, one file per guarded job.
type FileStore struct {
	// Path is the state file.
	Path string
}

// Load reads the recorded window, or nil when none exists.
func (f *FileStore) Load(ctx context.Context) (*State, error) {
	data, err := os.ReadFile(f.Path)
	if stderrors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read %s failed", f.Path)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, errors.Wrapf(ctx, err, "parse %s failed", f.Path)
	}
	return &state, nil
}

// Save writes the window, creating its directory.
func (f *FileStore) Save(ctx context.Context, state State) error {
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o700); err != nil {
		return errors.Wrapf(ctx, err, "create %s failed", filepath.Dir(f.Path))
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return errors.Wrap(ctx, err, "marshal state failed")
	}
	// Write to a sibling and rename: a crash mid-write would otherwise leave a
	// truncated file, and a truncated file aborts every later tick before the
	// ceiling — the guard would stop guarding silently.
	tmp, err := os.CreateTemp(filepath.Dir(f.Path), filepath.Base(f.Path)+".tmp*")
	if err != nil {
		return errors.Wrapf(ctx, err, "create temp beside %s failed", f.Path)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errors.Wrapf(ctx, err, "write %s failed", tmp.Name())
	}
	if err := tmp.Close(); err != nil {
		return errors.Wrapf(ctx, err, "close %s failed", tmp.Name())
	}
	if err := os.Rename(tmp.Name(), f.Path); err != nil {
		return errors.Wrapf(ctx, err, "rename onto %s failed", f.Path)
	}
	return nil
}

// Clear removes the recorded window. A window that is already gone is cleared.
func (f *FileStore) Clear(ctx context.Context) error {
	err := os.Remove(f.Path)
	if err == nil || stderrors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return errors.Wrapf(ctx, err, "remove %s failed", f.Path)
}
