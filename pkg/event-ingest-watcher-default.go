// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !darwin || cgo

package pkg

// eventIngestWatcherUsable is true everywhere the taskDirWatcher backend is
// cheap: FSEvents on darwin with cgo, inotify on Linux. Only the darwin
// without-cgo build (fsnotify/kqueue) opts out — see
// event-ingest-watcher-darwin_nocgo.go.
const eventIngestWatcherUsable = true
