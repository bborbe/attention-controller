// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin && !cgo

package pkg

// eventIngestWatcherUsable is false on a darwin build without cgo: the only
// taskDirWatcher backend compiled in is fsnotify's kqueue one, whose dirChange
// re-lists and lstats every entry in the watched directory on each change.
// With 9,264 entries in the attention state dir that was 75.8% of the daemon's
// CPU (measured 2026-12-18 on v0.168.4, CGO_ENABLED=0 release build). Without a
// watcher the event-ingest job runs the hot-set tick plus the 60 s bulk-scan
// backstop instead.
const eventIngestWatcherUsable = false
