// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "path/filepath"

// DefaultStateRoot returns the directory this service owns for its own caches.
//
// It is deliberately outside ~/.claude/state: that tree belongs to the
// claude-wrapper daemon, and a second service writing under it is the shared
// state the fleet's ownership map forbids. It sits beside the store's DATADIR,
// which already resolves under the same Application Support directory.
func DefaultStateRoot(home string) string {
	return filepath.Join(home, "Library", "Application Support", "attention-controller")
}
