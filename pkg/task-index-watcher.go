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
