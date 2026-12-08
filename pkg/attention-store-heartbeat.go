// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the heartbeat liveness probe. It lives here rather than in
// attention-store-impl.go, which sits at the repository's 2000-line ceiling.

import "os"

// isHeartbeatFresh reports whether the heartbeat file's mtime is within the
// declared window. A missing file is not fresh — the producer is gone.
func (a *attentionStore) isHeartbeatFresh(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	now := a.currentDateTimeGetter.Now().Time()
	return now.Sub(info.ModTime()) <= a.heartbeatWindow.Duration()
}
