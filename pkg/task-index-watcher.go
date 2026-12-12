// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// taskDirWatcher is the filesystem seam the task-directory watchers use.
//
// ⚠️ `TaskIndexWatcher` — the index-side consumer — is GONE: production's index is
// vault-api-backed and refreshes itself on a 30 s delta with a 5 min complete
// resync, so there is no directory to watch and no reconcile to trigger. The
// interface stays because `task-dir-watcher-darwin.go` and
// `session-heartbeat-watcher.go` still consume it.
type taskDirWatcher interface {
	// Events carries absolute paths of changed entries.
	Events() <-chan string
	// Errors carries non-fatal watcher errors.
	Errors() <-chan error
	// Close stops the watch and closes both channels.
	Close() error
}

// newTaskIndexFSWatcher constructs the filesystem watcher the task index watcher
// drives, already watching dir.
//
// ⚠️ It is a package variable rather than a direct call so a spec can drive the
// construction-failure path — the fail-soft rule that a watcher which cannot be
// created logs a warning and leaves the service serving. A real watcher failure
// cannot be produced on demand, and an untested fail-soft path is a fail-soft
// path that can silently become a fail-hard one.
var newTaskIndexFSWatcher = newTaskDirWatcher

// NewTaskIndexWatcher builds the watcher that keeps index current from the task
// files under vaultDir.
//
// ⚠️ An empty vaultDir yields a watcher that returns immediately: there is no
// vault to watch, and `filepath.Join("", taskDirName)` would resolve to a
// relative path rather than the vault's own directory.
//
// ⚠️ A nil index is rejected HERE, at construction, rather than tolerated until
// Run dereferences it. On 2026-11-30 the server crash-looped because
// createStoreDeps omitted the index from its returned struct, so the watcher was
// handed the zero value and panicked on the first write into `25 Tasks/` — a
// background goroutine taking the whole process down. Run cannot report that
// instead: its contract is fail-soft (see its own doc comment), so an index it
// cannot use would be a silent no-op rather than a failure. A wiring mistake is
// a programmer error, and the only place it can be named is the constructor.
